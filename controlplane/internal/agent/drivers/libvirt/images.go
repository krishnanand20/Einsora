package libvirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// image is one architecture's build of a VM image: a qcow2 file, used only if it has this SHA-256.
type image struct{ URL, SHA256 string }

// images are the VM images runtime refs name, by architecture as Go names it. Dated releases, so a
// ref always means the same bytes: a newer image is a new ref here and in the catalog, and VMs that
// exist keep the one they were made from.
var images = map[string]map[string]image{
	"ubuntu-24.04-20260926": {
		"amd64": {
			URL:    "https://cloud-images.ubuntu.com/releases/noble/release-20260926/ubuntu-24.04-server-cloudimg-amd64.img",
			SHA256: "6a81c37564db9b1ee84e141922625e1d7c5b389b99bb3c572e0243607d5bb4d2",
		},
		"arm64": {
			URL:    "https://cloud-images.ubuntu.com/releases/noble/release-20260926/ubuntu-24.04-server-cloudimg-arm64.img",
			SHA256: "1d6bffe64b848468ac97f821d369a4846d983de1800ccf6b5ec8853e85cefc55",
		},
	},
}

// maxImage bounds a download: Ubuntu's server images are about 600 MB.
const maxImage = 8 << 30

// fetchImage returns a file in dir holding img, checked against its SHA-256 whether it was
// downloaded now or was there already. A machine without internet access can be given the file as
// dir/<sha256>.img.
func fetchImage(ctx context.Context, client *http.Client, img image, dir string) (string, error) {
	path := filepath.Join(dir, img.SHA256+".img")
	switch sum, err := fileSHA256(ctx, path); {
	case err == nil && sum == img.SHA256:
		return path, nil
	case err == nil: // damaged, or not what its name says
		if err := os.Remove(path); err != nil {
			return "", err
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }() // nothing is left there after the rename
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, img.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download the VM image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download the VM image: HTTP %d", resp.StatusCode)
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(resp.Body, maxImage+1))
	if err != nil {
		return "", fmt.Errorf("download the VM image: %w", err)
	}
	if n > maxImage {
		return "", errors.New("the VM image is larger than expected")
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != img.SHA256 {
		return "", fmt.Errorf("the VM image has SHA-256 %s, not the pinned %s", got, img.SHA256)
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return path, os.Rename(f.Name(), path)
}

func fileSHA256(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // a file named by its hash in the driver's private directory
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, contextReader{ctx, f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// contextReader stops reading once ctx ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
