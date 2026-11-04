//go:build darwin || linux

// Package logfile bounds the allocated disk space of append-only workload logs without moving
// their open file descriptors. Absolute offsets survive reclamation and agent restarts.
package logfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const KeepBytes int64 = 64 << 20
const block int64 = 64 << 10

type floor struct {
	Source   string
	First    int64
	Dropping bool
}

// Read keeps the newest keep bytes (plus one allocation block), returning the actual offset read.
// A durable floor is written before old blocks are deallocated. Writers keep appending to the
// same inode and are never paused or truncated. Calls for a path must be serialized by its driver.
func Read(path string, offset int64, limit int, keep int64) (data []byte, source string, first, size int64, err error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0) //nolint:gosec // driver-owned path, never follows a symlink
	if err != nil {
		return nil, "", 0, 0, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, "", 0, 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || int(st.Uid) != os.Getuid() || st.Nlink != 1 || fi.Mode().Perm()&0o077 != 0 {
		return nil, "", 0, 0, fmt.Errorf("output must be a private, single-link regular file")
	}
	source = fmt.Sprintf("inode-%d-%d", st.Dev, st.Ino)
	size = fi.Size()
	saved := floor{Source: source}
	meta, openErr := os.OpenFile(path+".floor", os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // private sidecar, never follows a symlink
	if openErr == nil {
		info, e := meta.Stat()
		if e != nil || !info.Mode().IsRegular() {
			_ = meta.Close()
			return nil, "", 0, 0, fmt.Errorf("invalid output floor file")
		}
		e = json.NewDecoder(io.LimitReader(meta, 1024)).Decode(&saved)
		_ = meta.Close()
		if e != nil {
			return nil, "", 0, 0, e
		}
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return nil, "", 0, 0, openErr
	}
	if saved.Source != source || saved.First > size {
		saved = floor{Source: source}
	}
	if saved.First < 0 {
		return nil, "", 0, 0, fmt.Errorf("invalid output floor")
	}

	old := saved
	next := max(saved.First, (max(0, size-keep)/block)*block)
	if next > saved.First {
		saved.First = next
		saved.Dropping = true
	}
	if saved.Dropping {
		for saved.First < size {
			buf := make([]byte, min(int64(256<<10), size-saved.First))
			n, e := f.ReadAt(buf, saved.First)
			if e != nil && !errors.Is(e, io.EOF) {
				return nil, "", 0, 0, e
			}
			if end := bytes.IndexByte(buf[:n], '\n'); end >= 0 {
				saved.First += int64(end + 1)
				saved.Dropping = false
				break
			}
			saved.First += int64(n)
			if n == 0 {
				break
			}
		}
	}
	if saved != old {
		if err := save(path+".floor", saved); err != nil {
			return nil, "", 0, 0, err
		}
	}
	if before := (saved.First / block) * block; before > 0 {
		if err := punch(f, before); err != nil {
			return nil, "", 0, 0, fmt.Errorf("reclaim old output blocks: %w", err)
		}
	}
	first = max(max(0, offset), saved.First)
	if limit <= 0 || first >= size {
		return nil, source, first, size, nil
	}
	data = make([]byte, min(int64(limit), size-first))
	n, err := f.ReadAt(data, first)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return data[:n], source, first, size, err
}

func save(path string, value floor) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // private driver metadata
	if errors.Is(err, os.ErrExist) {
		if err = os.Remove(path + ".tmp"); err != nil {
			return err
		}
		f, err = os.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // exclusive private file creation without symlink follows
	} //nolint:gosec // exclusive creation, no symlink follows
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(path + ".tmp") }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	if err = os.Rename(path+".tmp", path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
