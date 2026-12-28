// Package vmnet is a VM's network, in user space (ADR-0047): the guest's Ethernet frames end here, in
// a network stack of their own, and each TCP connection or UDP flow it opens becomes one from this
// machine, if its destination is allowed. The guest reaches the public internet and nothing nearer:
// not this machine, not the networks it's on, and no private address. Nothing here needs root or
// touches the system's firewall.
package vmnet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

// MTU is the largest packet on the link, as on the internet beyond it.
const MTU = 1500

// The link's two addresses. Every VM's network is its own, so they can all be the same.
var (
	Subnet  = netip.MustParsePrefix("10.213.0.0/30")
	Gateway = netip.MustParseAddr("10.213.0.1") // this end, which answers DNS and nothing else
	Guest   = netip.MustParseAddr("10.213.0.2")
)

// gatewayMAC is this end's Ethernet address: locally administered, on a link with one other end.
const gatewayMAC = tcpip.LinkAddress("\x02\x65\x69\x6e\x00\x01")

const (
	nic = 1
	// maxFlows is how many connections and UDP flows a guest may have open at once, so it can't use
	// up this machine's sockets, and maxDials how many of them may still be connecting.
	maxFlows = 1024
	maxDials = 128
	// maxUDP is how many of them may be UDP flows, DNS aside, and udpBuffer what each may have waiting
	// in this machine's kernel, in bytes: enough for a burst.
	maxUDP    = 256
	udpBuffer = 64 << 10
	// fromGuest and toGuest are the most a connection holds in each direction for a side that isn't
	// reading. With less from the guest, it sends slower; with more to it, it receives no faster.
	fromGuest   = 256 << 10
	toGuest     = 128 << 10
	dialTimeout = 10 * time.Second
	// udpIdle is how long a UDP flow lasts with nothing sent either way.
	udpIdle = 90 * time.Second
	// timeWait is how long a closed connection is remembered for stray packets. The link is one hop
	// long, so there are hardly any.
	timeWait = time.Second
	// lastData is how long either side gets to take the last data of a connection that has ended.
	lastData = 2 * time.Minute
	// nearFor is how long a list of this machine's networks is used before it's made again.
	nearFor = time.Second
)

// Config is one VM's network.
type Config struct {
	// Frames is the link to the VM: each Read and Write is one Ethernet frame.
	Frames io.ReadWriteCloser
	// MAC is the guest's Ethernet address. Frames from any other are dropped.
	MAC net.HardwareAddr
	// Near lists this machine's addresses and the networks it's on, private and public. Nil means
	// vmguest.MachineAddresses.
	Near func() ([]netip.Prefix, error)
	// Dial connects from this machine. Nil means a net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Resolvers are the DNS servers this machine uses. Nil means the ones in /etc/resolv.conf.
	Resolvers func() []netip.AddrPort
	// Held is how much of this machine's network memory, which all programs share, the guest's connections
	// may take up, in bytes. 0 means defaultHeld.
	Held int64
	Log  *slog.Logger
}

// Network is a VM's running network.
type Network struct {
	cfg    Config
	stack  *stack.Stack
	link   *link
	ctx    context.Context
	cancel context.CancelFunc
	flows  chan struct{}
	udps   chan struct{} // the flows that are UDP, DNS aside
	last   time.Duration // lastData, but in tests
	held   atomic.Int64  // Config.Held, but in tests
	warned sync.Once     // that connections can't be limited
	open   sync.Map      // the connections and UDP flows from this machine for the guest's: net.Conn → func() that ends both
	opened chan struct{} // that there's a new one
	wg     sync.WaitGroup

	mu      sync.Mutex
	near    []netip.Prefix
	nearErr error
	nearAt  time.Time
}

// Start starts a VM's network. It ends when Close is called, or the link does.
func Start(cfg Config) (*Network, error) {
	if len(cfg.MAC) != 6 {
		return nil, fmt.Errorf("a VM's network needs its Ethernet address, got %q", cfg.MAC)
	}
	if cfg.Near == nil {
		cfg.Near = vmguest.MachineAddresses
	}
	if cfg.Dial == nil {
		cfg.Dial = (&net.Dialer{}).DialContext
	}
	if cfg.Resolvers == nil {
		cfg.Resolvers = func() []netip.AddrPort { return systemResolvers("/etc/resolv.conf") }
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := &Network{cfg: cfg, ctx: ctx, cancel: cancel, flows: make(chan struct{}, maxFlows), udps: make(chan struct{}, maxUDP), opened: make(chan struct{}, 1), last: lastData,
		link: &link{frames: cfg.Frames, guest: tcpip.LinkAddress(cfg.MAC)}}
	n.held.Store(cmp.Or(cfg.Held, defaultHeld))
	if err := n.start(); err != nil {
		cancel()
		return nil, err
	}
	n.wg.Go(n.watch)
	n.wg.Go(func() { // until the link closes
		if err := n.link.receive(); err != nil && ctx.Err() == nil {
			cfg.Log.Warn("a VM's network link ended", "err", err)
		}
	})
	return n, nil
}

func (n *Network) start() error {
	n.stack = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	check := func(what string, err tcpip.Error) error {
		if err != nil {
			return fmt.Errorf("a VM's network: %s: %s", what, err)
		}
		return nil
	}
	sack, wait := tcpip.TCPSACKEnabled(true), tcpip.TCPTimeWaitTimeoutOption(timeWait)
	receive := tcpip.TCPReceiveBufferSizeRangeOption{Min: 4 << 10, Default: fromGuest, Max: fromGuest}
	send := tcpip.TCPSendBufferSizeRangeOption{Min: 4 << 10, Default: toGuest, Max: toGuest}
	addr := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(Gateway.As4()), PrefixLen: Subnet.Bits()}}
	err := errors.Join(
		check("SACK", n.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)),
		check("time wait", n.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &wait)),
		check("receive buffers", n.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &receive)),
		check("send buffers", n.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &send)),
		check("interface", n.stack.CreateNIC(nic, ethernet.New(n.link))),
		check("address", n.stack.AddProtocolAddress(nic, addr, stack.AddressProperties{})),
		// The guest's connections are to other addresses than this end's own: it answers for them all.
		check("promiscuous", n.stack.SetPromiscuousMode(nic, true)),
		check("spoofing", n.stack.SetSpoofing(nic, true)),
		// Where the guest is never has to be asked for, so nothing it says can change it.
		check("neighbour", n.stack.AddStaticNeighbor(nic, ipv4.ProtocolNumber, tcpip.AddrFrom4(Guest.As4()), tcpip.LinkAddress(n.cfg.MAC))),
	)
	if err != nil {
		return err
	}
	n.stack.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nic}})
	n.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(n.stack, fromGuest, maxDials, n.tcp).HandlePacket)
	n.stack.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(n.stack, n.udp).HandlePacket)
	return nil
}

// Close ends the network and every connection through it.
func (n *Network) Close() {
	n.cancel()
	_ = n.cfg.Frames.Close()
	n.wg.Wait()
	n.stack.Close()
}

// allowed reports whether the guest may connect to a: a public address, on none of the networks this
// machine is on now. If those can't be listed, nothing is allowed.
func (n *Network) allowed(a netip.Addr) bool {
	if !a.Is4() || slices.ContainsFunc(vmguest.Blocked, func(p netip.Prefix) bool { return p.Contains(a) }) {
		return false
	}
	near, err := n.networks()
	return err == nil && !slices.ContainsFunc(near, func(p netip.Prefix) bool { return p.Contains(a) })
}

// networks are the public ones this machine is on, a second old at most.
func (n *Network) networks() ([]netip.Prefix, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.nearAt.IsZero() || time.Since(n.nearAt) >= nearFor {
		all, err := n.cfg.Near()
		if err != nil && n.nearErr == nil {
			n.cfg.Log.Warn("can't list this machine's networks: a VM's new connections are refused until it can", "err", err)
		}
		n.near, n.nearErr, n.nearAt = vmguest.PublicNetworks(all), err, time.Now()
	}
	return n.near, n.nearErr
}

// take takes one of the guest's flows, or reports that it has no more.
func (n *Network) take() bool {
	select {
	case n.flows <- struct{}{}:
		return true
	default:
		return false
	}
}

func (n *Network) free() { <-n.flows }

func destination(id stack.TransportEndpointID) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4(id.LocalAddress.As4()), id.LocalPort)
}

func isDNS(to netip.AddrPort) bool { return to == netip.AddrPortFrom(Gateway, 53) }

// tcp handles a connection the guest opens, in a goroutine of its own. The guest's side is accepted
// only once the other is connected, so a refused connection looks refused to it.
func (n *Network) tcp(r *tcp.ForwarderRequest) {
	to := destination(r.ID())
	if !isDNS(to) && !n.allowed(to.Addr()) || !n.take() {
		r.Complete(true)
		return
	}
	defer n.free()
	var out net.Conn
	whole := false
	if !isDNS(to) {
		ctx, cancel := context.WithTimeout(n.ctx, dialTimeout)
		var err error
		out, err = n.cfg.Dial(ctx, "tcp4", to.String())
		cancel()
		if err != nil {
			r.Complete(true)
			return
		}
		if n.hold(out, func() { reset(out) }) != nil {
			reset(out)
			r.Complete(true)
			return
		}
		defer func() { n.finish(out, whole) }()
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	r.Complete(terr != nil)
	if terr != nil {
		return
	}
	if out != nil {
		n.open.Store(out, func() { ep.Abort(); reset(out) })
	}
	in := gonet.NewTCPConn(&wq, ep)
	defer n.retire(ep)
	defer func() { _ = in.Close() }()
	stop := context.AfterFunc(n.ctx, func() {
		_ = in.Close()
		if out != nil {
			reset(out)
		}
	})
	defer stop()
	if out == nil {
		n.dnsTCP(in)
		return
	}
	whole = join(in, out, ep.Abort)
}

// wait waits until done says so, and reports whether it did before a while was over, or the network.
func (n *Network) wait(done func() bool) bool {
	over := time.Now().Add(n.last)
	for pause := time.Millisecond; !done(); pause = min(2*pause, 100*time.Millisecond) {
		if time.Now().After(over) {
			return false
		}
		select {
		case <-n.ctx.Done():
			return false
		case <-time.After(pause):
		}
	}
	return true
}

// retire waits until the stack has let go of a closed connection, with what it still held for the
// guest. Until then the connection takes up one of the guest's flows, or a guest could fill this
// machine's memory by opening connections and never taking the last data. After a while it's reset.
func (n *Network) retire(ep tcpip.Endpoint) {
	gone := func() bool {
		s := tcp.EndpointState(ep.State()) //nolint:gosec // one of a few states
		return s == tcp.StateClose || s == tcp.StateError
	}
	if !n.wait(gone) {
		ep.Abort()
	}
}

// join copies both ways until both sides are done, passing on each side's end by itself, and reports
// whether both ended in order. If either breaks, both end, and the guest sees its connection reset.
func join(in *gonet.TCPConn, out net.Conn, abort func()) bool {
	var failed atomic.Bool
	broken := func() {
		failed.Store(true)
		abort()
		_ = out.SetDeadline(time.Unix(1, 0)) // long ago: it ends the copying, and what was sent still arrives
	}
	var both sync.WaitGroup
	both.Go(func() {
		_, err := io.Copy(out, in)
		if half, ok := out.(interface{ CloseWrite() error }); err == nil && ok {
			err = half.CloseWrite()
		}
		if err != nil {
			broken()
		}
	})
	both.Go(func() {
		_, err := io.Copy(in, out)
		if err == nil {
			err = in.CloseWrite()
		}
		if err != nil {
			broken()
		}
	})
	both.Wait()
	return !failed.Load()
}

// udp handles the first packet of a UDP flow. It's called as the packet arrives, so it doesn't wait
// for anything. A flow that isn't handled is answered as unreachable.
func (n *Network) udp(r *udp.ForwarderRequest) bool {
	to := destination(r.ID())
	if !isDNS(to) && !n.allowed(to.Addr()) || !n.take() {
		return false
	}
	free := n.free
	if !isDNS(to) {
		select {
		case n.udps <- struct{}{}:
			free = func() { <-n.udps; n.free() }
		default:
			n.free()
			return false
		}
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		free()
		return false
	}
	in := gonet.NewUDPConn(&wq, ep)
	n.wg.Go(func() {
		defer free()
		defer func() { _ = in.Close() }()
		if isDNS(to) {
			defer context.AfterFunc(n.ctx, func() { _ = in.Close() })()
			n.dnsUDP(in)
			return
		}
		ctx, cancel := context.WithTimeout(n.ctx, dialTimeout)
		out, err := n.cfg.Dial(ctx, "udp4", to.String())
		cancel()
		if err != nil {
			return
		}
		defer func() { _ = out.Close() }()
		end := func() { _ = in.Close(); _ = out.Close() }
		defer context.AfterFunc(n.ctx, end)()
		if n.hold(out, end) != nil {
			return
		}
		defer n.open.Delete(out)
		flow(in, out)
	})
	return true
}

// flow copies datagrams both ways until neither side has sent any for a while.
func flow(in, out net.Conn) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	pass := func(to, from net.Conn) {
		defer func() { _ = to.Close(); _ = from.Close() }()
		b := make([]byte, 64<<10)
		for {
			quiet := time.Since(time.Unix(0, last.Load()))
			if quiet >= udpIdle || from.SetReadDeadline(time.Now().Add(udpIdle-quiet)) != nil {
				return
			}
			size, err := from.Read(b)
			var timeout net.Error
			switch {
			case errors.As(err, &timeout) && timeout.Timeout():
				continue // the other side may have sent something meanwhile
			case errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF):
				return
			case err != nil:
				if unreachable(err) {
					return
				}
				continue
			}
			last.Store(time.Now().UnixNano())
			_, _ = to.Write(b[:size]) // one that's lost is lost, as on any network
		}
	}
	var both sync.WaitGroup
	both.Go(func() { pass(out, in) })
	both.Go(func() { pass(in, out) })
	both.Wait()
}
