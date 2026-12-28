package macosvz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lima-vm/go-qcow2reader"
	"github.com/lima-vm/go-qcow2reader/convert"
	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// newDiskFree is what this Mac's disk must have free for a new image or VM disk.
const newDiskFree = 5 << 30

// base returns the raw copy of img that VMs' disks are cloned from, making it if needed: Ubuntu
// publishes qcow2, which the Virtualization framework doesn't read. A file with its name is whole,
// since it only gets it once it is.
func (d *Driver) base(ctx context.Context, img vmguest.Image) (string, error) {
	select { // one at a time: several VMs usually want the same image
	case d.image <- struct{}{}:
		defer func() { <-d.image }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	dir := filepath.Join(d.opts.Root, "images")
	path := filepath.Join(dir, img.SHA256+".raw")
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, os.ErrNotExist) {
		return path, err
	}
	if err := d.room(dir); err != nil {
		return "", err
	}
	d.opts.Log.Info("getting a VM image; this happens once", "url", img.URL)
	file, err := vmguest.FetchImage(ctx, d.client, img, dir)
	if err != nil {
		return "", agent.WithCode(protocol.CodeImage, err)
	}
	if err := toRaw(ctx, file, path); err != nil {
		return "", agent.WithCode(protocol.CodeImage, fmt.Errorf("unpack the VM image: %w", err))
	}
	if err := os.Remove(file); err != nil {
		d.opts.Log.Warn("couldn't remove a downloaded VM image", "err", err)
	}
	return path, nil
}

// toRaw writes the qcow2 image in from as a raw disk, with holes where it's empty.
func toRaw(ctx context.Context, from, to string) error {
	in, err := os.Open(from) //nolint:gosec // the image just checked, in the driver's private directory
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	img, err := qcow2reader.OpenWithType(in, "qcow2")
	if err != nil {
		return err
	}
	defer func() { _ = img.Close() }()
	if err := img.Readable(); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(to), ".raw-*")
	if err != nil {
		return err
	}
	defer func() { _ = out.Close(); _ = os.Remove(out.Name()) }() // nothing is left there after the rename
	if err := out.Truncate(img.Size()); err != nil {
		return err
	}
	if err := convert.Convert(contextWriter{ctx, out}, img, convert.Options{}); err != nil {
		return err
	}
	if err := errors.Join(out.Sync(), out.Close()); err != nil {
		return err
	}
	return os.Rename(out.Name(), to)
}

// contextWriter stops writing once ctx ends.
type contextWriter struct {
	ctx context.Context
	w   io.WriterAt
}

func (c contextWriter) WriteAt(p []byte, at int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.WriteAt(p, at)
}

// clone makes a VM's disk from base: a copy that shares its blocks until either is written to (APFS),
// and can't grow past gib. It's made at part, and moved once it's whole.
func (d *Driver) clone(base, part, disk string, gib int) error {
	if err := d.room(filepath.Dir(part)); err != nil {
		return err
	}
	info, err := os.Stat(base)
	if err != nil {
		return err
	}
	size := int64(gib) << 30
	if size < info.Size() {
		return agent.WithCode(protocol.CodeInvalid, fmt.Errorf("a disk of %d GiB is smaller than its image, which has %d MiB", gib, info.Size()>>20))
	}
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := unix.Clonefile(base, part, unix.CLONE_NOFOLLOW); err != nil {
		return fmt.Errorf("clone the VM image, which needs a disk formatted as APFS: %w", err)
	}
	if err := errors.Join(os.Chmod(part, 0o600), os.Truncate(part, size)); err != nil {
		return err
	}
	return os.Rename(part, disk)
}

// room checks there's space for a new disk.
func (d *Driver) room(dir string) error {
	var s unix.Statfs_t
	if err := unix.Statfs(dir, &s); err != nil {
		return err
	}
	if free := s.Bavail * uint64(s.Bsize); free < newDiskFree {
		return agent.WithCode(protocol.CodeDiskFull, fmt.Errorf("this Mac's disk has only %d MiB free", free>>20))
	}
	return nil
}
