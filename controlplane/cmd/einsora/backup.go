package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/config"
	"github.com/krishnanand20/einsora/controlplane/internal/store/backup"
	"github.com/krishnanand20/einsora/controlplane/internal/store/pgstore"
	"github.com/krishnanand20/einsora/controlplane/internal/store/sqlitestore"
)

// einsora backup and einsora restore (ADR-0041): a copy of everything in the store, in one file
// that restores into SQLite or Postgres.

// storeConfig is the configuration naming the database to back up or restore into: without
// EINSORA_DATABASE_URL, the one einsora up uses, as einsora setup does.
func storeConfig() (config.Config, error) {
	if os.Getenv("EINSORA_DATABASE_URL") == "" {
		cfg, _, err := soloConfig(os.Getenv)
		return cfg, err
	}
	return config.Load()
}

type closingSource interface {
	backup.Source
	Close() error
}

func runBackup(ctx context.Context, args []string, stdout, stderr io.Writer, now time.Time) error {
	flags := flag.NewFlagSet("backup", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	out := flags.String("o", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return errors.New("usage: einsora backup [-o file]   (-o - writes the backup to stdout)")
	}
	cfg, err := storeConfig()
	if err != nil {
		return err
	}
	db, err := cfg.Database()
	if err != nil {
		return err
	}
	var src closingSource
	switch db.Driver {
	case "sqlite":
		src, err = sqlitestore.OpenBackupSource(ctx, db.DSN)
	case "postgres":
		src, err = pgstore.OpenBackupSource(ctx, db.DSN)
	default:
		return errors.New("there's no database to back up: set EINSORA_DATABASE_URL (einsora dev keeps its store in memory)")
	}
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	path, report := *out, stdout
	if path == "" {
		path = "einsora-backup-" + now.UTC().Format("20060102T150405Z") + ".zip"
	}
	w := stdout
	var f *os.File
	if path == "-" {
		report = stderr
	} else {
		if path, err = filepath.Abs(path); err != nil {
			return err
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the operator names the file; it's created new, owner-only
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s already exists: einsora backup never replaces a file", path)
		}
		if err != nil {
			return fmt.Errorf("write the backup: %w", err)
		}
		w = f
	}
	bw := bufio.NewWriterSize(w, 1<<20)
	m, err := backup.Write(ctx, src, bw, version, now)
	if err == nil {
		err = bw.Flush()
	}
	if f != nil {
		if err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			_ = os.Remove(path) // never leave half a backup behind
		}
	}
	if err != nil {
		return err
	}

	where := path
	if path == "-" {
		where = "stdout"
	}
	var left []string
	for _, s := range m.Skipped {
		left = append(left, s.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Backed up %d rows from %d tables to %s (%s, schema version %d).\n",
		m.Rows(), len(m.Tables), where, m.Source, m.SchemaVersion)
	fmt.Fprintf(&b, "Left out: %s (its manifest.json says why).\n", strings.Join(left, ", "))
	b.WriteString("It holds every team's workloads, logs, and usage, and password and token hashes: keep it as safe as this machine.\n")
	if dir, ok := agentCA(cfg); ok {
		fmt.Fprintf(&b, "Not in it: the agent CA in %s, which holds a private key. Copy that directory somewhere as safe,\n"+
			"or machines enrolled over the network must enroll again after a restore.\n", dir)
	}
	_, err = io.WriteString(report, b.String())
	return err
}

type closingTarget interface {
	backup.Target
	Close() error
}

func runRestore(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: einsora restore <backup file>   (into an empty database: EINSORA_DATABASE_URL, or einsora up's)")
	}
	f, err := os.Open(args[0]) //nolint:gosec // the operator names the backup to read
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// Check the file before opening the database, which makes a SQLite file that isn't there yet.
	if _, err := backup.Check(f, info.Size()); err != nil {
		return err
	}
	cfg, err := storeConfig()
	if err != nil {
		return err
	}
	db, err := cfg.Database()
	if err != nil {
		return err
	}
	var dst closingTarget
	var where string
	switch db.Driver {
	case "sqlite":
		var t *sqlitestore.RestoreTarget
		t, err = sqlitestore.OpenRestoreTarget(ctx, db.DSN)
		if t != nil {
			dst, where = t, t.Path()
		}
	case "postgres":
		dst, err = pgstore.OpenRestoreTarget(ctx, db.DSN)
		where = "the Postgres database in EINSORA_DATABASE_URL"
	default:
		return errors.New("there's no database to restore into: set EINSORA_DATABASE_URL")
	}
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	m, err := backup.Restore(ctx, dst, f, info.Size())
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Restored %d rows to %d tables in %s, from a backup made %s by einsora %s (%s, schema version %d).\n",
		m.Rows(), len(m.Tables), where, m.MadeAt.Format(time.RFC3339), m.MadeBy, m.Source, m.SchemaVersion)
	b.WriteString("Everyone signs in again. API tokens, endpoint keys, and invites revoked after the backup was made work\n" +
		"again: review them. Changes, logs, and usage since the backup was made aren't in it.\n")
	for _, t := range m.Tables {
		if t.Name != "agent_certificates" || t.Rows == 0 {
			continue
		}
		place := "a directory EINSORA_AGENT_CA_DIR names"
		if dir, err := agentCADir(cfg); err == nil {
			place = dir
		}
		fmt.Fprintf(&b, "Machines enrolled over the network trust the agent CA from when the backup was made: it must be in\n"+
			"%s before einsora starts, or they must enroll again.\n", place)
	}
	_, err = io.WriteString(stdout, b.String())
	return err
}

// agentCA is the directory of this region's agent CA, if there is one.
func agentCA(cfg config.Config) (string, bool) {
	dir, err := agentCADir(cfg)
	if err != nil {
		return "", false
	}
	_, err = os.Lstat(filepath.Join(dir, "authority.json"))
	return dir, err == nil
}
