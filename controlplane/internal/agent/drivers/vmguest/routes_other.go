//go:build !darwin

package vmguest

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
)

// routers are the gateways in Linux's routing table.
func routers() ([]netip.Prefix, error) {
	routes, err := os.ReadFile("/proc/net/route")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list this machine's routes: %w", err)
	}
	return gateways(string(routes)), nil
}
