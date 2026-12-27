//go:build !linux

package libvirt

import (
	"context"
	"errors"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

func dialVsock(context.Context, uint32) (vmguest.Conn, error) {
	return nil, errors.New("vsock to a guest needs Linux")
}
