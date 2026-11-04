//go:build darwin || linux

package logfile

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestReclaimPreservesAppendOffsetsAndPersistsFloor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout.log")
	writer, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	data := bytes.Repeat(append(bytes.Repeat([]byte("x"), int(block-1)), '\n'), 8)
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	info, _ := writer.Stat()
	before := info.Sys().(*syscall.Stat_t).Blocks
	got, source, offset, size, err := Read(path, 0, 10, 2*block)
	if err != nil || offset != 7*block || size != 8*block || !bytes.Equal(got, bytes.Repeat([]byte("x"), 10)) {
		t.Fatalf("retained window: %q %d %d %v", got, offset, size, err)
	}
	info, _ = writer.Stat()
	if after := info.Sys().(*syscall.Stat_t).Blocks; after >= before {
		t.Fatalf("old blocks were not reclaimed: %d >= %d", after, before)
	}
	if _, err := writer.Write([]byte("appended\n")); err != nil {
		t.Fatal(err)
	}
	got, again, first, end, err := Read(path, size, 100, 2*block)
	if err != nil || again != source || first != size || end != size+9 || string(got) != "appended\n" {
		t.Fatalf("open writer moved: %q %d %d %v", got, first, end, err)
	}
	_, _, floor, _, err := Read(path, 0, 0, 2*block)
	if err != nil || floor != offset {
		t.Fatal("restart lost retained floor", floor, err)
	}
}

func TestOutputAndFloorSymlinksAreRefused(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "other")
	if err := os.WriteFile(target, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "stdout.log")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := Read(path, 0, 10, block); err == nil {
		t.Fatal("followed output symlink")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path+".floor"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := Read(path, 0, 10, block); err == nil {
		t.Fatal("followed floor symlink")
	}
}

func TestReclamationNeverPublishesACredentialSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout.log")
	prefix := bytes.Repeat([]byte("x"), int(6*block-28))
	prefix = append(prefix, []byte("\nhttps://example.test/?token=")...)
	credential := []byte("fixture-value-that-must-never-leak")
	data := append(prefix, credential...)
	data = append(data, []byte("\nsafe output\n")...)
	data = append(data, bytes.Repeat([]byte("z"), int(8*block)-len(data))...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, first, _, err := Read(path, 0, 100, 2*block)
	if err != nil || bytes.Contains(got, credential) || !bytes.HasPrefix(got, []byte("safe output\n")) || first <= 6*block {
		t.Fatalf("retention exposed a credential fragment: %q %d %v", got, first, err)
	}
}

func TestIncompleteRetainedLineStaysDiscardedAcrossReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout.log")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(8*block)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, first, _, err := Read(path, 0, 100, 2*block)
	if err != nil || len(got) != 0 || first != 8*block {
		t.Fatalf("partial retained line escaped: %q %d %v", got, first, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte("credential-suffix\nsafe output\n"))
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	got, _, first, _, err = Read(path, 0, 100, 2*block)
	if err != nil || string(got) != "safe output\n" || first <= 8*block {
		t.Fatalf("continued credential suffix escaped: %q %d %v", got, first, err)
	}
}
