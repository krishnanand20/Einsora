//go:build darwin

package macosvz

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// qcow2 is an image of 3 clusters of 64 KiB: data, a hole, and data.
func qcow2(data []byte) []byte {
	const cluster = 64 << 10
	img := make([]byte, 5*cluster)
	be := binary.BigEndian
	copy(img, "QFI\xfb")
	be.PutUint32(img[4:], 3)          // version
	be.PutUint32(img[20:], 16)        // 64 KiB clusters
	be.PutUint64(img[24:], 3*cluster) // its size
	be.PutUint32(img[36:], 1)         // one entry in the first table,
	be.PutUint64(img[40:], cluster)   // which is the second cluster
	be.PutUint32(img[96:], 4)         // refcounts of 16 bits
	be.PutUint32(img[100:], 104)      // this header's length
	be.PutUint64(img[cluster:], 1<<63|2*cluster)
	be.PutUint64(img[2*cluster:], 1<<63|3*cluster)
	be.PutUint64(img[2*cluster+16:], 1<<63|4*cluster)
	copy(img[3*cluster:], bytes.Repeat(data, cluster/len(data)))
	copy(img[4*cluster:], bytes.Repeat(data, cluster/len(data)))
	return img
}

// An image is downloaded, checked, and unpacked once, and a damaged one never becomes a disk.
func TestImages(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	good, damaged := qcow2([]byte("einsora!")), []byte("QFI\xfb but nothing more")
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gets++
		_, _ = w.Write(map[string][]byte{"/good": good, "/damaged": damaged, "/other": []byte("another file")}[req.URL.Path])
	}))
	defer srv.Close()
	image := func(path string, content []byte) vmguest.Image {
		return vmguest.Image{URL: srv.URL + path, SHA256: sha(content)}
	}
	r.d.client = srv.Client()
	ctx := context.Background()
	for range 2 {
		path, err := r.d.base(ctx, image("/good", good))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		block := bytes.Repeat([]byte("einsora!"), 8<<10)
		if want := bytes.Join([][]byte{block, make([]byte, 64<<10), block}, nil); !bytes.Equal(raw, want) {
			t.Fatal("the raw image isn't what the qcow2 one holds")
		}
	}
	if gets != 1 {
		t.Errorf("the image was downloaded %d times", gets)
	}
	for name, img := range map[string]vmguest.Image{"damaged": image("/damaged", damaged), "another file": image("/other", []byte("what was pinned"))} {
		if _, err := r.d.base(ctx, img); agent.CodeOf(err) != protocol.CodeImage {
			t.Errorf("%s: %v", name, err)
		}
	}
	left, err := os.ReadDir(filepath.Join(r.d.opts.Root, "images"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if filepath.Ext(e.Name()) != ".raw" && e.Name() != sha(damaged)+".img" { // checked, so it's what was published
			t.Errorf("left behind: %s", e.Name())
		}
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := toRaw(stopped, writeFile(t, good), filepath.Join(t.TempDir(), "raw")); !errors.Is(err, context.Canceled) {
		t.Errorf("unpacking went on after its agent stopped: %v", err)
	}
}

func writeFile(t *testing.T, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	base := writeFile(t, []byte("base"))
	disk := filepath.Join(t.TempDir(), diskFile)
	if err := os.WriteFile(disk+".part", []byte("an interrupted one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.d.clone(base, disk+".part", disk, 4); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(disk, os.O_RDWR, 0) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	got := make([]byte, 8)
	if _, err := f.ReadAt(got, 0); err != nil || string(got) != "base\x00\x00\x00\x00" {
		t.Errorf("the clone holds %q, %v", got, err)
	}
	if _, err := f.WriteAt([]byte("mine"), 0); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(base); string(b) != "base" { //nolint:gosec // the test's own directory
		t.Errorf("writing to a VM's disk changed its image: %q", b)
	}
	big := writeFile(t, nil)
	if err := os.Truncate(big, 5<<30); err != nil {
		t.Fatal(err)
	}
	if err := r.d.clone(big, disk+".part", disk+"2", 4); agent.CodeOf(err) != protocol.CodeInvalid {
		t.Errorf("a disk smaller than its image: %v", err)
	}
	if _, err := os.Lstat(disk + "2"); !errors.Is(err, os.ErrNotExist) {
		t.Error("it was made all the same")
	}
}

func TestInstall(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "helper")
	path, err := install([]byte("one"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("the helper: %v, %v", info, err)
	}
	// Something changed it, or an older version left its own.
	if err := errors.Join(os.Chmod(path, 0o700), os.WriteFile(path, []byte("two"), 0o700)); err != nil { //nolint:gosec // the test's own file
		t.Fatal(err)
	}
	again, err := install([]byte("one"), dir)
	if err != nil || again != path {
		t.Fatalf("%s, %v; want %s", again, err, path)
	}
	if b, _ := os.ReadFile(path); string(b) != "one" { //nolint:gosec // the test's own directory
		t.Errorf("a changed helper was used: %q", b)
	}
	if other, err := install([]byte("three"), dir); err != nil || other == path {
		t.Errorf("a new version took an old one's place: %s, %v", other, err)
	}
	if _, err := install(nil, dir); !errors.Is(err, errNoHelper) {
		t.Errorf("no helper: %v", err)
	}
}
