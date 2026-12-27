package libvirt

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

// bridge is a VM's SSH socket on this machine, to the vsock address its VM had when it was made.
type bridge struct {
	cid uint32
	*vmguest.Bridge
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
	b, err := vmguest.ServeSSH(d.ctx, path, func(ctx context.Context) (vmguest.Conn, error) {
		// libvirt gives a vsock address that's free to the next VM it starts, so it's checked
		// each time: this one may just have turned itself off.
		if info, err := d.hv.domain(ctx, id); err != nil {
			return nil, err
		} else if info.power == powerOff || info.cid != cid {
			return nil, errors.New("the VM isn't running there any more")
		}
		return d.dialGuest(ctx, cid)
	})
	if err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		b.Close()
		return nil
	}
	d.bridges[id] = &bridge{cid: cid, Bridge: b}
	d.mu.Unlock()
	d.opts.Log.Info("a VM's SSH is served on this machine", "workload", id, "socket", path)
	return nil
}

func (d *Driver) unbridge(id uuid.UUID) {
	d.mu.Lock()
	b := d.bridges[id]
	delete(d.bridges, id)
	d.mu.Unlock()
	if b != nil {
		b.Close()
	}
}
