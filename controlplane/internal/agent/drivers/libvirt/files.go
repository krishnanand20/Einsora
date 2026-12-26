//go:build linux || darwin

package libvirt

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// privateDirectory makes path if needed, and checks that it's a real directory only this user can
// use. It returns it with symlinks resolved.
func privateDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("libvirt state paths must be absolute")
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("libvirt state directory: %w", err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || int(stat.Uid) != os.Getuid() {
		return "", fmt.Errorf("libvirt state directories must be real directories owned by their user with mode 0700")
	}
	return filepath.EvalSymlinks(path)
}

// reserveRun makes a new directory for one VM's socket. Drivers can share root: the name is taken
// by making it.
func reserveRun(root string) (string, error) {
	for range 10 {
		name, err := randomHex(4)
		if err != nil {
			return "", err
		}
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err == nil {
			return name, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("couldn't reserve a private run directory")
}

func readJSON(path string, out any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // bounded driver-owned state, never follows a symlink
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("libvirt state must be a regular file")
	}
	return json.NewDecoder(io.LimitReader(f, 1<<16)).Decode(out)
}

// writeJSON replaces path whole: a crash leaves the old content or the new.
func writeJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // private driver-owned path
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
