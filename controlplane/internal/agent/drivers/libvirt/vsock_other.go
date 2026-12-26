//go:build !linux

package libvirt

import (
	"context"
	"errors"
)

func dialVsock(context.Context, uint32) (guestConn, error) {
	return nil, errors.New("vsock to a guest needs Linux")
}
