package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/krishnanand20/einsora/controlplane/internal/store/backup"
	"github.com/krishnanand20/einsora/controlplane/migrations"
)

// BackupSource reads a Postgres database for einsora backup (ADR-0041).
type BackupSource struct{ pool *pgxpool.Pool }

// OpenBackupSource connects to the database at url to back it up.
func OpenBackupSource(ctx context.Context, url string) (*BackupSource, error) {
	st, err := Open(ctx, url)
	if err != nil {
		return nil, err
	}
	return &BackupSource{pool: st.pool}, nil
}

func (s *BackupSource) Kind() string { return "postgres" }
func (s *BackupSource) Close() error { s.pool.Close(); return nil }

// Snapshot reads everything in one repeatable-read, read-only transaction, as pg_dump does: one
// consistent snapshot, while the server carries on writing.
func (s *BackupSource) Snapshot(ctx context.Context, fn func(int64, backup.Reader) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // it only read
	var version int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version_id), 0) FROM goose_db_version`).Scan(&version); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	return fn(version, backupReader{tx})
}

type backupReader struct{ tx pgx.Tx }

// Rows reads UUIDs and JSON as text, and orders text keys byte by byte (COLLATE "C"), as SQLite
// does, so both write a table's rows in the same order.
func (r backupReader) Rows(ctx context.Context, t backup.Table, row func([]any) error) error {
	exprs := make([]string, len(t.Columns))
	types := map[string]backup.Type{}
	for i, c := range t.Columns {
		exprs[i] = quoteIdent(c.Name)
		if c.Type == backup.UUID || c.Type == backup.JSON {
			exprs[i] += "::text"
		}
		types[c.Name] = c.Type
	}
	keys := make([]string, len(t.Key))
	for i, k := range t.Key {
		keys[i] = quoteIdent(k)
		if types[k] == backup.Text {
			keys[i] += ` COLLATE "C"`
		}
	}
	rows, err := r.tx.Query(ctx, `SELECT `+strings.Join(exprs, ", ")+` FROM `+quoteIdent(t.Name)+
		` ORDER BY `+strings.Join(keys, ", "))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		dest := make([]any, len(t.Columns))
		for i, c := range t.Columns {
			switch c.Type {
			case backup.Int:
				dest[i] = new(*int64)
			case backup.Bool:
				dest[i] = new(*bool)
			case backup.Time:
				dest[i] = new(*time.Time)
			case backup.Bytes:
				dest[i] = new([]byte)
			default:
				dest[i] = new(*string)
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		out := make([]any, len(dest))
		for i, d := range dest {
			out[i] = deref(d)
		}
		if err := row(out); err != nil {
			return err
		}
	}
	return rows.Err()
}

// deref turns a scanned value into a backup value: nil for NULL.
func deref(d any) any {
	switch d := d.(type) {
	case **int64:
		if *d != nil {
			return **d
		}
	case **bool:
		if *d != nil {
			return **d
		}
	case **time.Time:
		if *d != nil {
			return (**d).UTC()
		}
	case **string:
		if *d != nil {
			return **d
		}
	case *[]byte:
		if *d != nil {
			return *d
		}
	}
	return nil
}

// quoteIdent quotes a table or column name, which a backup's manifest checked is a plain identifier.
func quoteIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// RestoreTarget is a Postgres database einsora restore loads a backup into (ADR-0041).
type RestoreTarget struct {
	pool *pgxpool.Pool
	db   *sql.DB // for goose
}

// OpenRestoreTarget connects to the database at url to restore into it, without migrating it.
func OpenRestoreTarget(ctx context.Context, url string) (*RestoreTarget, error) {
	st, err := Open(ctx, url)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		st.Close()
		return nil, err
	}
	return &RestoreTarget{pool: st.pool, db: db}, nil
}

func (t *RestoreTarget) Kind() string { return "postgres" }
func (t *RestoreTarget) Close() error { t.pool.Close(); return t.db.Close() }

func (t *RestoreTarget) provider() (*goose.Provider, error) {
	return goose.NewProvider(goose.DialectPostgres, t.db, migrations.Postgres)
}

func (t *RestoreTarget) Version(ctx context.Context) (int64, error) {
	p, err := t.provider()
	if err != nil {
		return 0, err
	}
	return p.GetDBVersion(ctx)
}

// Schema lists the tables (ordinary and partitioned, not views) and their columns in the current
// schema, from the catalog, which shows every table whatever this role may do with it.
func (t *RestoreTarget) Schema(ctx context.Context) (map[string][]string, error) {
	rows, err := t.pool.Query(ctx, `SELECT c.relname, a.attname FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
		WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
		  AND c.relname <> 'goose_db_version'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, err
		}
		out[table] = append(out[table], column)
	}
	return out, rows.Err()
}

func (t *RestoreTarget) Count(ctx context.Context, table string) (int64, error) {
	var n int64
	err := t.pool.QueryRow(ctx, `SELECT count(*) FROM `+quoteIdent(table)).Scan(&n)
	return n, err
}

func (t *RestoreTarget) MigrateTo(ctx context.Context, version int64) error {
	p, err := t.provider()
	if err != nil {
		return err
	}
	_, err = p.UpTo(ctx, version)
	return err
}

// Load runs fn in one transaction. The references a restore can't order rows for (a replica's to
// its endpoint, and one taking another's place to that one) are deferrable (migration 00021), and
// checked at its commit.
func (t *RestoreTarget) Load(ctx context.Context, fn func(backup.Loader) error) error {
	return pgx.BeginFunc(ctx, t.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
			return err
		}
		return fn(loader{tx})
	})
}

type loader struct{ tx pgx.Tx }

// Lock takes every table in EXCLUSIVE mode, which lets others read them and no one else write, until
// the transaction ends. Like SQLite's busy timeout, it waits at most 15 seconds for writers to finish.
func (l loader) Lock(ctx context.Context, tables []string) error {
	if len(tables) == 0 {
		return nil
	}
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = quoteIdent(t)
	}
	if _, err := l.tx.Exec(ctx, `SET LOCAL lock_timeout = '15s'`); err != nil {
		return err
	}
	_, err := l.tx.Exec(ctx, `LOCK TABLE `+strings.Join(names, ", ")+` IN EXCLUSIVE MODE`)
	return err
}

func (l loader) Count(ctx context.Context, table string) (int64, error) {
	var n int64
	err := l.tx.QueryRow(ctx, `SELECT count(*) FROM `+quoteIdent(table)).Scan(&n)
	return n, err
}

// casts give each parameter its type. UUIDs and JSON arrive as text and are cast from it.
var casts = map[backup.Type]string{
	backup.Text: "::text", backup.UUID: "::text::uuid", backup.Int: "::bigint", backup.Bool: "::boolean",
	backup.Time: "::timestamptz", backup.JSON: "::text::jsonb", backup.Bytes: "::bytea",
}

// Insert sends the rows in one batch, one round trip.
func (l loader) Insert(ctx context.Context, t backup.Table, rows [][]any) error {
	names := make([]string, len(t.Columns))
	params := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cast, ok := casts[c.Type]
		if !ok {
			return fmt.Errorf("column %s has unknown type %q", c.Name, c.Type)
		}
		names[i] = quoteIdent(c.Name)
		params[i] = "$" + strconv.Itoa(i+1) + cast
	}
	query := `INSERT INTO ` + quoteIdent(t.Name) + ` (` + strings.Join(names, ", ") + `) VALUES (` + strings.Join(params, ", ") + `)`
	b := &pgx.Batch{}
	for _, row := range rows {
		b.Queue(query, row...)
	}
	br := l.tx.SendBatch(ctx, b)
	var errs []error
	for range rows {
		if _, err := br.Exec(); err != nil {
			errs = append(errs, err)
			break
		}
	}
	return errors.Join(append(errs, br.Close())...)
}

// Done moves a serial id's sequence past the largest id restored, so new rows don't collide.
func (l loader) Done(ctx context.Context, t backup.Table) error {
	for _, c := range t.Columns {
		if c.Name != "id" || c.Type != backup.Int {
			continue
		}
		_, err := l.tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence($1, 'id'), m)
			FROM (SELECT max(id) AS m FROM `+quoteIdent(t.Name)+`) x
			WHERE m IS NOT NULL AND pg_get_serial_sequence($1, 'id') IS NOT NULL`, t.Name)
		return err
	}
	return nil
}
