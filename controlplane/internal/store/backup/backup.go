// Package backup writes and reads Einsora's backups (ADR-0041): one zip file holding every table of
// the store as JSON Lines, and a manifest describing them, so a backup made from SQLite restores into
// Postgres and the other way round. The stores supply a Source and a Target; everything about the
// file is here.
package backup

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/krishnanand20/einsora/controlplane/migrations"
)

// Format names this file layout. A reader refuses any other.
const Format = "einsora-backup/1"

const manifestName = "manifest.json"

// Type is a column's type, the same in every database.
type Type string

const (
	Text  Type = "text"
	UUID  Type = "uuid"
	Int   Type = "int"
	Bool  Type = "bool"
	Time  Type = "time"
	JSON  Type = "json"
	Bytes Type = "bytes"
)

var types = []Type{Text, UUID, Int, Bool, Time, JSON, Bytes}

// Column is one column of a table.
type Column struct {
	Name string `json:"name"`
	Type Type   `json:"type"`
}

// Table is a table a backup holds: its columns, and its key, the order its rows are written in.
type Table struct {
	Name    string
	Columns []Column
	Key     []string
}

// Skipped is a table a backup leaves out, and why.
type Skipped struct {
	Name string `json:"name"`
	Why  string `json:"why"`
}

// Tables are the tables a backup holds at this binary's schema version, in the order a restore
// loads them: each after the tables it refers to. A test checks them against the schema.
func Tables() []Table {
	return []Table{
		table("tenants", "id", "id:uuid slug name tier created_at:time"),
		table("users", "id", "id:uuid tenant_id:uuid email password_hash created_at:time disabled_at:time role"),
		table("quotas", "tenant_id gpu_class", "tenant_id:uuid gpu_class max_gpus:int max_gpus_per_person:int"),
		table("account_quotas", "user_id gpu_class", "tenant_id:uuid user_id:uuid gpu_class max_gpus:int"),
		table("api_tokens", "id", "id:uuid user_id:uuid name prefix token_hash created_at:time expires_at:time last_used_at:time revoked_at:time"),
		table("invites", "id", "id:uuid tenant_id:uuid email role token_hash created_by:uuid created_at:time expires_at:time accepted_at:time revoked_at:time"),
		table("machines", "id", "id:uuid tenant_id:uuid name region os arch accelerators:json sharing last_seen_at:time created_at:time cpus:int memory_mib:int"),
		table("agent_enrollments", "id", "id:uuid tenant_id:uuid machine_id:uuid name region token_hash created_at:time expires_at:time used_at:time revoked_at:time public_key_hash expected_fingerprint"),
		table("agent_certificates", "machine_id", "machine_id:uuid tenant_id:uuid fingerprint certificate:bytes not_before:time not_after:time revoked_at:time previous_fingerprint"),
		table("workloads", "id", "id:uuid tenant_id:uuid name kind state image_id gpu_class gpu_count:int params:json created_by created_at:time updated_at:time "+
			"region machine_id:uuid placed_class driver attempt:int fallback:json fallback_after_s:int user_id:uuid replica_of:uuid replica:int replaces:uuid restarting:bool "+
			"restarts:int restart_at:time"),
		table("workload_events", "id", "id:int workload_id:uuid from_state to_state reason at:time attempt:int placed_class machine_id:uuid"),
		table("usage_records", "workload_id period_start attempt", "workload_id:uuid period_start:time tenant_id:uuid gpu_class gpu_count:int seconds:int created_at:time region machine_id:uuid attempt:int"),
		table("endpoint_keys", "id", "id:uuid tenant_id:uuid workload_id:uuid created_by:uuid name prefix token_hash created_at:time expires_at:time last_used_at:time revoked_at:time requests_per_minute:int"),
		table("inference_usage", "workload_id period_start via credential_id", "tenant_id:uuid workload_id:uuid period_start:time via credential_id:uuid user_id:uuid "+
			"requests:int errors:int prompt_tokens:int completion_tokens:int unreported:int limited:int"),
		table("activity", "id", "id:int tenant_id:uuid at:time request_id actor user_id:uuid credential action target detail status:int error_code"),
		table("workload_output", "id", "id:int workload_id:uuid seq:int stream at:time content redactions:int"),
		table("workload_output_seq", "workload_id", "workload_id:uuid last_seq:int"),
		table("workload_output_state", "workload_id stream", "workload_id:uuid stream source next_offset:int stored_bytes:int lost_bytes:int trimmed_bytes:int expired_bytes:int"),
	}
}

// Skips are the tables a backup leaves out: none holds anything worth keeping past a restore.
func Skips() []Skipped {
	return []Skipped{
		{"sessions", "sign-ins: everyone signs in again after a restore"},
		{"access_tickets", "one-time tickets that open a workload, each good for a minute"},
		{"idempotency_keys", "answers kept for a day, so a request sent again isn't acted on twice"},
		{"leases", "which controller leads; the next one to start takes over"},
	}
}

// table builds a Table from its key and its columns, each "name" (text) or "name:type".
func table(name, key, columns string) Table {
	t := Table{Name: name, Key: strings.Fields(key)}
	for _, f := range strings.Fields(columns) {
		n, ty, ok := strings.Cut(f, ":")
		if !ok {
			ty = string(Text)
		}
		t.Columns = append(t.Columns, Column{Name: n, Type: Type(ty)})
	}
	return t
}

// SchemaVersion is the schema version this binary migrates a store to: its newest migration.
func SchemaVersion() (int64, error) {
	names, err := fs.Glob(migrations.SQLite, "*.sql")
	if err != nil || len(names) == 0 {
		return 0, fmt.Errorf("list migrations: %w", errors.Join(err, errors.New("none found")))
	}
	n, _, _ := strings.Cut(slices.Max(names), "_")
	return strconv.ParseInt(n, 10, 64)
}

// A Source reads a store for a backup.
type Source interface {
	// Kind is "sqlite" or "postgres".
	Kind() string
	// Snapshot calls fn with one consistent snapshot of the store, and its schema version.
	Snapshot(ctx context.Context, fn func(version int64, r Reader) error) error
}

// A Reader reads a table's rows from a snapshot, in its key's order. Each value is nil, a string
// (Text, UUID, and JSON), an int64, a bool, a time.Time, or a []byte, in the table's column order.
type Reader interface {
	Rows(ctx context.Context, t Table, row func([]any) error) error
}

// A Target is a store a backup is restored into.
type Target interface {
	Kind() string
	// Version is the store's schema version: 0 for a new one.
	Version(ctx context.Context) (int64, error)
	// Schema is every table the store has, with its columns, migrations' own table left out.
	Schema(ctx context.Context) (map[string][]string, error)
	// Count is how many rows a table holds.
	Count(ctx context.Context, table string) (int64, error)
	// MigrateTo applies migrations up to and including version.
	MigrateTo(ctx context.Context, version int64) error
	// Load runs fn in one transaction, with references between rows checked at its commit.
	Load(ctx context.Context, fn func(Loader) error) error
}

// A Loader writes rows inside a Target's Load.
type Loader interface {
	// Lock keeps anyone else from writing to tables until the transaction ends.
	Lock(ctx context.Context, tables []string) error
	// Count is how many rows a table holds.
	Count(ctx context.Context, table string) (int64, error)
	// Insert adds rows to a table, with values as a Reader gives them.
	Insert(ctx context.Context, t Table, rows [][]any) error
	// Done follows a table's last rows, to move on anything that numbers new ones.
	Done(ctx context.Context, t Table) error
}

// Manifest describes a backup. It's the zip's manifest.json.
type Manifest struct {
	Format        string      `json:"format"`
	MadeAt        time.Time   `json:"made_at"`
	MadeBy        string      `json:"einsora_version"`
	Source        string      `json:"source"`
	SchemaVersion int64       `json:"schema_version"`
	Tables        []TableFile `json:"tables"`
	Skipped       []Skipped   `json:"skipped"`
}

// TableFile is one table in a backup: its file, its columns, and what the file must hold.
type TableFile struct {
	Name    string   `json:"name"`
	File    string   `json:"file"`
	Columns []Column `json:"columns"`
	Rows    int64    `json:"rows"`
	SHA256  string   `json:"sha256"`
}

// Rows is how many rows the backup holds in all.
func (m Manifest) Rows() int64 {
	var n int64
	for _, t := range m.Tables {
		n += t.Rows
	}
	return n
}

// Write writes a backup of src to w and returns its manifest. version is this binary's release.
// The zip's directory comes last, so a backup cut short can't be read at all.
func Write(ctx context.Context, src Source, w io.Writer, version string, now time.Time) (Manifest, error) {
	latest, err := SchemaVersion()
	if err != nil {
		return Manifest{}, err
	}
	return write(ctx, src, w, version, now, latest, Tables())
}

// write writes a backup of tables, as they are at schema version schema.
func write(ctx context.Context, src Source, w io.Writer, version string, now time.Time, schema int64, tables []Table) (Manifest, error) {
	m := Manifest{Format: Format, MadeAt: now.UTC(), MadeBy: version, Source: src.Kind(), Skipped: Skips()}
	zw := zip.NewWriter(w)
	err := src.Snapshot(ctx, func(at int64, r Reader) error {
		if at != schema {
			return fmt.Errorf("the store is at schema version %d, and this einsora backs up version %d: "+
				"run einsora migrate first, or back it up with the einsora that last ran it", at, schema)
		}
		m.SchemaVersion = at
		for _, t := range tables {
			f, err := writeTable(ctx, zw, r, t, m.MadeAt)
			if err != nil {
				return fmt.Errorf("back up %s: %w", t.Name, err)
			}
			m.Tables = append(m.Tables, f)
		}
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	mw, err := zw.CreateHeader(&zip.FileHeader{Name: manifestName, Method: zip.Deflate, Modified: m.MadeAt})
	if err != nil {
		return Manifest{}, err
	}
	if _, err := mw.Write(append(b, '\n')); err != nil {
		return Manifest{}, err
	}
	return m, zw.Close()
}

func writeTable(ctx context.Context, zw *zip.Writer, r Reader, t Table, at time.Time) (TableFile, error) {
	f := TableFile{Name: t.Name, File: "tables/" + t.Name + ".jsonl", Columns: t.Columns}
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: f.File, Method: zip.Deflate, Modified: at})
	if err != nil {
		return f, err
	}
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(zf, h), 64<<10)
	var line []byte
	err = r.Rows(ctx, t, func(row []any) error {
		if len(row) != len(t.Columns) {
			return fmt.Errorf("a row has %d values for %d columns", len(row), len(t.Columns))
		}
		line = append(line[:0], '[')
		for i, v := range row {
			if i > 0 {
				line = append(line, ',')
			}
			if line, err = appendValue(line, t.Columns[i].Type, v); err != nil {
				return fmt.Errorf("column %s: %w", t.Columns[i].Name, err)
			}
		}
		line = append(line, ']', '\n')
		f.Rows++
		_, err := bw.Write(line)
		return err
	})
	if err != nil {
		return f, err
	}
	if err := bw.Flush(); err != nil {
		return f, err
	}
	f.SHA256 = hex.EncodeToString(h.Sum(nil))
	return f, nil
}

// ErrNotEmpty is returned when the store a backup would be restored into already holds data, and
// ErrNewerDatabase when it's at a newer schema version than the backup, so the backup can't be
// loaded into it as it is.
var (
	ErrNotEmpty      = errors.New("the database isn't empty")
	ErrNewerDatabase = errors.New("the database is newer than the backup")
)

// Check reads the backup in r (size bytes) and checks it without a database: its manifest, and
// every table's file against it. Restore checks the same first.
func Check(r io.ReaderAt, size int64) (Manifest, error) {
	m, _, err := check(r, size)
	return m, err
}

func check(r io.ReaderAt, size int64) (Manifest, map[string]*zip.File, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("not an einsora backup, or one cut short: %w", err)
	}
	m, files, err := readManifest(zr)
	if err != nil {
		return m, nil, err
	}
	for _, t := range m.Tables {
		if err := readTable(files[t.File], t, nil); err != nil {
			return m, nil, err
		}
	}
	return m, files, nil
}

// Restore loads the backup in r (size bytes) into dst, which must hold no data, and returns its
// manifest. In order, it:
//   - checks the backup (Check), and that dst holds no data, before writing anything to it;
//   - migrates dst to the backup's schema version, and checks that the backup's tables, with the
//     ones it left out, are exactly that version's, each with exactly its columns;
//   - loads every table in one transaction, checking each file again;
//   - migrates dst to this binary's version, as an upgrade would.
//
// A backup that fails a check writes no data: at most, an empty dst is left at the backup's schema
// version. A failure in the last migration leaves the data loaded at the backup's version, for
// einsora migrate to finish.
func Restore(ctx context.Context, dst Target, r io.ReaderAt, size int64) (Manifest, error) {
	m, files, err := check(r, size)
	if err != nil {
		return m, err
	}
	// Before the version: reading it makes migrations' own table where there's none.
	if err := checkEmpty(ctx, dst); err != nil {
		return m, err
	}
	at, err := dst.Version(ctx)
	if err != nil {
		return m, err
	}
	if at > m.SchemaVersion {
		return m, fmt.Errorf("%w: it's at schema version %d, and the backup at %d; restore into a new, empty database",
			ErrNewerDatabase, at, m.SchemaVersion)
	}
	if err := dst.MigrateTo(ctx, m.SchemaVersion); err != nil {
		return m, fmt.Errorf("prepare the database at schema version %d: %w", m.SchemaVersion, err)
	}
	if err := checkSchema(ctx, dst, m); err != nil {
		return m, err
	}
	err = dst.Load(ctx, func(l Loader) error {
		if err := l.Lock(ctx, m.names()); err != nil {
			return fmt.Errorf("keep others from writing to the database while it's restored: %w", err)
		}
		for _, name := range m.names() { // again, inside the transaction, with nobody else writing
			n, err := l.Count(ctx, name)
			if err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("%w: %s already holds data; restore only into a new, empty database", ErrNotEmpty, name)
			}
		}
		for _, t := range m.Tables {
			load := func(rows [][]any) error {
				return l.Insert(ctx, Table{Name: t.Name, Columns: t.Columns}, rows)
			}
			if err := readTable(files[t.File], t, load); err != nil {
				return err
			}
			if err := l.Done(ctx, Table{Name: t.Name, Columns: t.Columns}); err != nil {
				return fmt.Errorf("restore %s: %w", t.Name, err)
			}
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	latest, err := SchemaVersion()
	if err == nil {
		err = dst.MigrateTo(ctx, latest)
	}
	if err != nil {
		return m, fmt.Errorf("the backup is loaded at schema version %d, but migrating it to this einsora's failed (run einsora migrate): %w",
			m.SchemaVersion, err)
	}
	return m, nil
}

// checkEmpty refuses a store with rows in any table, before anything changes it.
func checkEmpty(ctx context.Context, dst Target) error {
	schema, err := dst.Schema(ctx)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(schema)) {
		n, err := dst.Count(ctx, name)
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: %s already holds data; restore only into a new, empty database", ErrNotEmpty, name)
		}
	}
	return nil
}

// checkSchema compares the backup with the store at the backup's schema version: it must hold every
// table, or leave it out, and have exactly each table's columns. So no backup restores into a table
// backups leave out, or leaves out one it shouldn't.
func checkSchema(ctx context.Context, dst Target, m Manifest) error {
	schema, err := dst.Schema(ctx)
	if err != nil {
		return err
	}
	covered := map[string]bool{}
	for _, t := range m.Tables {
		var got []string
		for _, c := range t.Columns {
			got = append(got, c.Name)
		}
		want, ok := schema[t.Name]
		if !ok || !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
			return fmt.Errorf("the backup doesn't match schema version %d: it has %s with columns %v, and that version %v",
				m.SchemaVersion, t.Name, got, want)
		}
		covered[t.Name] = true
	}
	for _, s := range m.Skipped {
		covered[s.Name] = true
	}
	for name := range schema {
		if !covered[name] {
			return fmt.Errorf("the backup doesn't match schema version %d: it has no %s, and doesn't say it left it out",
				m.SchemaVersion, name)
		}
	}
	for name := range covered {
		if _, ok := schema[name]; !ok {
			return fmt.Errorf("the backup doesn't match schema version %d, which has no %s", m.SchemaVersion, name)
		}
	}
	return nil
}

// names are every table the backup covers, the ones it left out included.
func (m Manifest) names() []string {
	var out []string
	for _, t := range m.Tables {
		out = append(out, t.Name)
	}
	for _, s := range m.Skipped {
		out = append(out, s.Name)
	}
	return out
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// readManifest reads and checks the manifest, and returns it with the zip's table files by name.
// Names from the manifest go into SQL, so each must be a plain identifier. A backup leaves out only
// tables backups leave out (Skips), restores none of them, and gives each column this version's
// type where this version has it; checkSchema checks the rest against the store.
func readManifest(zr *zip.Reader) (Manifest, map[string]*zip.File, error) {
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		if _, dup := files[f.Name]; dup {
			return Manifest{}, nil, fmt.Errorf("not an einsora backup: %s appears twice", f.Name)
		}
		files[f.Name] = f
	}
	mf := files[manifestName]
	if mf == nil {
		return Manifest{}, nil, errors.New("not an einsora backup: it has no " + manifestName)
	}
	rc, err := mf.Open()
	if err != nil {
		return Manifest{}, nil, err
	}
	defer func() { _ = rc.Close() }()
	dec := json.NewDecoder(io.LimitReader(rc, 16<<20))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return m, nil, fmt.Errorf("read the backup's %s: %w", manifestName, err)
	}
	latest, err := SchemaVersion()
	if err != nil {
		return m, nil, err
	}
	switch {
	case m.Format != Format:
		return m, nil, fmt.Errorf("the backup's format is %q; this einsora reads %q", m.Format, Format)
	case m.SchemaVersion < 1:
		return m, nil, fmt.Errorf("the backup's schema version %d isn't one einsora makes", m.SchemaVersion)
	case m.SchemaVersion > latest:
		return m, nil, fmt.Errorf("the backup was made at schema version %d by einsora %s, newer than this one (%d): "+
			"restore it with that einsora or a newer one", m.SchemaVersion, m.MadeBy, latest)
	}
	skippable := map[string]bool{}
	for _, s := range Skips() {
		skippable[s.Name] = true
	}
	known := map[string]map[string]Type{}
	for _, t := range Tables() {
		known[t.Name] = map[string]Type{}
		for _, c := range t.Columns {
			known[t.Name][c.Name] = c.Type
		}
	}
	seen := map[string]bool{manifestName: true}
	for _, t := range m.Tables {
		if err := checkTable(t, seen, files); err != nil {
			return m, nil, err
		}
		if skippable[t.Name] {
			return m, nil, fmt.Errorf("the backup holds %s, which backups leave out", t.Name)
		}
		for _, c := range t.Columns {
			if ty, ok := known[t.Name][c.Name]; ok && ty != c.Type {
				return m, nil, fmt.Errorf("the backup's manifest describes %s.%s as %s, and it's %s", t.Name, c.Name, c.Type, ty)
			}
		}
	}
	for _, s := range m.Skipped {
		if !skippable[s.Name] || seen[s.Name] {
			return m, nil, fmt.Errorf("the backup's manifest says it left out %q, which backups don't leave out", s.Name)
		}
		seen[s.Name] = true
	}
	for name := range files {
		if !seen[name] {
			return m, nil, fmt.Errorf("the backup holds %s, which its manifest doesn't list", name)
		}
	}
	return m, files, nil
}

func checkTable(t TableFile, seen map[string]bool, files map[string]*zip.File) error {
	switch {
	case !identifier.MatchString(t.Name) || seen[t.Name]:
		return fmt.Errorf("the backup's manifest lists a table as %q", t.Name)
	case t.File != "tables/"+t.Name+".jsonl" || files[t.File] == nil:
		return fmt.Errorf("the backup has no file for %s", t.Name)
	case len(t.Columns) == 0 || t.Rows < 0 || len(t.SHA256) != 64:
		return fmt.Errorf("the backup's manifest describes %s incompletely", t.Name)
	}
	seen[t.Name], seen[t.File] = true, true
	cols := map[string]bool{}
	for _, c := range t.Columns {
		if !identifier.MatchString(c.Name) || cols[c.Name] || !slices.Contains(types, c.Type) {
			return fmt.Errorf("the backup's manifest describes a column of %s as %q (%s)", t.Name, c.Name, c.Type)
		}
		cols[c.Name] = true
	}
	return nil
}

// loadBatch is how many rows a restore inserts at once.
const loadBatch = 500

// readTable reads a table's file, decoding every row, and checks its row count and SHA-256 against
// the manifest. With load, it passes the rows on in batches; a mismatch then returns an error, and
// the transaction they went into is rolled back.
func readTable(f *zip.File, t TableFile, load func([][]any) error) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(rc, h), 64<<10)
	var n int64
	var batch [][]any
	for {
		line, err := br.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			break
		}
		if err != nil {
			return fmt.Errorf("the backup's %s is damaged: %w", t.Name, err)
		}
		n++
		row, err := decodeRow(line, t.Columns)
		if err != nil {
			return fmt.Errorf("the backup's %s is damaged: row %d: %w", t.Name, n, err)
		}
		if load == nil {
			continue
		}
		if batch = append(batch, row); len(batch) == loadBatch {
			if err := load(batch); err != nil {
				return fmt.Errorf("restore %s: %w", t.Name, err)
			}
			batch = batch[:0]
		}
	}
	if sum := hex.EncodeToString(h.Sum(nil)); n != t.Rows || sum != t.SHA256 {
		return fmt.Errorf("the backup's %s is damaged: it holds %d rows (sha256 %s), and its manifest says %d (%s)",
			t.Name, n, sum, t.Rows, t.SHA256)
	}
	if len(batch) > 0 && load != nil {
		if err := load(batch); err != nil {
			return fmt.Errorf("restore %s: %w", t.Name, err)
		}
	}
	return nil
}
