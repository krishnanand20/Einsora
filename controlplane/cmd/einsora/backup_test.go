package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/store/backup"
	"github.com/krishnanand20/einsora/controlplane/internal/store/sqlitestore"
)

func TestBackupAndRestoreCommands(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("EINSORA_CATALOG_PATH", testutilCatalogPath(t)) // found from where the test starts
	t.Chdir(dir)
	t.Setenv("EINSORA_DATABASE_URL", "sqlite:"+filepath.Join(dir, "einsora.db"))
	t.Setenv("EINSORA_AUTH_MODE", "local")
	if err := runSetup(ctx, []string{"-email", "me@example.com", "-password-stdin"},
		strings.NewReader("correct horse battery staple\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 15, 30, 0, 0, time.UTC)

	// To a file of its own, readable only by its owner, and never over another.
	file := filepath.Join(dir, "b.zip")
	var out bytes.Buffer
	if err := runBackup(ctx, []string{"-o", file}, &out, io.Discard, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Backed up", "to " + file, "Left out: sessions, access_tickets", "keep it as safe as this machine"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("backup said %q; want %q in it", out.String(), want)
		}
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the backup: %v, %v; want it readable by its owner only", info, err)
	}
	before, _ := os.ReadFile(file)
	if err := runBackup(ctx, []string{"-o", file}, io.Discard, io.Discard, now); err == nil || !strings.Contains(err.Error(), "never replaces") {
		t.Errorf("backing up over a file = %v", err)
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(before, after) {
		t.Error("a refused backup changed the file it was refused for")
	}

	// To stdout, saying what it did on stderr; and by default to a new file named for the time.
	var zipped, report bytes.Buffer
	if err := runBackup(ctx, []string{"-o", "-"}, &zipped, &report, now); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(zipped.Bytes(), []byte("PK")) || !strings.Contains(report.String(), "to stdout") || strings.Contains(zipped.String(), "Backed up") {
		t.Errorf("to stdout: %d bytes, saying %q", zipped.Len(), report.String())
	}
	if err := runBackup(ctx, nil, io.Discard, io.Discard, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "einsora-backup-20261219T153000Z.zip")); err != nil {
		t.Errorf("no backup under its default name: %v", err)
	}

	// Into a new database, then never into one with data.
	restored := filepath.Join(dir, "restored.db")
	t.Setenv("EINSORA_DATABASE_URL", "sqlite:"+restored)
	out.Reset()
	if err := runRestore(ctx, []string{file}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Restored") || !strings.Contains(out.String(), "Everyone signs in again") {
		t.Errorf("restore said %q", out.String())
	}
	st, err := sqlitestore.Open(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		if u, err := q.UserByEmail(ctx, "me@example.com"); err != nil || u.PasswordHash == "" {
			t.Errorf("the owner after a restore: %+v, %v", u, err)
		}
		return nil
	})
	st.Close()
	if err := runRestore(ctx, []string{file}, io.Discard); !errors.Is(err, backup.ErrNotEmpty) {
		t.Errorf("restoring twice = %v, want it refused", err)
	}

	// A file that isn't a backup is refused before a database is made for it.
	bad := filepath.Join(dir, "not-a-backup.zip")
	if err := os.WriteFile(bad, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	never := filepath.Join(dir, "never.db")
	t.Setenv("EINSORA_DATABASE_URL", "sqlite:"+never)
	if err := runRestore(ctx, []string{bad}, io.Discard); err == nil || !strings.Contains(err.Error(), "not an einsora backup") {
		t.Errorf("restoring a file that isn't a backup = %v", err)
	}
	if _, err := os.Stat(never); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused restore made a database: %v", err)
	}

	for _, args := range [][]string{nil, {"a", "b"}, {"-o", "x"}} {
		if err := runRestore(ctx, args, io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("restore %q = %v, want its usage", args, err)
		}
	}
	if err := runBackup(ctx, []string{"extra"}, io.Discard, io.Discard, now); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("backup with an argument = %v, want its usage", err)
	}
}
