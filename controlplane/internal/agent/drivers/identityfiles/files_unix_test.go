//go:build linux || darwin

package identityfiles

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateAtomicIdentityFiles(t *testing.T) {
	dir, err := Directory(filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "identity.json")
	if err := Write(path, []byte("first"), false); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("second"), false); !os.IsExist(err) {
		t.Fatalf("overwrote existing identity: %v", err)
	}
	if err := Write(path, []byte("second"), true); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil || string(got) != "second" {
		t.Fatalf("replacement did not round-trip: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("identity file was not private")
	}
	if err = os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = Read(path); err == nil {
		t.Fatal("read world-readable identity")
	}
	if err = Write(path, []byte("third"), true); err == nil {
		t.Fatal("replaced unsafe identity")
	}
	if err = os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err = os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err = Read(link); err == nil {
		t.Fatal("followed identity symlink")
	}
	if err = Write(link, []byte("third"), true); err == nil {
		t.Fatal("replaced symlink identity")
	}
	hard := filepath.Join(dir, "hard.json")
	if err = os.Link(path, hard); err != nil {
		t.Fatal(err)
	}
	if _, err = Read(path); err == nil {
		t.Fatal("read hard-linked identity")
	}
	if err = os.Remove(hard); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err = Read(path); err == nil {
		t.Fatal("read identity from a public directory")
	}
}
