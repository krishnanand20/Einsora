package vmnet

import (
	"encoding/binary"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// resettable lets a connection be reset once both sides are done with it: macOS otherwise takes no more
// options for its socket then, so it would keep what it holds until the far side takes it.
func resettable(fd int) error {
	const setOptShut = 1 // SONPX_SETOPTSHUT, in struct so_np_extensions: flags, and which of them to set
	flags := binary.NativeEndian.AppendUint32(binary.NativeEndian.AppendUint32(nil, setOptShut), setOptShut)
	return unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_NP_EXTENSIONS, string(flags))
}

// taken is how much of the kernel's network memory a socket takes up, with what the packets are kept in.
// It leaves out what has arrived ahead of a gap, for which there's no number: macOS drops that by itself
// once its network memory runs low.
func taken(fd int) (int, error) {
	const ( // from sys/proc_info.h
		ofDescriptor   = 3        // PROC_INFO_CALL_PIDFDINFO
		aSocket        = 3        // PROC_PIDFDSOCKETINFO
		received, sent = 216, 240 // psi.soi_rcv.sbi_mbcnt and psi.soi_snd.sbi_mbcnt, in struct socket_fdinfo
	)
	var info [792]byte
	size, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, ofDescriptor, uintptr(os.Getpid()), aSocket, uintptr(fd), uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)) //nolint:gosec,staticcheck // as large as it says; x/sys exports no wrapper for it
	if errno != 0 {
		return 0, errno
	}
	if size != unsafe.Sizeof(info) {
		return 0, fmt.Errorf("macOS describes a socket in %d bytes, not %d", size, len(info))
	}
	return int(binary.NativeEndian.Uint32(info[received:]) + binary.NativeEndian.Uint32(info[sent:])), nil
}

// unconfirmed is how many of the bytes sent the far side hasn't confirmed: 0 for one that has ended.
func unconfirmed(fd int) int {
	sent, _ := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NWRITE)
	return max(sent, 0)
}
