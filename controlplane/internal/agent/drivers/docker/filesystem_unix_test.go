//go:build linux || darwin

package docker

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Under a restrictive umask the runtime bundle must still be readable by a container's user, and
// a restart must accept (and repair) a bundle an earlier start wrote with fewer read bits.
func TestRuntimeBundleIsReadableUnderARestrictiveUmask(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.zip")
	content := []byte("public runtime source")
	old := syscall.Umask(0o077)
	err := writeArtifact(path, content)
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	mode := func() os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	if got := mode(); got != 0o444 {
		t.Fatalf("new bundle mode = %o, want 444", got)
	}
	if err := os.Chmod(path, 0o400); err != nil { // as an earlier version left it
		t.Fatal(err)
	}
	if err := writeArtifact(path, content); err != nil {
		t.Fatalf("restart refused its own bundle: %v", err)
	}
	if got := mode(); got != 0o444 {
		t.Fatalf("repaired bundle mode = %o, want 444", got)
	}
	// A part left by a crash (older versions wrote in place) is written again, whole.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content[:6], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeArtifact(path, content); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(content) || mode() != 0o444 {
		t.Fatalf("rewritten bundle = %q, %o (%v)", got, mode(), err)
	}
	// A link in its place is refused, never followed.
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, content, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(path), "linked.zip")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeArtifact(link, content); err == nil {
		t.Fatal("a symbolic link was accepted as the bundle")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 2 {
		t.Fatalf("left behind: %v", entries)
	}
}
