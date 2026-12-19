package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/krishnanand20/einsora/controlplane/internal/store/backup"
	"github.com/krishnanand20/einsora/controlplane/migrations"
)

// BackupSource reads a SQLite database for einsora backup (ADR-0041).
type BackupSource struct{ db *sql.DB }

// OpenBackupSource opens the database file at path to back it up. It never creates one. It reads
// on a connection of its own that can't write, beginning deferred transactions: in WAL mode a reader
// holds its snapshot without blocking writers, so a server using the file carries on meanwhile.
func OpenBackupSource(ctx context.Context, path string) (*BackupSource, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(abs); err != nil {
		return nil, fmt.Errorf("no sqlite database to back up at %s: %w", abs, err)
	}
	abs, checked, err := prepare(abs)
	if err != nil {
		return nil, err
	}
	db, err := open(abs, checked, "deferred", "foreign_keys(1)", "busy_timeout(15000)", "query_only(1)")
	if err != nil {
		return nil, err
	}
	return &BackupSource{db: db}, nil
}

func (s *BackupSource) Kind() string { return "sqlite" }
func (s *BackupSource) Close() error { return s.db.Close() }

// Snapshot reads everything in one read transaction, from its first query on.
func (s *BackupSource) Snapshot(ctx context.Context, fn func(int64, backup.Reader) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // it only read
	var version int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(version_id), 0) FROM goose_db_version`).Scan(&version); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	return fn(version, backupReader{tx})
}

type backupReader struct{ tx *sql.Tx }

func (r backupReader) Rows(ctx context.Context, t backup.Table, row func([]any) error) error {
	names := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		names[i] = quoteIdent(c.Name)
	}
	keys := make([]string, len(t.Key))
	for i, k := range t.Key {
		keys[i] = quoteIdent(k)
	}
	//nolint:gosec // names from backup.Tables, quoted
	rows, err := r.tx.QueryContext(ctx, `SELECT `+strings.Join(names, ", ")+` FROM `+quoteIdent(t.Name)+
		` ORDER BY `+strings.Join(keys, ", "))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	vals := make([]any, len(t.Columns))
	ptrs := make([]any, len(t.Columns))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		out := make([]any, len(vals))
		for i, v := range vals {
			if out[i], err = fromSQLite(v, t.Columns[i].Type); err != nil {
				return fmt.Errorf("column %s: %w", t.Columns[i].Name, err)
			}
		}
		if err := row(out); err != nil {
			return err
		}
	}
	return rows.Err()
}

// fromSQLite turns what SQLite holds into a backup value: times are fixed-width text, and booleans 0 or 1.
func fromSQLite(v any, ty backup.Type) (any, error) {
	switch v := v.(type) {
	case nil:
		return nil, nil
	case string:
		switch ty {
		case backup.Time:
			return time.Parse(timeLayout, v)
		case backup.Text, backup.UUID, backup.JSON:
			return v, nil
		}
	case int64:
		switch ty {
		case backup.Int:
			return v, nil
		case backup.Bool:
			if v == 0 || v == 1 {
				return v == 1, nil
			}
		}
	case []byte:
		if ty == backup.Bytes {
			return v, nil
		}
	}
	return nil, fmt.Errorf("holds %T %v, not a %s", v, v, ty)
}

// toSQLite is fromSQLite's inverse.
func toSQLite(v any) any {
	switch v := v.(type) {
	case time.Time:
		return ts(v)
	case bool:
		if v {
			return int64(1)
		}
		return int64(0)
	}
	return v
}

// quoteIdent quotes a table or column name, which a backup's manifest checked is a plain identifier.
func quoteIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// RestoreTarget is a SQLite database einsora restore loads a backup into (ADR-0041).
type RestoreTarget struct {
	path string
	db   *sql.DB
}

// OpenRestoreTarget opens the database file at path, creating it if there's none, as Open does,
// without migrating it.
func OpenRestoreTarget(ctx context.Context, path string) (*RestoreTarget, error) {
	abs, checked, err := prepare(path)
	if err != nil {
		return nil, err
	}
	db, err := connect(abs, checked)
	if err != nil {
		return nil, err
	}
	return &RestoreTarget{path: abs, db: db}, nil
}

func (t *RestoreTarget) Kind() string { return "sqlite" }
func (t *RestoreTarget) Path() string { return t.path }
func (t *RestoreTarget) Close() error { return t.db.Close() }

func (t *RestoreTarget) provider() (*goose.Provider, error) {
	return goose.NewProvider(goose.DialectSQLite3, t.db, migrations.SQLite)
}

func (t *RestoreTarget) Version(ctx context.Context) (int64, error) {
	p, err := t.provider()
	if err != nil {
		return 0, err
	}
	return p.GetDBVersion(ctx)
}

// Schema lists the tables and their columns from SQLite's catalog.
func (t *RestoreTarget) Schema(ctx context.Context) (map[string][]string, error) {
	rows, err := t.db.QueryContext(ctx, `SELECT m.name, c.name FROM sqlite_schema m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\' AND m.name <> 'goose_db_version'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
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
	err := t.db.QueryRowContext(ctx, `SELECT count(*) FROM `+quoteIdent(table)).Scan(&n)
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

// Load runs fn in one write transaction, which holds SQLite's write lock: nobody else writes
// meanwhile. SQLite checks references at its commit while defer_foreign_keys is on, which it turns
// off again by itself at the commit or rollback.
func (t *RestoreTarget) Load(ctx context.Context, fn func(backup.Loader) error) error {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
		return err
	}
	l := &loader{tx: tx, stmts: map[string]*sql.Stmt{}}
	if err := fn(l); err != nil {
		return errors.Join(err, l.close())
	}
	if err := l.close(); err != nil {
		return err
	}
	return tx.Commit()
}

type loader struct {
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
}

// Lock does nothing more: the transaction already holds SQLite's write lock.
func (l *loader) Lock(context.Context, []string) error { return nil }

func (l *loader) Count(ctx context.Context, table string) (int64, error) {
	var n int64
	err := l.tx.QueryRowContext(ctx, `SELECT count(*) FROM `+quoteIdent(table)).Scan(&n)
	return n, err
}

func (l *loader) Insert(ctx context.Context, t backup.Table, rows [][]any) error {
	stmt := l.stmts[t.Name]
	if stmt == nil {
		names := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			names[i] = quoteIdent(c.Name)
		}
		var err error
		//nolint:gosec // names from a manifest checked to be plain identifiers, quoted
		stmt, err = l.tx.PrepareContext(ctx, `INSERT INTO `+quoteIdent(t.Name)+` (`+strings.Join(names, ", ")+
			`) VALUES (`+strings.TrimSuffix(strings.Repeat("?, ", len(names)), ", ")+`)`)
		if err != nil {
			return err
		}
		l.stmts[t.Name] = stmt
	}
	args := make([]any, len(t.Columns))
	for _, row := range rows {
		for i, v := range row {
			args[i] = toSQLite(v)
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// Done closes the table's statement. SQLite numbers new rows after the largest it holds by itself.
func (l *loader) Done(context.Context, backup.Table) error {
	return l.close()
}

func (l *loader) close() error {
	var errs []error
	for name, stmt := range l.stmts {
		errs = append(errs, stmt.Close())
		delete(l.stmts, name)
	}
	return errors.Join(errs...)
}
