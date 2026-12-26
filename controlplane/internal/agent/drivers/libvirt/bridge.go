package libvirt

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

	"github.com/google/uuid"
)

// guestConn is a connection to a guest: vsock, or a Unix socket in tests.
type guestConn interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	CloseWrite() error
}

const (
	// maxSessions is how many connections to one guest may be open at once.
	maxSessions = 64
	// dialTimeout bounds connecting to a guest that may be busy or shutting down.
	dialTimeout = 5 * time.Second
)

// bridge joins one VM's Unix socket on this machine to its sshd, over vsock.
type bridge struct {
	cid    uint32
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// bridge makes sure st's socket is served, to the vsock address its VM has now.
func (d *Driver) bridge(st state, cid uint32) error {
	id := st.Desired.ID
	if cid < 3 { // 0 to 2 are the hypervisor, this machine itself, and the host: never a guest
		return fmt.Errorf("the VM has no vsock address")
	}
	d.mu.Lock()
	old := d.bridges[id]
	closed := d.closed
	d.mu.Unlock()
	if closed || old != nil && old.cid == cid {
		return nil
	}
	d.unbridge(id)
	path := d.socket(st)
	if _, err := privateDirectory(filepath.Dir(path)); err != nil { // the run directory may not outlive a restart of the machine
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("serve the VM's SSH socket: %w", err)
	}
	ctx, cancel := context.WithCancel(d.ctx)
	b := &bridge{cid: cid, ln: ln, cancel: cancel}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		b.close()
		return nil
	}
	d.bridges[id] = b
	d.mu.Unlock()
	b.wg.Go(func() {
		b.serve(ctx, func(ctx context.Context, cid uint32) (guestConn, error) {
			// libvirt gives a vsock address that's free to the next VM it starts, so it's checked
			// each time: this one may just have turned itself off.
			if info, err := d.hv.domain(ctx, id); err != nil {
				return nil, err
			} else if info.power == powerOff || info.cid != cid {
				return nil, errors.New("the VM isn't running there any more")
			}
			return d.dialGuest(ctx, cid)
		})
	})
	d.opts.Log.Info("a VM's SSH is served on this machine", "workload", id, "socket", path)
	return nil
}

func (d *Driver) unbridge(id uuid.UUID) {
	d.mu.Lock()
	b := d.bridges[id]
	delete(d.bridges, id)
	d.mu.Unlock()
	if b != nil {
		b.close()
	}
}

// close ends the socket and every session through it.
func (b *bridge) close() {
	b.cancel()
	_ = b.ln.Close()
	b.wg.Wait()
}

func (b *bridge) serve(ctx context.Context, dial func(context.Context, uint32) (guestConn, error)) {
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
			b.join(ctx, c.(*net.UnixConn), dial)
		})
	}
}

// join copies both ways until both sides are done, or the bridge closes.
func (b *bridge) join(ctx context.Context, local *net.UnixConn, dial func(context.Context, uint32) (guestConn, error)) {
	defer func() { _ = local.Close() }()
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	guest, err := dial(dialCtx, b.cid)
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
