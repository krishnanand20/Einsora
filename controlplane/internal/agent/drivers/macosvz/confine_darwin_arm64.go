package macosvz

import (
	_ "embed"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

//go:embed supervisor.sb
var supervisorSandbox string

// confine puts this process in the supervisor's sandbox, for good. Started in one instead, by
// sandbox-exec, it would need much more: Go can't start without the system call that also gives away
// other processes' environments. Browsers confine themselves like this too.
//
// sandbox_init is in the library every macOS program has, and einsora is built without cgo, so it's
// called as golang.org/x/sys/unix calls that library.
func confine() error {
	profile, err := unix.BytePtrFromString(supervisorSandbox)
	if err != nil {
		return err
	}
	var why *byte
	if r, _, _ := syscallSyscall(sandboxInitAddress, uintptr(unsafe.Pointer(profile)), 0, uintptr(unsafe.Pointer(&why))); int32(r) != 0 { //nolint:gosec // a C int
		reason := "no reason given"
		if why != nil {
			reason = unix.BytePtrToString(why)
		}
		return fmt.Errorf("macOS didn't confine a VM's supervisor: %s", reason)
	}
	return nil
}

//go:cgo_import_dynamic sandbox_init sandbox_init "/usr/lib/libSystem.B.dylib"

// sandboxInitAddress is where confine_darwin_arm64.s has the call.
var sandboxInitAddress uintptr

//go:linkname syscallSyscall syscall.syscall
func syscallSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)
