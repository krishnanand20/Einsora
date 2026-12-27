package vmguest

import (
	"fmt"
	"net/netip"
	"syscall"

	"golang.org/x/net/route"
)

// routers are the gateways in macOS's routing table.
func routers() ([]netip.Prefix, error) {
	raw, err := route.FetchRIB(syscall.AF_INET, route.RIBTypeRoute, 0)
	if err != nil {
		return nil, fmt.Errorf("list this machine's routes: %w", err)
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, raw)
	if err != nil {
		return nil, fmt.Errorf("list this machine's routes: %w", err)
	}
	var out []netip.Prefix
	for _, m := range messages {
		r, ok := m.(*route.RouteMessage)
		if !ok || r.Flags&syscall.RTF_GATEWAY == 0 || len(r.Addrs) <= syscall.RTAX_GATEWAY {
			continue
		}
		if a, ok := r.Addrs[syscall.RTAX_GATEWAY].(*route.Inet4Addr); ok {
			out = append(out, netip.PrefixFrom(netip.AddrFrom4(a.IP), 32))
		}
	}
	return out, nil
}
