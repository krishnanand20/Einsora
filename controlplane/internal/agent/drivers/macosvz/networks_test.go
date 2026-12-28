//go:build darwin

package macosvz

import (
	"fmt"
	"maps"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

func sorted(ps []netip.Prefix) []netip.Prefix {
	slices.SortFunc(ps, func(a, b netip.Prefix) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(ps)
}

// What a supervisor starts with is what's listed the ordinary way.
func TestNetworksAtFirst(t *testing.T) {
	n, err := followNetworks()
	if err != nil {
		t.Fatal(err)
	}
	got, err := n.list()
	if err != nil {
		t.Fatal(err)
	}
	want, err := vmguest.MachineAddresses()
	if err != nil {
		t.Fatal(err)
	}
	if got, want = sorted(got), sorted(want); !slices.Equal(got, want) || len(want) == 0 {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Routers come from the kernel's messages.
func TestRoutersChange(t *testing.T) {
	n := &networks{routers: map[netip.Addr]bool{}}
	ip := func(s string) route.Addr { return &route.Inet4Addr{IP: netip.MustParseAddr(s).As4()} }
	via := func(flags int, router route.Addr) route.Message {
		return &route.RouteMessage{Type: unix.RTM_ADD, Flags: flags, Addrs: []route.Addr{ip("0.0.0.0"), router}}
	}
	n.note(via(unix.RTF_GATEWAY|unix.RTF_UP, ip("198.51.100.1")))
	n.note(via(unix.RTF_UP, ip("198.51.100.77")))               // a neighbour, not a router
	n.note(via(unix.RTF_GATEWAY, &route.LinkAddr{Index: 4}))    // an interface
	n.note(&route.RouteMessage{Flags: unix.RTF_GATEWAY})        // with no addresses
	n.note(&route.InterfaceAddrMessage{Type: unix.RTM_NEWADDR}) // something else
	if want := map[netip.Addr]bool{netip.MustParseAddr("198.51.100.1"): true}; !maps.Equal(n.routers, want) {
		t.Errorf("routers %v, want %v", n.routers, want)
	}
	for name, raw := range map[string][]byte{"half a message": {8, 0, 5, unix.RTM_ADD}, "no length": {0, 0, 5, unix.RTM_ADD}, "a short one": {8, 0, 5, unix.RTM_ADD, 0, 0, 0, 0}} {
		if err := n.apply(raw); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	if err := n.apply([]byte{4, 0, 5, unix.RTM_LOSING}); err != nil {
		t.Errorf("a message about something else: %v", err)
	}
}

// A supervisor that can't tell the networks any more knows none, so its guest gets no new connections.
func TestLostNetworks(t *testing.T) {
	for name, changes := range map[string]string{"they end": "", "one is broken": "\x08\x00\x05\x01"} {
		n, err := followNetworks()
		if err != nil {
			t.Fatal(err)
		}
		n.follow(strings.NewReader(changes))
		if got, err := n.list(); err == nil {
			t.Errorf("%s: still lists %v", name, got)
		}
	}
	if got, err := (&networks{ask: -1}).list(); err == nil {
		t.Errorf("without its socket: lists %v", got)
	}
}

// Once confined, a supervisor still knows this Mac's networks, and hears of changes. Asking for a route, which anyone may, is announced
// like a change.
func TestAConfinedSupervisorHearsOfChanges(t *testing.T) {
	ask := func() (string, error) {
		out, err := exec.Command("/sbin/route", "-n", "get", "default").CombinedOutput()
		return string(out), err
	}
	if out, err := ask(); err != nil || !strings.Contains(out, "gateway: ") {
		t.Skipf("this Mac has no router now: %s", out)
	}
	einsora, _ := self()
	known, err := vmguest.MachineAddresses()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		inside(t, []string{einsora, "probe-supervisor"}, []string{"know " + fmt.Sprint(sorted(known)), "hear-of-changes"}, []string{"networks"})
	}()
	for {
		select {
		case <-done:
			return
		case <-time.After(50 * time.Millisecond):
			_, _ = ask()
		}
	}
}

// However many VMs a Mac runs, half of its network memory stays for its other programs.
func TestShare(t *testing.T) {
	const memory = 512 << 20
	for _, cpus := range []int{4, 8, 11, 32} {
		var all int64
		for range cpus / 2 {
			all += share(memory, 2, cpus)
		}
		if all > memory/2 || all < memory/3 {
			t.Errorf("on %d CPUs, VMs with 2 each may take up %d of %d", cpus, all, memory)
		}
	}
	if got := share(memory, 64, 8); got != memory/2 {
		t.Errorf("one with more CPUs than there are may take up %d", got)
	}
}
