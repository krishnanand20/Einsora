//go:build linux || darwin

// Package identityfiles persists agent keys in owner-only files. It never prints their contents.
package identityfiles

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const maxSize = 128 << 10

// Directory creates the final directory privately and refuses an unsafe existing one.
func Directory(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || int(st.Uid) != os.Getuid() {
		return "", errors.New("identity directory must be owned by this user with mode 0700")
	}
	return filepath.EvalSymlinks(abs)
}

func openRoot(path string) (*os.Root, string, error) {
	dir, err := Directory(filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	f, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, "", err
	}
	fi, err := f.Stat()
	_ = f.Close()
	if err != nil {
		_ = root.Close()
		return nil, "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || int(st.Uid) != os.Getuid() {
		_ = root.Close()
		return nil, "", errors.New("identity directory changed ownership or permissions")
	}
	return root, filepath.Base(path), nil
}

// Read refuses symbolic links, hard links, foreign owners, broad permissions and oversized files.
func Read(path string) ([]byte, error) {
	root, name, err := openRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // no-follow within an owner-only directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || int(st.Uid) != os.Getuid() || st.Nlink != 1 || fi.Size() > maxSize {
		return nil, errors.New("identity must be a private, owner-held, single-link regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if len(b) > maxSize {
		return nil, errors.New("identity file is too large")
	}
	return b, err
}

// Write atomically publishes one complete envelope and syncs the file and its directory.
// replace=false never overwrites an existing identity, even during concurrent initialization.
func Write(path string, data []byte, replace bool) error {
	if len(data) > maxSize {
		return errors.New("identity file is too large")
	}
	root, name, err := openRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Lstat(name); err == nil {
		if !replace {
			return os.ErrExist
		}
		if _, err := Read(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Create through the opened directory, even if an ancestor is renamed meanwhile.
	temp := ".identity-" + rand.Text()
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // exclusive creation within an owner-only directory
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(temp) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("save identity: %w", err)
	}
	if replace {
		err = root.Rename(temp, name)
	} else {
		err = root.Link(temp, name)
		if err == nil {
			err = root.Remove(temp)
		}
	}
	if err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
