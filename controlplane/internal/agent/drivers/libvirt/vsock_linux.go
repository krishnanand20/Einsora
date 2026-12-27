//go:build linux

package libvirt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

// vsockConn is a vsock connection. Go's net package doesn't know AF_VSOCK, but the runtime polls
// any non-blocking file.
type vsockConn struct{ *os.File }

func (c vsockConn) CloseWrite() error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var shut error
	if err := raw.Control(func(fd uintptr) { shut = unix.Shutdown(int(fd), unix.SHUT_WR) }); err != nil {
		return err
	}
	return shut
}

// dialVsock connects to a guest's sshd.
func dialVsock(ctx context.Context, cid uint32) (vmguest.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock: %w", err)
	}
	if err := connectVsock(ctx, fd, cid); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("vsock: connect to guest %d: %w", cid, err)
	}
	return vsockConn{os.NewFile(uintptr(fd), "vsock")}, nil
}

func connectVsock(ctx context.Context, fd int, cid uint32) error {
	err := unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: sshPort})
	if !errors.Is(err, unix.EINPROGRESS) {
		return err
	}
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}} //nolint:gosec // a file descriptor
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := unix.Poll(poll, int((50 * time.Millisecond).Milliseconds()))
		if err != nil && !errors.Is(err, unix.EINTR) {
			return err
		}
		if n > 0 {
			break
		}
	}
	code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil {
		return err
	}
	if code != 0 {
		return unix.Errno(code)
	}
	return nil
}
