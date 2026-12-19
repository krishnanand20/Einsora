package backup_test

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/store/backup"
	"github.com/krishnanand20/einsora/controlplane/internal/store/pgstore"
	"github.com/krishnanand20/einsora/controlplane/internal/store/sqlitestore"
	"github.com/krishnanand20/einsora/controlplane/internal/store/storetest"
)

// Every table is in a backup or listed as left out, with exactly the schema's columns.
func TestTablesMatchTheSchema(t *testing.T) {
	covered := map[string]bool{}
	for _, tb := range backup.Tables() {
		var names []string
		for _, c := range tb.Columns {
			names = append(names, c.Name)
		}
		want, ok := storetest.SchemaColumns[tb.Name]
		if !ok || !slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(want))) {
			t.Errorf("%s: columns %v, want %v", tb.Name, names, want)
		}
		for _, k := range tb.Key {
			if !slices.Contains(names, k) {
				t.Errorf("%s: key %s isn't a column", tb.Name, k)
			}
		}
		if covered[tb.Name] {
			t.Errorf("%s is listed twice", tb.Name)
		}
		covered[tb.Name] = true
	}
	for _, s := range backup.Skips() {
		if _, ok := storetest.SchemaColumns[s.Name]; !ok || covered[s.Name] || s.Why == "" {
			t.Errorf("left out %s: not a table, listed twice, or no reason", s.Name)
		}
		covered[s.Name] = true
	}
	for name := range storetest.SchemaColumns {
		if !covered[name] {
			t.Errorf("%s is neither in a backup nor left out of one", name)
		}
	}
}

// Each column's type matches how SQLite declares it, and each table comes after the ones it
// refers to, and refers to none a backup leaves out.
func TestTypesAndOrderMatchSQLite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := sqlitestore.Migrate(ctx, path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	declared := map[backup.Type]string{
		backup.Text: "TEXT", backup.UUID: "TEXT", backup.Time: "TEXT", backup.JSON: "TEXT",
		backup.Int: "INTEGER", backup.Bool: "INTEGER", backup.Bytes: "BLOB",
	}
	var skipped []string
	for _, s := range backup.Skips() {
		skipped = append(skipped, s.Name)
	}
	loaded := map[string]bool{}
	for _, tb := range backup.Tables() {
		types := map[string]string{}
		rows, err := db.QueryContext(ctx, `SELECT name, type FROM pragma_table_info(?)`, tb.Name)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, ty string
			if err := rows.Scan(&name, &ty); err != nil {
				t.Fatal(err)
			}
			types[name] = ty
		}
		_ = rows.Close()
		for _, c := range tb.Columns {
			if types[c.Name] != declared[c.Type] {
				t.Errorf("%s.%s is %s in SQLite, so it can't be %s", tb.Name, c.Name, types[c.Name], c.Type)
			}
		}
		rows, err = db.QueryContext(ctx, `SELECT "table" FROM pragma_foreign_key_list(?)`, tb.Name)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var ref string
			if err := rows.Scan(&ref); err != nil {
				t.Fatal(err)
			}
			if ref != tb.Name && !loaded[ref] || slices.Contains(skipped, ref) {
				t.Errorf("%s refers to %s, which isn't restored before it", tb.Name, ref)
			}
		}
		_ = rows.Close()
		loaded[tb.Name] = true
	}
}

var t0 = time.Date(2026, 3, 1, 10, 0, 0, 123456000, time.UTC) // microseconds: what Postgres keeps

const (
	tenant   = "10000000-0000-4000-8000-000000000001"
	owner    = "20000000-0000-4000-8000-000000000001"
	member   = "20000000-0000-4000-8000-000000000002"
	machine  = "30000000-0000-4000-8000-000000000001"
	taking   = "40000000-0000-4000-8000-000000000001" // replica 3, taking replica 2's place
	replica2 = "40000000-0000-4000-8000-000000000002"
	endpoint = "40000000-0000-4000-8000-000000000003" // after both of its replicas, in key order
	failed   = "40000000-0000-4000-8000-000000000004"
	notebook = "40000000-0000-4000-8000-000000000005"
	key      = "80000000-0000-4000-8000-000000000001"
)

type row map[string]any

// fixture has rows in every table a backup holds, with every column set in at least one.
// JSON is written as Postgres's jsonb gives it back (shorter keys first), so it round-trips byte for byte.
func fixture() map[string][]row {
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	wl := func(id, kind, state string, more row) row {
		r := row{"id": id, "tenant_id": tenant, "name": "llm", "kind": kind, "state": state, "image_id": "openai-endpoint",
			"gpu_class": "l40s-48gb", "gpu_count": int64(1), "params": `{"port":"8000","model":"hf://org/m"}`,
			"created_by": "owner@acme.test", "created_at": at(10 * time.Minute), "updated_at": at(11 * time.Minute),
			"region": "local", "attempt": int64(0), "fallback": `[]`, "fallback_after_s": int64(0), "replica": int64(1),
			"restarting": false, "restarts": int64(0)}
		maps.Copy(r, more)
		return r
	}
	return map[string][]row{
		"tenants": {{"id": tenant, "slug": "acme", "name": "Acme <Labs> & \"Co\" ✓ 日本", "tier": "trusted", "created_at": t0}},
		"users": {
			{"id": owner, "tenant_id": tenant, "email": "owner@acme.test", "password_hash": "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA",
				"created_at": t0, "role": "owner"},
			{"id": member, "tenant_id": tenant, "email": "member@acme.test", "password_hash": "$argon2id$x",
				"created_at": at(time.Second), "disabled_at": at(2 * time.Hour), "role": "member"},
		},
		"quotas": {
			{"tenant_id": tenant, "gpu_class": "a10-24gb", "max_gpus": int64(1)},
			{"tenant_id": tenant, "gpu_class": "l40s-48gb", "max_gpus": int64(4), "max_gpus_per_person": int64(2)},
		},
		"account_quotas": {{"tenant_id": tenant, "user_id": member, "gpu_class": "l40s-48gb", "max_gpus": int64(1)}},
		"api_tokens": {
			{"id": "50000000-0000-4000-8000-000000000001", "user_id": owner, "name": "laptop", "prefix": "tok_abcd", "token_hash": "th1",
				"created_at": t0, "expires_at": at(90 * 24 * time.Hour), "last_used_at": at(time.Hour)},
			{"id": "50000000-0000-4000-8000-000000000002", "user_id": owner, "name": "old", "prefix": "tok_efgh", "token_hash": "th2",
				"created_at": t0, "revoked_at": at(time.Minute)},
		},
		"invites": {
			{"id": "60000000-0000-4000-8000-000000000001", "tenant_id": tenant, "email": "new@acme.test", "role": "admin", "token_hash": "ih1",
				"created_by": owner, "created_at": t0, "expires_at": at(7 * 24 * time.Hour), "accepted_at": at(time.Hour)},
			{"id": "60000000-0000-4000-8000-000000000002", "tenant_id": tenant, "email": "no@acme.test", "role": "member", "token_hash": "ih2",
				"created_by": owner, "created_at": t0, "expires_at": at(time.Hour), "revoked_at": at(time.Minute)},
		},
		"machines": {{"id": machine, "tenant_id": tenant, "name": "mac-studio", "region": "local", "os": "darwin", "arch": "arm64",
			"accelerators": `[{"kind":"apple","count":1}]`, "sharing": "private", "last_seen_at": at(3 * time.Hour), "created_at": t0,
			"cpus": int64(24), "memory_mib": int64(196608)}},
		"agent_enrollments": {
			{"id": "70000000-0000-4000-8000-000000000001", "tenant_id": tenant, "machine_id": machine, "name": "mac-studio", "region": "local",
				"token_hash": "eh1", "created_at": t0, "expires_at": at(15 * time.Minute), "used_at": at(5 * time.Minute),
				"public_key_hash": "pk1", "expected_fingerprint": "fp0"},
			{"id": "70000000-0000-4000-8000-000000000002", "tenant_id": tenant, "machine_id": machine, "name": "spare", "region": "local",
				"token_hash": "eh2", "created_at": t0, "expires_at": at(15 * time.Minute), "revoked_at": at(time.Minute),
				"public_key_hash": "", "expected_fingerprint": ""},
		},
		"agent_certificates": {{"machine_id": machine, "tenant_id": tenant, "fingerprint": "fp1", "certificate": []byte{0x30, 0x82, 0x00, 0xff, '\n', '"'},
			"not_before": t0, "not_after": at(90 * 24 * time.Hour), "revoked_at": at(24 * time.Hour), "previous_fingerprint": "fp0"}},
		"workloads": {
			wl(taking, "endpoint", "provisioning", row{"machine_id": machine, "placed_class": "l40s-48gb", "driver": "macos-native",
				"attempt": int64(1), "user_id": owner, "replica_of": endpoint, "replica": int64(3), "replaces": replica2}),
			wl(replica2, "endpoint", "running", row{"machine_id": machine, "placed_class": "a10-24gb", "driver": "macos-native",
				"attempt": int64(2), "fallback": `["a10-24gb"]`, "fallback_after_s": int64(300), "user_id": owner, "replica_of": endpoint, "replica": int64(2)}),
			wl(endpoint, "endpoint", "running", row{"machine_id": machine, "placed_class": "l40s-48gb", "driver": "macos-native",
				"attempt": int64(1), "user_id": owner}),
			wl(failed, "endpoint", "failed", row{"name": "flaky", "restarts": int64(2), "restart_at": at(20 * time.Minute)}),
			wl(notebook, "notebook", "pending", row{"name": "nb", "image_id": "jupyter", "params": `{}`, "restarting": true}),
		},
		"workload_events": {
			{"id": int64(1), "workload_id": endpoint, "to_state": "pending", "reason": "created by owner@acme.test", "at": t0},
			{"id": int64(2), "workload_id": endpoint, "from_state": "pending", "to_state": "provisioning",
				"reason": "admitted: 1 × l40s-48gb\nline two \"quoted\" \\ back", "at": at(time.Second),
				"attempt": int64(1), "placed_class": "l40s-48gb", "machine_id": machine},
			{"id": int64(7), "workload_id": failed, "from_state": "running", "to_state": "failed", "reason": "workload failed", "at": at(2 * time.Second)},
		},
		"usage_records": {
			{"workload_id": endpoint, "period_start": t0, "tenant_id": tenant, "gpu_class": "l40s-48gb", "gpu_count": int64(1),
				"seconds": int64(3600), "created_at": at(time.Hour), "region": "local", "machine_id": machine, "attempt": int64(1)},
			{"workload_id": endpoint, "period_start": t0, "tenant_id": tenant, "gpu_class": "l40s-48gb", "gpu_count": int64(1),
				"seconds": int64(0), "created_at": at(time.Hour), "region": "local", "attempt": int64(0)},
		},
		"endpoint_keys": {
			{"id": key, "tenant_id": tenant, "workload_id": endpoint, "created_by": owner, "name": "app", "prefix": "tek_abcd", "token_hash": "kh1",
				"created_at": t0, "last_used_at": at(4 * time.Hour), "requests_per_minute": int64(600)},
			{"id": "80000000-0000-4000-8000-000000000002", "tenant_id": tenant, "workload_id": endpoint, "created_by": member, "name": "gone",
				"prefix": "tek_efgh", "token_hash": "kh2", "created_at": t0, "expires_at": at(time.Hour), "revoked_at": at(time.Minute),
				"requests_per_minute": int64(0)},
		},
		"inference_usage": {{"tenant_id": tenant, "workload_id": endpoint, "period_start": t0, "via": "endpoint_key", "credential_id": key,
			"user_id": owner, "requests": int64(1) << 40, "errors": int64(2), "prompt_tokens": int64(3), "completion_tokens": int64(4),
			"unreported": int64(0), "limited": int64(5)}},
		"activity": {
			{"id": int64(3), "tenant_id": tenant, "at": t0, "request_id": "req-1", "actor": "owner@acme.test", "user_id": owner,
				"credential": "token tok_abcd", "action": "workload.launch", "target": "llm", "detail": "replicas 3", "status": int64(202), "error_code": ""},
			{"id": int64(9), "tenant_id": tenant, "at": at(time.Second), "request_id": "req-2", "actor": "someone@else.test",
				"credential": "session", "action": "sign_in", "target": "", "detail": "", "status": int64(401), "error_code": "unauthorized"},
		},
		"workload_output": {
			{"id": int64(5), "workload_id": endpoint, "seq": int64(1), "stream": "stdout", "at": t0, "content": "hello ✓\ttabs\nand a newline", "redactions": int64(0)},
			{"id": int64(6), "workload_id": endpoint, "seq": int64(2), "stream": "einsora", "at": at(time.Second), "content": "[redacted]", "redactions": int64(1)},
		},
		"workload_output_seq": {{"workload_id": endpoint, "last_seq": int64(2)}},
		"workload_output_state": {{"workload_id": endpoint, "stream": "stdout", "source": "agent", "next_offset": int64(100),
			"stored_bytes": int64(90), "lost_bytes": int64(1), "trimmed_bytes": int64(2), "expired_bytes": int64(3)}},
	}
}

// fixtureSource serves rows as a store would, in each table's key order.
type fixtureSource struct {
	version int64
	rows    map[string][]row
}

func newFixture(t *testing.T) fixtureSource {
	t.Helper()
	v, err := backup.SchemaVersion()
	if err != nil {
		t.Fatal(err)
	}
	return fixtureSource{version: v, rows: fixture()}
}

func (f fixtureSource) Kind() string { return "fixture" }

func (f fixtureSource) Snapshot(_ context.Context, fn func(int64, backup.Reader) error) error {
	return fn(f.version, f)
}

func (f fixtureSource) Rows(_ context.Context, tb backup.Table, fn func([]any) error) error {
	rows := slices.Clone(f.rows[tb.Name])
	slices.SortFunc(rows, func(a, b row) int {
		for _, k := range tb.Key {
			if c := compare(a[k], b[k]); c != 0 {
				return c
			}
		}
		return 0
	})
	for _, r := range rows {
		vals := make([]any, len(tb.Columns))
		for i, c := range tb.Columns {
			vals[i] = r[c.Name]
		}
		if err := fn(vals); err != nil {
			return err
		}
	}
	return nil
}

func compare(a, b any) int {
	switch a := a.(type) {
	case string:
		return strings.Compare(a, b.(string))
	case int64:
		return cmp.Compare(a, b.(int64))
	case time.Time:
		return a.Compare(b.(time.Time))
	}
	return 0
}

// The fixture covers every column with a value, so every type's conversion is tested.
func TestFixtureSetsEveryColumn(t *testing.T) {
	rows := fixture()
	for _, tb := range backup.Tables() {
		for _, c := range tb.Columns {
			if !slices.ContainsFunc(rows[tb.Name], func(r row) bool { return r[c.Name] != nil }) {
				t.Errorf("no row of the fixture sets %s.%s", tb.Name, c.Name)
			}
		}
	}
}

type made struct {
	zip      []byte
	manifest backup.Manifest
}

func write(t *testing.T, src backup.Source) made {
	t.Helper()
	var buf bytes.Buffer
	m, err := backup.Write(context.Background(), src, &buf, "test", t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return made{buf.Bytes(), m}
}

func restore(t *testing.T, dst backup.Target, b []byte) (backup.Manifest, error) {
	t.Helper()
	return backup.Restore(context.Background(), dst, bytes.NewReader(b), int64(len(b)))
}

func sqliteTarget(t *testing.T, path string) *sqlitestore.RestoreTarget {
	t.Helper()
	dst, err := sqlitestore.OpenRestoreTarget(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })
	return dst
}

func sqliteSource(t *testing.T, path string) *sqlitestore.BackupSource {
	t.Helper()
	src, err := sqlitestore.OpenBackupSource(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	return src
}

// sameTables checks two backups hold the same rows: the same files, byte for byte.
func sameTables(t *testing.T, want, got backup.Manifest) {
	t.Helper()
	if !slices.EqualFunc(want.Tables, got.Tables, func(a, b backup.TableFile) bool {
		return a.Name == b.Name && a.Rows == b.Rows && a.SHA256 == b.SHA256 && slices.Equal(a.Columns, b.Columns)
	}) {
		for i := range min(len(want.Tables), len(got.Tables)) {
			if w, g := want.Tables[i], got.Tables[i]; w.SHA256 != g.SHA256 || w.Rows != g.Rows {
				t.Errorf("%s: %d rows (%s), want %d (%s)", w.Name, g.Rows, g.SHA256[:8], w.Rows, w.SHA256[:8])
			}
		}
		t.Fatalf("the backups differ")
	}
}

// A backup restored into SQLite and backed up again is the same, byte for byte, and the restored
// store works.
func TestRoundTripThroughSQLite(t *testing.T) {
	ctx := context.Background()
	first := write(t, newFixture(t))
	if first.manifest.Rows() == 0 || first.manifest.Source != "fixture" || len(first.manifest.Skipped) != len(backup.Skips()) {
		t.Fatalf("manifest = %+v", first.manifest)
	}
	path := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := restore(t, sqliteTarget(t, path), first.zip); err != nil {
		t.Fatal(err)
	}
	again := write(t, sqliteSource(t, path))
	sameTables(t, first.manifest, again.manifest)

	st, err := sqlitestore.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	err = st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil || tn.Name != "Acme <Labs> & \"Co\" ✓ 日本" {
			t.Errorf("tenant = %+v, %v", tn, err)
		}
		w, err := q.GetWorkload(ctx, uuid.MustParse(tenant), uuid.MustParse(failed))
		if err != nil || w.Restarts != 2 || !w.RestartAt.Equal(t0.Add(20*time.Minute)) {
			t.Errorf("workload = %+v, %v", w, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A backup made at an older schema version is loaded at that version and migrated up, as an upgrade would.
func TestRestoreMigratesAnOlderBackup(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.version = 19
	var tables []backup.Table
	for _, tb := range backup.Tables() {
		if tb.Name == "workloads" {
			tb.Columns = slices.DeleteFunc(slices.Clone(tb.Columns), func(c backup.Column) bool {
				return c.Name == "restarts" || c.Name == "restart_at"
			})
		}
		tables = append(tables, tb)
	}
	for _, r := range f.rows["workloads"] {
		delete(r, "restarts")
		delete(r, "restart_at")
	}
	var buf bytes.Buffer
	if _, err := backup.WriteAt(ctx, f, &buf, t0, 19, tables); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "einsora.db")
	dst := sqliteTarget(t, path)
	m, err := restore(t, dst, buf.Bytes())
	if err != nil || m.SchemaVersion != 19 {
		t.Fatalf("restore: %v (%+v)", err, m)
	}
	latest, _ := backup.SchemaVersion()
	if v, err := dst.Version(ctx); err != nil || v != latest {
		t.Fatalf("schema version %d, %v; want %d", v, err, latest)
	}
	st, err := sqlitestore.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.InTx(ctx, func(q store.Queries) error {
		w, err := q.GetWorkload(ctx, uuid.MustParse(tenant), uuid.MustParse(failed))
		if err != nil || w.Restarts != 0 || !w.RestartAt.IsZero() || w.State != domain.StateFailed {
			t.Errorf("workload from the older backup = %+v, %v; want it failed with no restart", w, err)
		}
		return nil
	})
}

// rezip copies a backup, changing files with edit (nil drops one) and adding extra.
func rezip(t *testing.T, b []byte, edit func(name string, data []byte) []byte, extra map[string]string) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	put := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if data = edit(f.Name, data); data != nil {
			put(f.Name, data)
		}
	}
	for name, data := range extra {
		put(name, []byte(data))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func editManifest(t *testing.T, change func(m map[string]any)) func(string, []byte) []byte {
	return func(name string, data []byte) []byte {
		if name != "manifest.json" {
			return data
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		change(m)
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

// A backup that's cut short, changed, or not one is refused before the database is touched.
func TestRestoreRefusesADamagedBackup(t *testing.T) {
	first := write(t, newFixture(t)).zip
	latest, _ := backup.SchemaVersion()
	keep := func(_ string, data []byte) []byte { return data }
	for _, tc := range []struct {
		name, want string
		backup     []byte
	}{
		{"cut short", "cut short", first[:len(first)/2]},
		{"a row changed", "is damaged", rezip(t, first, func(name string, data []byte) []byte {
			if name == "tables/tenants.jsonl" {
				return bytes.Replace(data, []byte("acme"), []byte("acmf"), 1)
			}
			return data
		}, nil)},
		{"a row added", "is damaged", rezip(t, first, func(name string, data []byte) []byte {
			if name == "tables/quotas.jsonl" {
				return append(data, data[:bytes.IndexByte(data, '\n')+1]...)
			}
			return data
		}, nil)},
		{"a table missing", "has no file for", rezip(t, first, func(name string, data []byte) []byte {
			if name == "tables/activity.jsonl" {
				return nil
			}
			return data
		}, nil)},
		{"an extra file", "which its manifest doesn't list", rezip(t, first, keep, map[string]string{"run.sh": "rm -rf /"})},
		{"a name that isn't one", "lists a table as", rezip(t, first, editManifest(t, func(m map[string]any) {
			m["tables"].([]any)[0].(map[string]any)["name"] = `tenants"; DROP TABLE users; --`
		}), nil)},
		{"an unknown type", "describes a column", rezip(t, first, editManifest(t, func(m map[string]any) {
			m["tables"].([]any)[0].(map[string]any)["columns"].([]any)[0].(map[string]any)["type"] = "money"
		}), nil)},
		{"a newer einsora's", "newer than this one", rezip(t, first, editManifest(t, func(m map[string]any) {
			m["schema_version"] = latest + 1
		}), nil)},
		{"another format", "this einsora reads", rezip(t, first, editManifest(t, func(m map[string]any) {
			m["format"] = "einsora-backup/2"
		}), nil)},
		{"no manifest", "has no manifest.json", rezip(t, first, func(name string, data []byte) []byte {
			if name == "manifest.json" {
				return nil
			}
			return data
		}, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := sqliteTarget(t, filepath.Join(t.TempDir(), "einsora.db"))
			_, err := restore(t, dst, tc.backup)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("restore = %v, want an error saying %q", err, tc.want)
			}
			if v, err := dst.Version(context.Background()); err != nil || v != 0 {
				t.Errorf("after a refused restore the database is at schema version %d (%v), want untouched", v, err)
			}
		})
	}
}

// A restore goes only into an empty database, and leaves one that isn't as it was.
func TestRestoreRefusesADatabaseInUse(t *testing.T) {
	ctx := context.Background()
	first := write(t, newFixture(t))
	path := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := restore(t, sqliteTarget(t, path), first.zip); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(t, sqliteTarget(t, path), first.zip); !errors.Is(err, backup.ErrNotEmpty) {
		t.Fatalf("restoring twice = %v, want ErrNotEmpty", err)
	}
	sameTables(t, first.manifest, write(t, sqliteSource(t, path)).manifest)

	// A database einsora up has already migrated is newer than an older backup, and refused too.
	newer := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := sqlitestore.Migrate(ctx, newer); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	var buf bytes.Buffer
	if _, err := backup.WriteAt(ctx, f, &buf, t0, f.version-1, backup.Tables()); err == nil {
		t.Fatal("a source at another version than the one asked for was backed up")
	}
	f.version--
	buf.Reset()
	if _, err := backup.WriteAt(ctx, f, &buf, t0, f.version, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(t, sqliteTarget(t, newer), buf.Bytes()); !errors.Is(err, backup.ErrNewerDatabase) {
		t.Fatalf("restoring an older backup into a migrated database = %v, want ErrNewerDatabase", err)
	}
}

// A database in use is refused before anything changes it, even one on an older schema version
// that a restore would otherwise migrate first.
func TestRestoreLeavesADatabaseInUseAsItWas(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "einsora.db")
	dst := sqliteTarget(t, path)
	if err := dst.MigrateTo(ctx, 19); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, slug, name, tier, created_at)
		VALUES ('90000000-0000-4000-8000-000000000001', 'live', 'Live', 'trusted', '2026-01-01T00:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(t, dst, write(t, newFixture(t)).zip); !errors.Is(err, backup.ErrNotEmpty) {
		t.Fatalf("restoring into a database in use = %v, want ErrNotEmpty", err)
	}
	if v, err := dst.Version(ctx); err != nil || v != 19 {
		t.Errorf("the database in use is at schema version %d (%v) after a refused restore, want 19, as it was", v, err)
	}
}

// Another program's database is refused before anything is written to it, migrations' own table
// included, whatever its tables are called.
func TestRestoreLeavesAnotherProgramsDatabaseAsItWas(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "notes.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, `CREATE TABLE "my ""notes""" (body TEXT); INSERT INTO "my ""notes""" VALUES ('mine')`); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(t, sqliteTarget(t, path), write(t, newFixture(t)).zip); !errors.Is(err, backup.ErrNotEmpty) {
		t.Fatalf("restoring into another program's database = %v, want ErrNotEmpty", err)
	}
	var tables []string
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tables, []string{`my "notes"`}) {
		t.Errorf("after a refused restore, the database holds tables %q, want only [my \"notes\"], as it was", tables)
	}
}

// reseal rebuilds a backup after edit changes its manifest or files, with every table's row count
// and SHA-256 made to match again, as someone forging one would.
func reseal(t *testing.T, b []byte, edit func(m *backup.Manifest, files map[string][]byte)) []byte {
	t.Helper()
	files := map[string][]byte{}
	_ = rezip(t, b, func(name string, data []byte) []byte { files[name] = data; return data }, nil)
	var m backup.Manifest
	if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
		t.Fatal(err)
	}
	delete(files, "manifest.json")
	edit(&m, files)
	for i, tf := range m.Tables {
		data := files[tf.File]
		sum := sha256.Sum256(data)
		m.Tables[i].SHA256 = hex.EncodeToString(sum[:])
		m.Tables[i].Rows = int64(bytes.Count(data, []byte("\n")))
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for name, data := range files {
		w, _ := zw.Create(name)
		_, _ = w.Write(data)
	}
	w, _ := zw.Create("manifest.json")
	_, _ = w.Write(raw)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A backup whose checksums match but whose tables don't (one forged, or edited and resealed) is
// refused: it can't restore into a table backups leave out, such as sessions, and can't quietly
// leave out a table or column. Nothing is written.
func TestRestoreRefusesABackupThatDoesntMatchItsSchema(t *testing.T) {
	first := write(t, newFixture(t)).zip
	table := func(m *backup.Manifest, name string) *backup.TableFile {
		for i := range m.Tables {
			if m.Tables[i].Name == name {
				return &m.Tables[i]
			}
		}
		t.Fatalf("no %s", name)
		return nil
	}
	drop := func(m *backup.Manifest, files map[string][]byte, name string) {
		delete(files, table(m, name).File)
		m.Tables = slices.DeleteFunc(m.Tables, func(tf backup.TableFile) bool { return tf.Name == name })
	}
	for _, tc := range []struct {
		name, want string
		edit       func(m *backup.Manifest, files map[string][]byte)
	}{
		{"it restores sessions, which backups leave out", "which backups leave out", func(m *backup.Manifest, files map[string][]byte) {
			m.Skipped = slices.DeleteFunc(m.Skipped, func(s backup.Skipped) bool { return s.Name == "sessions" })
			m.Tables = append(m.Tables, backup.TableFile{Name: "sessions", File: "tables/sessions.jsonl", Columns: []backup.Column{
				{Name: "token_hash", Type: backup.Text}, {Name: "user_id", Type: backup.UUID},
				{Name: "created_at", Type: backup.Time}, {Name: "expires_at", Type: backup.Time}}})
			files["tables/sessions.jsonl"] = []byte(`["planted","` + owner + `","2026-03-01T10:00:00Z","2036-03-01T10:00:00Z"]` + "\n")
		}},
		{"it says it left out users", "which backups don't leave out", func(m *backup.Manifest, files map[string][]byte) {
			drop(m, files, "users")
			m.Skipped = append(m.Skipped, backup.Skipped{Name: "users", Why: "trust me"})
		}},
		{"activity is quietly missing", "it has no activity", func(m *backup.Manifest, files map[string][]byte) {
			drop(m, files, "activity")
		}},
		{"a column is missing", "with columns", func(m *backup.Manifest, files map[string][]byte) {
			tf := table(m, "tenants")
			i := slices.IndexFunc(tf.Columns, func(c backup.Column) bool { return c.Name == "tier" })
			tf.Columns = slices.Delete(tf.Columns, i, i+1)
			var out []byte
			for _, line := range bytes.Split(bytes.TrimSuffix(files[tf.File], []byte("\n")), []byte("\n")) {
				var row []json.RawMessage
				if err := json.Unmarshal(line, &row); err != nil {
					t.Fatal(err)
				}
				line, _ = json.Marshal(slices.Delete(row, i, i+1))
				out = append(append(out, line...), '\n')
			}
			files[tf.File] = out
		}},
		{"a column's type is changed", "describes tenants.created_at as text", func(m *backup.Manifest, _ map[string][]byte) {
			tf := table(m, "tenants")
			for i := range tf.Columns {
				if tf.Columns[i].Name == "created_at" {
					tf.Columns[i].Type = backup.Text
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dst := sqliteTarget(t, filepath.Join(t.TempDir(), "einsora.db"))
			_, err := restore(t, dst, reseal(t, first, tc.edit))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("restore = %v, want an error saying %q", err, tc.want)
			}
			schema, err := dst.Schema(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for name := range schema {
				if n, err := dst.Count(ctx, name); err != nil || n != 0 {
					t.Errorf("after a refused restore %s holds %d rows (%v), want none", name, n, err)
				}
			}
		})
	}
	// Resealed unchanged, it restores: the checks above are what refused the others.
	if _, err := restore(t, sqliteTarget(t, filepath.Join(t.TempDir(), "einsora.db")),
		reseal(t, first, func(*backup.Manifest, map[string][]byte) {})); err != nil {
		t.Fatalf("a resealed, unchanged backup: %v", err)
	}
}

// A backup is never made from a store at another schema version, or of text that isn't UTF-8.
func TestBackupRefuses(t *testing.T) {
	f := newFixture(t)
	f.version--
	if _, err := backup.Write(context.Background(), f, io.Discard, "test", t0); err == nil || !strings.Contains(err.Error(), "einsora migrate") {
		t.Errorf("backing up an older store = %v", err)
	}
	f = newFixture(t)
	f.rows["tenants"][0]["name"] = "bad \xff text"
	if _, err := backup.Write(context.Background(), f, io.Discard, "test", t0); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("backing up text that isn't UTF-8 = %v", err)
	}
}

// A backup of SQLite doesn't hold up a server writing to the same file, and sees one moment only.
func TestBackingUpSQLiteLetsTheServerWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := restore(t, sqliteTarget(t, path), write(t, newFixture(t)).zip); err != nil {
		t.Fatal(err)
	}
	st, err := sqlitestore.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	src := sqliteSource(t, path)
	err = src.Snapshot(ctx, func(_ int64, r backup.Reader) error {
		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := st.InTx(wctx, func(q store.Queries) error {
			return q.CreateTenant(wctx, domain.Tenant{ID: uuid.New(), Slug: "later", Name: "later", Tier: domain.TierUntrusted, CreatedAt: t0})
		}); err != nil {
			t.Fatalf("the server couldn't write during a backup: %v", err)
		}
		var n int
		tenants := backup.Tables()[0]
		if err := r.Rows(ctx, tenants, func([]any) error { n++; return nil }); err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("the backup saw %d tenants, want the 1 there when it began", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pgSchema is a throwaway schema in the test database, as pgstore's upgrade test uses.
func pgSchema(t *testing.T) string {
	t.Helper()
	base := os.Getenv("EINSORA_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set EINSORA_TEST_DATABASE_URL to run Postgres store tests (make test-cp-pg)")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(ctx) })
	schema := "backup_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "search_path=" + schema
}

// A backup moves from SQLite to Postgres and back unchanged, byte for byte, and Postgres numbers
// new rows after the ones restored.
func TestRoundTripThroughPostgres(t *testing.T) {
	url := pgSchema(t)
	ctx := context.Background()
	first := write(t, newFixture(t))
	lite := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := restore(t, sqliteTarget(t, lite), first.zip); err != nil {
		t.Fatal(err)
	}
	fromSQLite := write(t, sqliteSource(t, lite))

	dst, err := pgstore.OpenRestoreTarget(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })
	if _, err := restore(t, dst, fromSQLite.zip); err != nil {
		t.Fatal(err)
	}
	src, err := pgstore.OpenBackupSource(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	fromPostgres := write(t, src)
	sameTables(t, first.manifest, fromPostgres.manifest)

	back := filepath.Join(t.TempDir(), "einsora.db")
	if _, err := restore(t, sqliteTarget(t, back), fromPostgres.zip); err != nil {
		t.Fatal(err)
	}
	sameTables(t, first.manifest, write(t, sqliteSource(t, back)).manifest)

	if _, err := restore(t, dst, fromSQLite.zip); !errors.Is(err, backup.ErrNotEmpty) {
		t.Errorf("restoring into Postgres twice = %v, want ErrNotEmpty", err)
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	for table, want := range map[string]int64{"workload_events": 8, "activity": 10, "workload_output": 7} {
		var next int64
		if err := conn.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence($1, 'id'))`, table).Scan(&next); err != nil || next != want {
			t.Errorf("%s numbers its next row %d (%v), want %d", table, next, err, want)
		}
	}
}
