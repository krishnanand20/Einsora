package libvirt

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"time"
)

// seedFile is one file on a seed disk.
type seedFile struct {
	name string
	data []byte
}

const sector = 2048

// seedISO is a cloud-init NoCloud seed: a read-only ISO 9660 disk labelled cidata, holding files in
// its root. Written here rather than with genisoimage, so a machine needs no other program. It's the
// smallest image the format allows: one directory, both path tables, and the files. Names are kept
// as they are, in lower case and with a hyphen, which Linux reads and strict ISO 9660 forbids.
func seedISO(files []seedFile, at time.Time) ([]byte, error) {
	const (
		descriptor = 16 // the volume descriptor's sector, after 32 KiB the format leaves unused
		terminator = 17
		littlePath = 18
		bigPath    = 19
		root       = 20
		firstFile  = 21
	)
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b seedFile) int { return strings.Compare(a.name, b.name) }) // the format wants them in order
	at = at.UTC()

	dir := make([]byte, 0, sector)
	dir = append(dir, dirRecord("\x00", root, sector, true, at)...) // itself
	dir = append(dir, dirRecord("\x01", root, sector, true, at)...) // its parent, which is itself
	next := firstFile
	starts := make([]int, len(files))
	for i, f := range files {
		if f.name == "" || len(f.name) > 30 || strings.ContainsAny(f.name, "/;\x00\x01") {
			return nil, fmt.Errorf("seed file name %q", f.name)
		}
		starts[i] = next
		dir = append(dir, dirRecord(f.name+";1", next, len(f.data), false, at)...)
		next += sectors(len(f.data))
	}
	if len(dir) > sector {
		return nil, fmt.Errorf("too many files for one seed")
	}

	img := make([]byte, next*sector)
	put := func(at int, b []byte) { copy(img[at*sector:], b) }
	pvd := make([]byte, sector)
	pvd[0] = 1
	copy(pvd[1:], "CD001\x01")
	copy(pvd[8:], strings.Repeat(" ", 32))
	copy(pvd[40:], pad("cidata", 32))
	both32(pvd[80:], next)
	both16(pvd[120:], 1) // one disc in the set
	both16(pvd[124:], 1) // this is the first
	both16(pvd[128:], sector)
	both32(pvd[132:], 10) // the path table's length
	binary.LittleEndian.PutUint32(pvd[140:], littlePath)
	binary.BigEndian.PutUint32(pvd[148:], bigPath)
	copy(pvd[156:], dirRecord("\x00", root, sector, true, at))
	copy(pvd[190:], strings.Repeat(" ", 623)) // set, publisher, preparer, and application names, and three file names
	stamp := at.Format("20060102150405") + "00"
	for i, s := range []string{stamp, stamp, strings.Repeat("0", 16), stamp} { // created, changed, expires (never), usable from
		copy(pvd[813+17*i:], s) // the 17th byte is the zone: 0, UTC
	}
	pvd[881] = 1
	put(descriptor, pvd)
	end := make([]byte, sector)
	end[0] = 255
	copy(end[1:], "CD001\x01")
	put(terminator, end)
	path := []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0} // the root: a one-byte name, its sector, and its parent (itself)
	binary.LittleEndian.PutUint32(path[2:], root)
	binary.LittleEndian.PutUint16(path[6:], 1)
	put(littlePath, path)
	path = slices.Clone(path)
	binary.BigEndian.PutUint32(path[2:], root)
	binary.BigEndian.PutUint16(path[6:], 1)
	put(bigPath, path)
	put(root, dir)
	for i, f := range files {
		put(starts[i], f.data)
	}
	return img, nil
}

// sectors is how many sectors n bytes take, at least one.
func sectors(n int) int { return max((n+sector-1)/sector, 1) }

func pad(s string, n int) string { return s + strings.Repeat(" ", n-len(s)) }

// dirRecord is one entry of a directory: where name's content starts, its length, and its time.
func dirRecord(name string, start, size int, directory bool, at time.Time) []byte {
	n := 33 + len(name)
	n += n % 2 // records are an even number of bytes
	r := make([]byte, n)
	r[0] = byte(n) //nolint:gosec // names are at most 32 bytes, so a record is at most 66
	both32(r[2:], start)
	both32(r[10:], size)
	copy(r[18:], []byte{byte(at.Year() - 1900), byte(at.Month()), byte(at.Day()), byte(at.Hour()), byte(at.Minute()), byte(at.Second()), 0}) //nolint:gosec // parts of a date, in this century or the next
	if directory {
		r[25] = 2
	}
	both16(r[28:], 1)
	r[32] = byte(len(name)) //nolint:gosec // at most 32
	copy(r[33:], name)
	return r
}

// both32 and both16 write a number the way ISO 9660 does: little-endian, then again big-endian.
func both32(b []byte, n int) {
	binary.LittleEndian.PutUint32(b, uint32(n))  //nolint:gosec // sizes and sectors of a seed of a few KiB
	binary.BigEndian.PutUint32(b[4:], uint32(n)) //nolint:gosec // as above
}

func both16(b []byte, n int) {
	binary.LittleEndian.PutUint16(b, uint16(n))  //nolint:gosec // constants below 2^16
	binary.BigEndian.PutUint16(b[2:], uint16(n)) //nolint:gosec // as above
}
