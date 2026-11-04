//go:build darwin

package logfile

import (
	"os"

	"golang.org/x/sys/unix"
)

func punch(f *os.File, before int64) error {
	// fpunchhole_t has the same first 24 bytes as Fstore_t (two uint32 fields, offset,
	// length). F_PUNCHHOLE reads only that prefix. Reuse the existing typed libc wrapper
	// instead of unsafe pointers or CGO; the extra bytes of Fstore_t are unused.
	return unix.FcntlFstore(f.Fd(), unix.F_PUNCHHOLE, &unix.Fstore_t{Offset: 0, Length: before})
}
