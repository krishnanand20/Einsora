package vmguest

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Blocked are the IPv4 ranges no guest may send to: everything that isn't the public internet, and
// the addresses clouds serve their machines' credentials from.
var Blocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT, Tailscale, and Alibaba Cloud's metadata
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure's platform address, which is public
	netip.MustParsePrefix("169.254.0.0/16"),   // link-local, with most clouds' metadata
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"), // multicast
	netip.MustParsePrefix("240.0.0.0/4"), // reserved, and broadcast
}

// PublicNetworks are the ones of networks that Blocked doesn't cover: a server with a public address
// would otherwise be reachable from its own guests, past its firewall, and so would its neighbours, as
// at a university or in a hosting company's network.
func PublicNetworks(networks []netip.Prefix) []netip.Prefix {
	covers := func(p netip.Prefix) func(netip.Prefix) bool {
		return func(by netip.Prefix) bool { return by.Bits() <= p.Bits() && by.Contains(p.Addr()) }
	}
	sorted := slices.Clone(networks)
	slices.SortFunc(sorted, func(a, b netip.Prefix) int { // the widest first
		return cmp.Or(cmp.Compare(a.Bits(), b.Bits()), a.Addr().Compare(b.Addr()))
	})
	var out []netip.Prefix
	for _, p := range sorted {
		p = p.Masked()
		if !p.Addr().Is4() || p.Bits() == 0 || slices.ContainsFunc(Blocked, covers(p)) || slices.ContainsFunc(out, covers(p)) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// MachineAddresses are this machine's own addresses, each with the network it's on, and its gateways,
// which may be on none of them, as on many rented servers.
func MachineAddresses() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("list this machine's addresses: %w", err)
	}
	var out []netip.Prefix
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() {
			out = append(out, p.Masked(), netip.PrefixFrom(p.Addr(), 32))
		}
	}
	near, err := routers()
	return append(out, near...), err
}

// gateways are the routers in Linux's /proc/net/route: its third column, in hexadecimal, with the
// bytes in this machine's order, which is little-endian wherever the driver runs.
func gateways(routes string) []netip.Prefix {
	var out []netip.Prefix
	for line := range strings.Lines(routes) {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		n, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || n == 0 { // the header, or a network this machine is on
			continue
		}
		var a [4]byte
		binary.LittleEndian.PutUint32(a[:], uint32(n))
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(a), 32))
	}
	return out
}
