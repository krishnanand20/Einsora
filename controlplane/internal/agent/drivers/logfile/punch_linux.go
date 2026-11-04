//go:build linux

package logfile

import (
	"os"

	"golang.org/x/sys/unix"
)

func punch(f *os.File, before int64) error {
	return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, before)
}
