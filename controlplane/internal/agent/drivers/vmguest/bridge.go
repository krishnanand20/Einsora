package vmguest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Conn is a connection to a guest: vsock, or a Unix socket in tests.
type Conn interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	CloseWrite() error
}

const (
	// maxSessions is how many connections to one guest may be open at once.
	maxSessions = 64
	// dialTimeout bounds connecting to a guest that may be busy or shutting down.
	dialTimeout = 5 * time.Second
	// probeTimeout bounds asking a booting guest whether its sshd answers yet.
	probeTimeout = 500 * time.Millisecond
)

// Bridge joins one VM's Unix socket on this machine to its sshd, over vsock.
type Bridge struct {
	ln     net.Listener
	dial   func(context.Context) (Conn, error)
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// ServeSSH serves a VM's sshd at path, which dial connects to, until ctx ends or the bridge closes.
func ServeSSH(ctx context.Context, path string, dial func(context.Context) (Conn, error)) (*Bridge, error) {
	ln, err := ListenSSH(path)
	if err != nil {
		return nil, err
	}
	return Serve(ctx, ln, dial), nil
}

// ListenSSH makes the Unix socket at path that a VM's sshd is served at.
func ListenSSH(path string) (*net.UnixListener, error) {
	if _, err := PrivateDirectory(filepath.Dir(path)); err != nil { // the run directory may not outlive a restart of the machine
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("serve the VM's SSH socket: %w", err)
	}
	return ln, nil
}

// Serve joins each connection to ln to a VM's sshd, which dial connects to, until ctx ends or the
// bridge closes.
func Serve(ctx context.Context, ln net.Listener, dial func(context.Context) (Conn, error)) *Bridge {
	ctx, cancel := context.WithCancel(ctx)
	b := &Bridge{ln: ln, dial: dial, cancel: cancel}
	b.wg.Go(func() { b.serve(ctx) })
	return b
}

// Close ends the socket and every session through it.
func (b *Bridge) Close() {
	b.cancel()
	_ = b.ln.Close()
	b.wg.Wait()
}

func (b *Bridge) serve(ctx context.Context) {
	slots := make(chan struct{}, maxSessions)
	for {
		c, err := b.ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			select { // such as too many open files: it may pass
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = c.Close()
			continue
		}
		b.wg.Go(func() {
			defer func() { <-slots }()
			b.join(ctx, c.(*net.UnixConn))
		})
	}
}

// join copies both ways until both sides are done, or the bridge closes.
func (b *Bridge) join(ctx context.Context, local *net.UnixConn) {
	defer func() { _ = local.Close() }()
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	guest, err := b.dial(dialCtx)
	cancel()
	if err != nil {
		return
	}
	defer func() { _ = guest.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = local.Close(); _ = guest.Close() })
	defer stop()
	var both sync.WaitGroup
	both.Go(func() { _, _ = io.Copy(guest, local); _ = guest.CloseWrite() })
	both.Go(func() { _, _ = io.Copy(local, guest); _ = local.CloseWrite() })
	both.Wait()
}

// AnswersSSH reports whether an sshd answers where dial connects to.
func AnswersSSH(ctx context.Context, dial func(context.Context) (Conn, error)) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	c, err := dial(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	deadline, _ := ctx.Deadline()
	if err := c.SetReadDeadline(deadline); err != nil {
		return false
	}
	banner := make([]byte, 4)
	n, err := c.Read(banner)
	return err == nil && string(banner[:n]) == "SSH-"
}
