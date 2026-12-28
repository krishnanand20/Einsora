package vmnet

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// resettable lets a connection be reset once both sides are done with it, as Linux always does.
func resettable(int) error { return nil }

// taken is how much of the kernel's memory a socket takes up, with what the packets are kept in.
func taken(fd int) (int, error) {
	var info [9]uint32 // SK_MEMINFO_VARS: the first is what's received, and the sixth what's to be sent
	size := uint32(unsafe.Sizeof(info))
	_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.SOL_SOCKET, unix.SO_MEMINFO, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&size)), 0) //nolint:gosec // as large as it says
	if errno != 0 {
		return 0, errno
	}
	return int(info[0] + info[5]), nil
}

// unconfirmed is how many of the bytes sent the far side hasn't confirmed: 0 for one that has ended.
func unconfirmed(fd int) int {
	sent, _ := unix.IoctlGetInt(fd, unix.TIOCOUTQ)
	return max(sent, 0)
}
