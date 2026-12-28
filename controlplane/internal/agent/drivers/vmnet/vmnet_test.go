//go:build linux || darwin

package vmnet

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const public = "93.184.215.14" // where the test's servers seem to be

var guestMAC = net.HardwareAddr{0x52, 0x54, 0, 1, 2, 3}

// lab is a VM's network with a guest on it that has a network stack of its own, and the internet
// played by servers on this machine.
type lab struct {
	*testing.T
	net   *Network
	guest *stack.Stack
	wire  net.Conn // the guest's end, for frames no stack would send

	mu      sync.Mutex
	dialed  []string
	conns   []net.Conn        // from this machine
	servers map[string]string // what a public address and port really is
	near    []netip.Prefix
	nearErr error
	dns     []netip.AddrPort
	heard   [][]byte // the questions its resolvers were asked
}

// guestLink is a link that takes every frame, for the guest's side.
type guestLink struct{ link }

func (l *guestLink) LinkAddress() tcpip.LinkAddress { return tcpip.LinkAddress(guestMAC) }

func newLab(t *testing.T) *lab {
	t.Helper()
	l := &lab{T: t, servers: map[string]string{}}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ends [2]net.Conn
	for i, fd := range fds {
		for _, opt := range []int{syscall.SO_SNDBUF, syscall.SO_RCVBUF} {
			if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, opt, 1<<20); err != nil {
				t.Fatal(err)
			}
		}
		f := os.NewFile(uintptr(fd), "wire")
		if ends[i], err = net.FileConn(f); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	l.wire = ends[1]
	l.net, err = Start(Config{Frames: ends[0], MAC: guestMAC,
		Near:      func() ([]netip.Prefix, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.near, l.nearErr },
		Resolvers: func() []netip.AddrPort { l.mu.Lock(); defer l.mu.Unlock(); return l.dns },
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			l.mu.Lock()
			l.dialed = append(l.dialed, network+" "+address)
			to, ok := l.servers[address]
			for _, r := range l.dns {
				if r.String() == address {
					to, ok = address, true
				}
			}
			l.mu.Unlock()
			if !ok {
				return nil, syscall.ECONNREFUSED
			}
			c, err := (&net.Dialer{}).DialContext(ctx, network, to)
			if err == nil {
				l.mu.Lock()
				l.conns = append(l.conns, c)
				l.mu.Unlock()
			}
			return c, err
		}})
	if err != nil {
		t.Fatal(err)
	}
	l.guest = stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}})
	wire := &guestLink{link{frames: ends[1], guest: gatewayMAC}}
	if err := l.guest.CreateNIC(1, ethernet.New(wire)); err != nil {
		t.Fatal(err)
	}
	addr := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(Guest.As4()), PrefixLen: 30}}
	if err := l.guest.AddProtocolAddress(1, addr, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	on, _ := tcpip.NewSubnet(tcpip.AddrFrom4(Subnet.Addr().As4()), tcpip.MaskFromBytes(net.CIDRMask(30, 32)))
	l.guest.SetRouteTable([]tcpip.Route{{Destination: on, NIC: 1}, {Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(Gateway.As4()), NIC: 1}})
	go func() {
		b := make([]byte, maxFrame)
		for {
			size, err := ends[1].Read(b)
			if err != nil {
				return
			}
			wire.deliver(b[:size])
		}
	}()
	t.Cleanup(func() { l.net.Close(); _ = ends[1].Close(); l.guest.Close() })
	return l
}

// with changes what the lab's network sees around it, forgetting the list it has of this machine's
// networks.
func (l *lab) with(do func()) {
	l.mu.Lock()
	do()
	l.dialed = nil
	l.mu.Unlock()
	l.net.mu.Lock()
	l.net.nearAt = time.Time{}
	l.net.mu.Unlock()
}

func (l *lab) dials() []string { l.mu.Lock(); defer l.mu.Unlock(); return slices.Clone(l.dialed) }

func (l *lab) sockets() []net.Conn { l.mu.Lock(); defer l.mu.Unlock(); return slices.Clone(l.conns) }

func at(addr string) tcpip.FullAddress {
	a := netip.MustParseAddrPort(addr)
	return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(a.Addr().As4()), Port: a.Port()}
}

func (l *lab) dialTCP(addr string) (*gonet.TCPConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return gonet.DialContextTCP(ctx, l.guest, at(addr), ipv4.ProtocolNumber)
}

// serve runs a TCP server that seems to be at addr.
func (l *lab) serve(addr string, handle func(*net.TCPConn)) {
	l.Helper()
	// Its connections hold little that isn't read: the rest stays on this end.
	small := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) (err error) {
		return errors.Join(c.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 8<<10) }), err)
	}}
	ln, err := small.Listen(l.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		l.Fatal(err)
	}
	l.Cleanup(func() { _ = ln.Close() })
	l.with(func() { l.servers[addr] = ln.Addr().String() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); handle(c.(*net.TCPConn)) }()
		}
	}()
}

// The guest sends a lot, says it's done, and only then gets a lot back, whole.
func TestTCPBothWays(t *testing.T) {
	l := newLab(t)
	sent, answer := make([]byte, 3<<20), make([]byte, 3<<20) // many times what any buffer on the way holds
	_, _ = rand.Read(sent)
	_, _ = rand.Read(answer)
	got := make(chan [32]byte, 1)
	l.serve(public+":80", func(c *net.TCPConn) {
		h := sha256.New()
		_, _ = io.Copy(h, c) // until the guest's end is done
		got <- [32]byte(h.Sum(nil))
		_, _ = c.Write(answer)
	})
	c, err := l.dialTCP(public + ":80")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(sent); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if <-got != sha256.Sum256(sent) {
		t.Error("the server got something else")
	}
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	back, err := io.ReadAll(c)
	if err != nil || !bytes.Equal(back, answer) {
		t.Errorf("the guest got %d bytes of %d: %v", len(back), len(answer), err)
	}
	if d := l.dials(); len(d) != 1 || d[0] != "tcp4 "+public+":80" {
		t.Errorf("dialled %v", d)
	}
}

// A connection that breaks on the far side breaks for the guest too, and isn't taken for a clean end.
func TestTCPReset(t *testing.T) {
	l := newLab(t)
	l.serve(public+":80", func(c *net.TCPConn) {
		_, _ = c.Write([]byte("half"))
		time.Sleep(50 * time.Millisecond)
		_ = c.SetLinger(0) // closing it now resets it
	})
	c, err := l.dialTCP(public + ":80")
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(c)
	var late net.Error
	if err == nil || errors.As(err, &late) && late.Timeout() {
		t.Errorf("read %q, %v; want a reset", got, err)
	}
	if _, err := l.dialTCP(public + ":81"); err == nil {
		t.Error("a port nothing listens on was connected")
	}
}

// near is what this machine is on in the tests below, besides what's never public.
var near = []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("198.51.100.1/32")}

// forbidden are addresses no guest may reach, by why.
var forbidden = map[string]string{
	"this end of its own link": Gateway.String(), "itself": Guest.String(), "loopback": "127.0.0.1", "any address, which is loopback": "0.0.0.0",
	"a home network": "192.168.1.1", "an office network": "10.1.2.3", "Docker's network": "172.17.0.1", "cloud metadata": "169.254.169.254",
	"Azure's platform": "168.63.129.16", "Tailscale": "100.100.100.100", "multicast": "224.0.0.251", "broadcast": "255.255.255.255",
	"this machine's public address": "203.0.113.9", "a public neighbour": "203.0.113.50", "its router": "198.51.100.1",
}

func TestNothingNearIsReached(t *testing.T) {
	l := newLab(t)
	l.with(func() { l.near = near })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second) // some are refused, and some never answered
	defer cancel()
	var all sync.WaitGroup
	for why, a := range forbidden {
		all.Go(func() {
			if c, err := gonet.DialContextTCP(ctx, l.guest, at(a+":22"), ipv4.ProtocolNumber); err == nil {
				t.Errorf("TCP to %s (%s) connected", a, why)
				_ = c.Close()
			}
		})
		l.sendTCP(a, 22)
		l.sendUDP(a, 5353)
	}
	all.Wait()
	if d := l.dials(); len(d) != 0 {
		t.Errorf("this machine dialled %v", d)
	}
}

// The networks are followed as they change, and if they can't be listed nothing is allowed.
func TestTheNetworksHereAreFollowed(t *testing.T) {
	l := newLab(t)
	l.serve("203.0.113.50:80", func(c *net.TCPConn) { _, _ = c.Write([]byte("hello")) })
	try := func() bool {
		c, err := l.dialTCP("203.0.113.50:80")
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	}
	if !try() {
		t.Error("a public address elsewhere wasn't reached")
	}
	l.with(func() { l.near = near })
	if try() {
		t.Error("it was reached although this machine is on its network now")
	}
	l.with(func() { l.near, l.nearErr = nil, errors.New("no list") })
	if try() || len(l.dials()) != 0 {
		t.Errorf("connected without knowing this machine's networks: %v", l.dials())
	}
	l.with(func() { l.nearErr = nil })
	if !try() {
		t.Error("it stayed refused")
	}
}

// frame is an Ethernet frame with an IPv4 packet, built by hand so that anything in it can be wrong.
func frame(from net.HardwareAddr, kind uint16, src, dst string, proto tcpip.TransportProtocolNumber, body []byte) []byte {
	b := slices.Concat([]byte(gatewayMAC), from, binary.BigEndian.AppendUint16(nil, kind))
	ip := make([]byte, header.IPv4MinimumSize)
	header.IPv4(ip).Encode(&header.IPv4Fields{TotalLength: uint16(len(ip) + len(body)), TTL: 64, Protocol: uint8(proto), //nolint:gosec // small
		SrcAddr: tcpip.AddrFrom4(netip.MustParseAddr(src).As4()), DstAddr: tcpip.AddrFrom4(netip.MustParseAddr(dst).As4())})
	header.IPv4(ip).SetChecksum(^header.IPv4(ip).CalculateChecksum())
	return slices.Concat(b, ip, body)
}

func syn(src, dst string, port uint16) []byte {
	b := make([]byte, header.TCPMinimumSize)
	header.TCP(b).Encode(&header.TCPFields{SrcPort: 40000, DstPort: port, SeqNum: 1, DataOffset: header.TCPMinimumSize, Flags: header.TCPFlagSyn, WindowSize: 65535})
	sum := header.PseudoHeaderChecksum(header.TCPProtocolNumber, tcpip.AddrFrom4(netip.MustParseAddr(src).As4()), tcpip.AddrFrom4(netip.MustParseAddr(dst).As4()), uint16(len(b)))
	header.TCP(b).SetChecksum(^header.TCP(b).CalculateChecksum(sum))
	return b
}

func datagram(port uint16) []byte { // without a checksum, which IPv4 allows
	b := make([]byte, header.UDPMinimumSize+4)
	header.UDP(b).Encode(&header.UDPFields{SrcPort: 40000, DstPort: port, Length: uint16(len(b))}) //nolint:gosec // small
	return b
}

func (l *lab) send(b []byte) {
	l.Helper()
	if _, err := l.wire.Write(b); err != nil {
		l.Error(err)
	}
}
func (l *lab) sendTCP(to string, port uint16) {
	l.send(frame(guestMAC, 0x0800, Guest.String(), to, header.TCPProtocolNumber, syn(Guest.String(), to, port)))
}
func (l *lab) sendUDP(to string, port uint16) {
	l.send(frame(guestMAC, 0x0800, Guest.String(), to, header.UDPProtocolNumber, datagram(port)))
}

// Frames with another's address, or that aren't IPv4, are dropped before the stack sees them, whole or
// cut short, and nothing they hold stops the link.
func TestForgedAndBrokenFrames(t *testing.T) {
	l := newLab(t)
	other := net.HardwareAddr{0x52, 0x54, 0, 9, 9, 9}
	good := frame(guestMAC, 0x0800, Guest.String(), public, header.TCPProtocolNumber, syn(Guest.String(), public, 80))
	bad := map[string][]byte{
		"another MAC":        frame(other, 0x0800, Guest.String(), public, header.TCPProtocolNumber, syn(Guest.String(), public, 80)),
		"another IP address": frame(guestMAC, 0x0800, "10.213.0.3", public, header.TCPProtocolNumber, syn("10.213.0.3", public, 80)),
		"a public source":    frame(guestMAC, 0x0800, "8.8.8.8", public, header.TCPProtocolNumber, syn("8.8.8.8", public, 80)),
		"IPv6":               frame(guestMAC, 0x86dd, Guest.String(), public, header.TCPProtocolNumber, syn(Guest.String(), public, 80)),
		"a VLAN tag":         slices.Concat(good[:12], []byte{0x81, 0, 0, 1}, good[12:]),
		"SCTP":               frame(guestMAC, 0x0800, Guest.String(), public, 132, syn(Guest.String(), public, 80)),
	}
	for _, b := range bad {
		l.send(b)
	}
	for cut := 1; cut < len(good); cut++ { // every shorter version of a good one
		l.send(good[:cut])
	}
	time.Sleep(200 * time.Millisecond)
	if d := l.dials(); len(d) != 0 {
		t.Errorf("dialled %v", d)
	}
	l.send(good)
	for deadline := time.Now().Add(5 * time.Second); len(l.dials()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a good frame after them wasn't handled")
		}
	}
}

// Nothing answers a ping: the stack would, for every address there is.
func TestPingsAreNotAnswered(t *testing.T) {
	for _, to := range []string{public, "192.168.1.1", Gateway.String()} {
		l := newLab(t)
		echo := []byte{8, 0, 0xf7, 0xff, 0, 0, 0, 0}
		before := l.guest.Stats().IP.PacketsReceived.Value()
		l.send(frame(guestMAC, 0x0800, Guest.String(), to, header.ICMPv4ProtocolNumber, echo))
		time.Sleep(100 * time.Millisecond)
		if n := l.guest.Stats().IP.PacketsReceived.Value() - before; n != 0 {
			t.Errorf("a ping to %s was answered", to)
		}
	}
}

func TestUDP(t *testing.T) {
	l := newLab(t)
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	go func() {
		b := make([]byte, 64<<10)
		for {
			n, from, err := server.ReadFrom(b)
			if err != nil {
				return
			}
			_, _ = server.WriteTo(append([]byte("re: "), b[:n]...), from)
		}
	}()
	l.with(func() { l.servers[public+":123"] = server.LocalAddr().String() })
	to := at(public + ":123")
	c, err := gonet.DialUDP(l.guest, nil, &to, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	b := make([]byte, 64<<10)
	for _, msg := range []string{"one", "two", strings.Repeat("x", 4000)} { // the last in fragments
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := c.Read(b)
		if err != nil || string(b[:n]) != "re: "+msg {
			t.Fatalf("got %d bytes, %v", n, err)
		}
	}
	if d := l.dials(); len(d) != 1 || d[0] != "udp4 "+public+":123" {
		t.Errorf("dialled %v: one flow is one socket", d)
	}
}

// Datagrams that nobody takes wait in this machine's kernel, and can't be counted there. So a guest has
// fewer UDP flows, each with room for little.
func TestUDPIsLimited(t *testing.T) {
	l := newLab(t)
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	asked := l.resolver(map[string][]netip.Addr{"example.com.": {netip.MustParseAddr(public)}}, nil)
	l.with(func() { l.servers[public+":123"] = server.LocalAddr().String() })
	for range maxUDP - 1 {
		l.net.udps <- struct{}{}
	}
	l.sendUDP(public, 123)
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, from, err := server.ReadFrom(make([]byte, 100))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	room := 0
	for _, c := range l.sockets() {
		if c.LocalAddr().String() == from.String() {
			if err := control(c, func(fd int) (err error) {
				room, err = syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if room == 0 || room > 2*udpBuffer { // Linux counts its own overhead too
		t.Errorf("a flow has room for %d bytes in the kernel", room)
	}
	l.with(func() {})
	l.sendUDP(public, 124)
	time.Sleep(50 * time.Millisecond)
	if d := l.dials(); len(d) != 0 {
		t.Errorf("dialled %v past the limit", d)
	}
	if m, err := l.ask("example.com.", dnsmessage.TypeA, "udp"); err != nil || len(m.Answers) != 1 || len(asked()) != 1 {
		t.Errorf("DNS isn't part of it: %+v, %v", m, err)
	}
	if n := len(l.net.flows); n > 2 { // the one above, and the question, for a while
		t.Errorf("%d flows in use", n)
	}
}

// A guest with all its flows in use gets no more until one ends.
func TestFlowsAreLimited(t *testing.T) {
	l := newLab(t)
	l.serve(public+":80", func(c *net.TCPConn) { _, _ = io.Copy(io.Discard, c) })
	for range maxFlows - 1 {
		l.net.flows <- struct{}{}
	}
	first, err := l.dialTCP(public + ":80")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.dialTCP(public + ":80"); err == nil {
		t.Error("one more than the limit was connected")
	}
	l.sendUDP(public, 123)
	time.Sleep(100 * time.Millisecond)
	if d := l.dials(); len(d) != 1 {
		t.Errorf("dialled %v past the limit", d)
	}
	_ = first.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := l.dialTCP(public + ":80"); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a flow that ended wasn't given back")
		}
	}
}

// inUse waits until the guest has this many flows, or reports that it never does.
func (l *lab) inUse(want int) bool {
	for deadline := time.Now().Add(30 * time.Second); len(l.net.flows) != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// A connection that has ended still counts while its last data waits for the guest: it's in this
// machine's memory. A guest that takes it gets all of it, and one that never does is cut off.
func TestEndedConnectionsStillCount(t *testing.T) {
	for _, takes := range []bool{true, false} {
		l := newLab(t)
		small := tcpip.TCPReceiveBufferSizeRangeOption{Min: 4 << 10, Default: 8 << 10, Max: 8 << 10}
		if err := l.guest.SetTransportProtocolOption(tcp.ProtocolNumber, &small); err != nil {
			t.Fatal(err)
		}
		if l.net.last = time.Minute; !takes {
			l.net.last = 700 * time.Millisecond
		}
		data := make([]byte, 100<<10) // which fits in one connection's buffer here, and not in the guest's
		l.serve(public+":80", func(c *net.TCPConn) { _, _ = c.Write(data) })
		c, err := l.dialTCP(public + ":80")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond) // both sides have said they're done
		if n := len(l.net.flows); n != 1 {
			t.Errorf("%d flows in use with data left for the guest, want 1", n)
		}
		if takes {
			_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
			if got, err := io.ReadAll(c); err != nil || len(got) != len(data) {
				t.Errorf("the guest got %d bytes of %d: %v", len(got), len(data), err)
			}
			_ = c.Close()
		}
		if !l.inUse(0) {
			t.Errorf("the connection was never given back (guest takes its data: %t)", takes)
		}
	}
}

// unsent is how much this machine's kernel holds for the servers.
func (l *lab) unsent() (bytes int) {
	l.net.open.Range(func(c, _ any) bool { bytes += unsent(c.(net.Conn)); return true })
	return bytes
}

// fill sends to a server that reads nothing until some of it waits in this machine's kernel, and stays
// there, and returns how much it sent.
func (l *lab) fill(c net.Conn) (size int) {
	l.Helper()
	for calm := 0; calm < 20; time.Sleep(5 * time.Millisecond) {
		if l.unsent() >= 32<<10 {
			calm++
			continue
		}
		calm = 0
		n, err := c.Write(make([]byte, 16<<10))
		if size += n; err != nil || size > 16<<20 {
			l.Fatalf("nothing waits for the server after %d bytes: %v", size, err)
		}
	}
	return size
}

// So does one whose last data waits for the far side: it's in this machine's kernel. A server that takes
// it gets all of it, and one that never does is cut off.
func TestUnsentDataStillCounts(t *testing.T) {
	for _, takes := range []bool{true, false} {
		l := newLab(t)
		if l.net.last = time.Minute; !takes {
			l.net.last = 700 * time.Millisecond
		}
		type result struct {
			size int
			err  error
		}
		done, read, got := make(chan struct{}), make(chan struct{}), make(chan result, 1)
		l.serve(public+":80", func(c *net.TCPConn) {
			<-done
			_ = c.CloseWrite() // before it reads anything
			<-read
			_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
			b, err := io.ReadAll(c)
			got <- result{len(b), err}
		})
		c, err := l.dialTCP(public + ":80")
		if err != nil {
			t.Fatal(err)
		}
		size := l.fill(c)
		_ = c.CloseWrite()
		time.Sleep(50 * time.Millisecond)
		close(done) // the guest first, so that this end doesn't have to remember its connection for a while
		_, _ = io.ReadAll(c)
		_ = c.Close()
		time.Sleep(400 * time.Millisecond)
		if n := len(l.net.flows); n != 1 {
			t.Errorf("%d flows in use with data left for the server, want 1", n)
		}
		if !takes && !l.inUse(0) {
			t.Error("a connection whose server never reads was never given back")
		}
		close(read)
		switch r := <-got; {
		case takes && (r.err != nil || r.size != size):
			t.Errorf("the server got %d bytes of %d: %v", r.size, size, r.err)
		case !takes && r.err == nil:
			t.Errorf("the server took a connection that was cut off for a whole one, of %d bytes", r.size)
		}
		if !l.inUse(0) {
			t.Errorf("the connection was never given back (server takes its data: %t)", takes)
		}
	}
}

// A guest that breaks its connection breaks the server's too, once the server has what was sent.
func TestGuestResets(t *testing.T) {
	l := newLab(t)
	type result struct {
		size int
		err  error
	}
	read, got := make(chan struct{}), make(chan result, 1)
	l.serve(public+":80", func(c *net.TCPConn) {
		_, _ = c.Write([]byte("never read"))
		<-read
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		b, err := io.ReadAll(c)
		got <- result{len(b), err}
	})
	c, err := l.dialTCP(public + ":80")
	if err != nil {
		t.Fatal(err)
	}
	size := l.fill(c)
	_ = c.Close() // with something left to read, which resets it
	time.Sleep(100 * time.Millisecond)
	close(read)
	r := <-got
	var late net.Error
	if r.size != size || r.err == nil || errors.As(r.err, &late) && late.Timeout() {
		t.Errorf("the server read %d bytes of %d, and then: %v; want all of them, and a reset", r.size, size, r.err)
	}
	if !l.inUse(0) {
		t.Error("the connection was never given back")
	}
}

// Data that neither side takes waits in this machine's kernel, which all its programs share. With too
// much of it, the connections that hold the most are ended, and the others carry on.
func TestHeldDataIsLimited(t *testing.T) {
	l := newLab(t)
	stuck := make(chan struct{})
	defer close(stuck)
	fill := func(c net.Conn) { // until there's no room, or no connection
		b := make([]byte, 64<<10)
		for {
			if _, err := c.Write(b); err != nil {
				return
			}
		}
	}
	l.serve(public+":81", func(*net.TCPConn) { <-stuck })                // never reads
	l.serve(public+":82", func(c *net.TCPConn) { fill(c) })              // never stops
	l.serve(public+":83", func(c *net.TCPConn) { _, _ = io.Copy(c, c) }) // answers
	dial := func(port string) *gonet.TCPConn {
		c, err := l.dialTCP(public + ":" + port)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	works := dial("83")
	echo := func() {
		t.Helper()
		b := make([]byte, 4)
		_ = works.SetDeadline(time.Now().Add(10 * time.Second))
		_, sent := works.Write([]byte("ping"))
		if _, err := io.ReadFull(works, b); sent != nil || err != nil || string(b) != "ping" {
			t.Fatalf("an ordinary connection got %q: %v, %v", b, sent, err)
		}
	}
	up, down := dial("81"), dial("82")
	go fill(up)
	for deadline, full := time.Now().Add(10*time.Second), 0; full < 2; time.Sleep(20 * time.Millisecond) {
		full = 0
		l.net.open.Range(func(c, _ any) bool {
			if holds(c.(net.Conn)) >= 64<<10 {
				full++
			}
			return true
		})
		if time.Now().After(deadline) {
			t.Fatalf("%d of 2 connections hold anything", full)
		}
	}
	if open, n := l.net.trim(); open != 3 || n != 0 {
		t.Fatalf("ended %d of %d connections, which hold little", n, open)
	}
	echo()
	l.net.held.Store(16 << 10)
	if !l.inUse(1) { // within a second or so
		t.Fatalf("%d connections left, want the ordinary one", len(l.net.flows))
	}
	echo()
	_ = down.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err := io.Copy(io.Discard, down)
	var late net.Error
	if err == nil || errors.As(err, &late) && late.Timeout() {
		t.Errorf("the guest's connection ended with %v, want a reset", err)
	}
}

// What counts is the memory that waiting data takes up: for small packets, more than their size.
func TestSmallPacketsCountInFull(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	server, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	c, err := net.Dial("tcp4", server.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	far, err := server.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = far.Close() }()
	if n := holds(c); n != 0 {
		t.Errorf("a new connection takes up %d bytes", n)
	}
	const packets, size = 100, 600
	for range packets {
		if _, err := far.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond) // so that each goes by itself
	}
	time.Sleep(50 * time.Millisecond)
	if n := holds(c); n < packets*size*4/3 { // macOS takes four times their size, and Linux half as much again
		t.Errorf("%d packets of %d bytes take up only %d bytes", packets, size, n)
	}
	if n, err := io.CopyN(io.Discard, c, packets*size); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	if n := holds(c); n != 0 {
		t.Errorf("a connection with nothing waiting takes up %d bytes", n)
	}
	_ = c.Close()
	if n := holds(c); n != 0 {
		t.Errorf("a closed connection takes up %d bytes", n)
	}
}

// UDP flows count like connections do.
func TestHeldDatagramsAreLimited(t *testing.T) {
	l := newLab(t)
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	c, err := net.Dial("udp4", server.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ended := make(chan struct{})
	if err := l.net.hold(c, func() { l.net.open.Delete(c); close(ended) }); err != nil {
		t.Fatal(err)
	}
	for range 500 { // that nothing reads
		_, _ = server.WriteTo([]byte("x"), c.LocalAddr())
	}
	if n := holds(c); n < 100<<10 {
		t.Fatalf("they take up %d bytes", n)
	}
	select {
	case <-ended:
		t.Fatal("ended a flow within bounds")
	case <-time.After(3 * checkHeld):
	}
	l.net.held.Store(100 << 10)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("a flow that takes up too much wasn't ended")
	}
}

// Each connection may hold a part of what they all may, within reason.
func TestPerConnection(t *testing.T) {
	for held, want := range map[int64]int{1: 256 << 10, 16 << 20: 512 << 10, 64 << 20: 2 << 20, 1 << 30: 4 << 20} {
		if got := perConnection(held); got != want {
			t.Errorf("with %d for all, one connection may hold %d, want %d", held, got, want)
		}
	}
	l := newLab(t)
	l.net.held.Store(16 << 20)
	l.serve(public+":80", func(c *net.TCPConn) { _, _ = io.Copy(io.Discard, c) })
	if _, err := l.dialTCP(public + ":80"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	const most = 512 << 10
	for _, c := range l.sockets() {
		for _, option := range []int{syscall.SO_RCVBUF, syscall.SO_SNDBUF} {
			var room int
			err := control(c, func(fd int) (err error) {
				room, err = syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, option)
				return err
			})
			if err != nil || room == 0 || room > 2*most || runtime.GOOS == "darwin" && room != most { // Linux has a limit of its own, and counts its overhead
				t.Errorf("a connection has room for %d bytes in the kernel (%v)", room, err)
			}
		}
	}
	if n := len(l.sockets()); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// A connection that can't be limited isn't made.
func TestUnlimitedIsRefused(t *testing.T) {
	l := newLab(t)
	near, far := net.Pipe()
	defer func() { _, _ = near.Close(), far.Close() }()
	if err := l.net.hold(near, func() {}); err == nil {
		t.Error("took a connection whose memory can't be told")
	}
	if open, _ := l.net.trim(); open != 0 {
		t.Error("and counts it")
	}
}

// Closing the network ends what's open through it, on both sides.
func TestCloseEndsConnections(t *testing.T) {
	l := newLab(t)
	ended := make(chan struct{})
	l.serve(public+":80", func(c *net.TCPConn) { _, _ = io.Copy(io.Discard, c); close(ended) })
	if _, err := l.dialTCP(public + ":80"); err != nil {
		t.Fatal(err)
	}
	l.net.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the connection from this machine is still open")
	}
}

// resolver is a DNS server that answers with fixed records, over UDP and TCP, and keeps what it's asked.
func (l *lab) resolver(records map[string][]netip.Addr, tamper func([]byte) []byte) func() []string {
	l.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		l.Fatal(err)
	}
	ln, err := net.Listen("tcp4", pc.LocalAddr().String())
	if err != nil {
		l.Skip("the port is taken for TCP:", err)
	}
	l.Cleanup(func() { _ = pc.Close(); _ = ln.Close() })
	var mu sync.Mutex
	var asked []string
	answer := func(raw []byte) []byte {
		var m dnsmessage.Message
		if err := m.Unpack(raw); err != nil || len(m.Questions) != 1 {
			return nil
		}
		q := m.Questions[0]
		l.mu.Lock()
		l.heard = append(l.heard, slices.Clone(raw))
		l.mu.Unlock()
		mu.Lock()
		asked = append(asked, strings.TrimPrefix(q.Type.String(), "Type")+" "+q.Name.String())
		mu.Unlock()
		m.Response, m.Additionals = true, nil
		addrs, ok := records[q.Name.String()]
		if !ok {
			m.RCode = dnsmessage.RCodeNameError
		}
		for _, a := range addrs {
			h := dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60}
			if a.Is4() {
				m.Answers = append(m.Answers, dnsmessage.Resource{Header: h, Body: &dnsmessage.AResource{A: a.As4()}})
			} else {
				h.Type = dnsmessage.TypeAAAA
				m.Answers = append(m.Answers, dnsmessage.Resource{Header: h, Body: &dnsmessage.AAAAResource{AAAA: a.As16()}})
			}
		}
		out, err := m.Pack()
		if err != nil {
			return nil
		}
		if tamper != nil {
			out = tamper(out)
		}
		return out
	}
	go func() {
		b := make([]byte, 64<<10)
		for {
			n, from, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			if out := answer(b[:n]); out != nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				for {
					q, err := readMessage(c)
					if err != nil || writeMessage(c, answer(q)) != nil {
						return
					}
				}
			}()
		}
	}()
	l.with(func() { l.dns = append(l.dns, netip.MustParseAddrPort(pc.LocalAddr().String())) })
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(asked) }
}

// question is one a guest might ask.
func question(name string, kind dnsmessage.Type) dnsmessage.Message {
	return dnsmessage.Message{Header: dnsmessage.Header{ID: 77, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: kind, Class: dnsmessage.ClassINET}}}
}

// ask asks the network's resolver, as the guest.
func (l *lab) ask(name string, kind dnsmessage.Type, network string) (dnsmessage.Message, error) {
	l.Helper()
	return l.send53(question(name, kind), network)
}

func (l *lab) send53(q dnsmessage.Message, network string) (dnsmessage.Message, error) {
	l.Helper()
	raw, err := q.Pack()
	if err != nil {
		l.Fatal(err)
	}
	var out dnsmessage.Message
	to := at(Gateway.String() + ":53")
	if network == "tcp" {
		c, err := l.dialTCP(Gateway.String() + ":53")
		if err != nil {
			return out, err
		}
		defer func() { _ = c.Close() }()
		if err := writeMessage(c, raw); err != nil {
			return out, err
		}
		_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
		if raw, err = readMessage(c); err != nil {
			return out, err
		}
		return out, out.Unpack(raw)
	}
	c, err := gonet.DialUDP(l.guest, nil, &to, ipv4.ProtocolNumber)
	if err != nil {
		return out, err
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write(raw); err != nil {
		return out, err
	}
	b := make([]byte, 64<<10)
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	n, err := c.Read(b)
	if err != nil {
		return out, err
	}
	return out, out.Unpack(b[:n])
}

func TestDNS(t *testing.T) {
	l := newLab(t)
	ip := netip.MustParseAddr
	asked := l.resolver(map[string][]netip.Addr{
		"example.com.": {ip(public), ip("2606:2800:21f::1")}, "router.example.com.": {ip("192.168.1.1")}, "mixed.example.com.": {ip(public), ip("10.0.0.1")},
		"neighbour.example.com.": {ip("203.0.113.50")}, "six.example.com.": {ip("fd00::1")}, "mapped.example.com.": {ip("::ffff:192.168.1.1")},
		"8.8.8.8.in-addr.arpa.": nil, "printer.": {ip("192.168.1.9")},
	}, nil)
	l.with(func() { l.near = near })
	for _, c := range []struct {
		name    string
		kind    dnsmessage.Type
		code    dnsmessage.RCode
		answers int
		asks    bool // whether this machine's resolver hears of it
	}{
		{"example.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, 1, true}, // the test's resolver gives both kinds
		{"example.com.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, 1, true},
		{"nothing.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, true},
		{"router.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, true},
		{"mixed.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, true},
		{"neighbour.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, true},
		{"six.example.com.", dnsmessage.TypeAAAA, dnsmessage.RCodeNameError, 0, true},
		{"mapped.example.com.", dnsmessage.TypeAAAA, dnsmessage.RCodeNameError, 0, true},
		{"8.8.8.8.in-addr.arpa.", dnsmessage.TypePTR, dnsmessage.RCodeSuccess, 0, true},
		{"printer.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, false},
		{"printer.local.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, false},
		{"nas.Home.Arpa.", dnsmessage.TypeTXT, dnsmessage.RCodeNameError, 0, false},
		{"internal.", dnsmessage.TypeNS, dnsmessage.RCodeNameError, 0, false},
		{"nas.LAN.", dnsmessage.TypeA, dnsmessage.RCodeNameError, 0, false},
		{"dc1.corp.", dnsmessage.TypeSRV, dnsmessage.RCodeNameError, 0, false},
		{"1.1.168.192.in-addr.arpa.", dnsmessage.TypePTR, dnsmessage.RCodeNameError, 0, false},
		{"168.192.IN-ADDR.arpa.", dnsmessage.TypeNS, dnsmessage.RCodeNameError, 0, false},
		{"50.113.0.203.in-addr.arpa.", dnsmessage.TypePTR, dnsmessage.RCodeNameError, 0, false},
		{"b._dns-sd._udp.0.1.168.192.in-addr.arpa.", dnsmessage.TypePTR, dnsmessage.RCodeNameError, 0, false},
		{"1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.d.f.ip6.arpa.", dnsmessage.TypePTR, dnsmessage.RCodeNameError, 0, false},
	} {
		for _, network := range []string{"udp", "tcp"} {
			before := len(asked())
			m, err := l.ask(c.name, c.kind, network)
			if err != nil {
				t.Errorf("%s over %s: %v", c.name, network, err)
				continue
			}
			if m.ID != 77 || !m.Response || m.RCode != c.code || len(m.Answers) != c.answers || len(asked())-before != map[bool]int{true: 1}[c.asks] {
				t.Errorf("%s over %s: %v with %d answers, asked %v; want %v with %d", c.name, network, m.RCode, len(m.Answers), asked()[before:], c.code, c.answers)
			}
		}
	}
}

// Only the resolver's answer to the question asked is passed on, and the next resolver is asked
// when one has none.
func TestDNSResolversThatDoNotAnswer(t *testing.T) {
	l := newLab(t)
	records := map[string][]netip.Addr{"example.com.": {netip.MustParseAddr(public)}}
	if m, err := l.ask("example.com.", dnsmessage.TypeA, "udp"); err != nil || m.RCode != dnsmessage.RCodeServerFailure {
		t.Errorf("with no resolver: %v, %v", m.RCode, err)
	}
	l.resolver(records, func(b []byte) []byte { b[0]++; return b }) // its answers have another question's ID
	l.resolver(records, nil)
	m, err := l.ask("example.com.", dnsmessage.TypeA, "tcp")
	if err != nil || len(m.Answers) != 1 {
		t.Errorf("the second resolver: %d answers, %v", len(m.Answers), err)
	}
	l.with(func() { l.dns = l.dns[:1] })
	if m, err := l.ask("example.com.", dnsmessage.TypeA, "udp"); err != nil || m.RCode != dnsmessage.RCodeServerFailure || len(m.Answers) != 0 {
		t.Errorf("only the forged answer: %v with %d answers, %v", m.RCode, len(m.Answers), err)
	}
}

// Only ordinary questions are asked, and in this end's own words: nothing else a guest puts in a
// message reaches the resolvers this machine trusts, which may trust it with more.
func TestDNSAsksNothingElse(t *testing.T) {
	l := newLab(t)
	asked := l.resolver(map[string][]netip.Addr{"example.com.": {netip.MustParseAddr(public)}}, nil)
	record := func(kind dnsmessage.Type, class dnsmessage.Class, body dnsmessage.ResourceBody) dnsmessage.Resource {
		return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example.com."), Type: kind, Class: class}, Body: body}
	}
	secret := []byte("something for the resolver only")
	for name, change := range map[string]func(*dnsmessage.Message){
		"an update":      func(m *dnsmessage.Message) { m.OpCode = 5; m.Questions[0].Type = dnsmessage.TypeSOA },
		"a notification": func(m *dnsmessage.Message) { m.OpCode = 4; m.Questions[0].Type = dnsmessage.TypeSOA },
		"a whole zone":   func(m *dnsmessage.Message) { m.Questions[0].Type = 252 },
		"its changes":    func(m *dnsmessage.Message) { m.Questions[0].Type = 251 },
		"everything":     func(m *dnsmessage.Message) { m.Questions[0].Type = dnsmessage.TypeALL },
		"another class":  func(m *dnsmessage.Message) { m.Questions[0].Class = dnsmessage.ClassCHAOS },
		"a key exchange": func(m *dnsmessage.Message) { m.Questions[0].Type = 249 },
		"two questions":  func(m *dnsmessage.Message) { m.Questions = append(m.Questions, m.Questions[0]) },
		"no question":    func(m *dnsmessage.Message) { m.Questions = nil },
		"any class":      func(m *dnsmessage.Message) { m.Questions[0].Class = dnsmessage.ClassANY },
	} {
		for _, network := range []string{"udp", "tcp"} {
			q := question("example.com.", dnsmessage.TypeA)
			change(&q)
			m, err := l.send53(q, network)
			if err != nil || m.ID != 77 || !m.Response || m.RCode != dnsmessage.RCodeNotImplemented && m.RCode != dnsmessage.RCodeFormatError || len(m.Answers) != 0 {
				t.Errorf("%s over %s: %v with %d answers, %v", name, network, m.RCode, len(m.Answers), err)
			}
		}
	}
	if got := asked(); len(got) != 0 {
		t.Fatalf("the resolver was asked %v", got)
	}
	q := question("example.com.", dnsmessage.TypeA)
	q.CheckingDisabled, q.AuthenticData = true, true
	q.Answers = []dnsmessage.Resource{record(dnsmessage.TypeTXT, dnsmessage.ClassINET, &dnsmessage.TXTResource{TXT: []string{string(secret)}})}
	q.Authorities, q.Additionals = q.Answers, []dnsmessage.Resource{q.Answers[0],
		record(dnsmessage.TypeOPT, 4096, &dnsmessage.OPTResource{Options: []dnsmessage.Option{{Code: 8, Data: secret}}})}
	q.Additionals[1].Header.Name = dnsmessage.MustNewName(".")
	m, err := l.send53(q, "udp")
	if err != nil || len(m.Answers) != 1 || len(m.Additionals) != 1 || m.Additionals[0].Header.Type != dnsmessage.TypeOPT {
		t.Errorf("a question with more in it: %+v, %v; want its answer, in EDNS as it was asked", m, err)
	}
	var heard dnsmessage.Message
	if len(l.heard) != 1 || heard.Unpack(l.heard[0]) != nil || bytes.Contains(l.heard[0], secret) || len(heard.Answers)+len(heard.Authorities) != 0 || len(heard.Additionals) != 1 || heard.CheckingDisabled || heard.AuthenticData {
		t.Errorf("the resolver heard more than the question: %+v", heard)
	}
}

// A guest gets the records it asked for, and none that tell it about the networks here, wherever in
// an answer they are.
func TestDNSAnswersAreRebuilt(t *testing.T) {
	name, private := dnsmessage.MustNewName("example.com."), [4]byte{192, 168, 1, 1}
	header := func(kind dnsmessage.Type) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: name, Type: kind, Class: dnsmessage.ClassINET, TTL: 60}
	}
	a := func(ip [4]byte) dnsmessage.Resource {
		return dnsmessage.Resource{Header: header(dnsmessage.TypeA), Body: &dnsmessage.AResource{A: ip}}
	}
	good := netip.MustParseAddr(public).As4()
	https := func(key dnsmessage.SVCParamKey, value []byte) dnsmessage.Resource {
		r := &dnsmessage.HTTPSResource{SVCBResource: dnsmessage.SVCBResource{Priority: 1, Target: dnsmessage.MustNewName(".")}}
		r.SetParam(dnsmessage.SVCParamALPN, []byte("\x02h2"))
		r.SetParam(key, value)
		return dnsmessage.Resource{Header: header(dnsmessage.TypeHTTPS), Body: r}
	}
	svcb := dnsmessage.Resource{Header: header(dnsmessage.TypeSVCB), Body: &dnsmessage.SVCBResource{Priority: 1, Target: name, Params: []dnsmessage.SVCParam{{Key: dnsmessage.SVCParamIPv4Hint, Value: private[:]}}}}
	ns := dnsmessage.Resource{Header: header(dnsmessage.TypeNS), Body: &dnsmessage.NSResource{NS: dnsmessage.MustNewName("dc1.corp.example.")}}
	soa := dnsmessage.Resource{Header: header(dnsmessage.TypeSOA), Body: &dnsmessage.SOAResource{NS: name, MBox: name, MinTTL: 60}}
	alias := dnsmessage.Resource{Header: header(dnsmessage.TypeCNAME), Body: &dnsmessage.CNAMEResource{CNAME: name}}
	other := a(good)
	other.Header.Class = dnsmessage.ClassCHAOS
	four, six := dnsmessage.SVCParamIPv4Hint, dnsmessage.SVCParamIPv6Hint
	const withheld = -1 // as if there were no such name
	type message = dnsmessage.Message
	type records = []dnsmessage.Resource
	for _, c := range []struct {
		name                 string
		kind                 dnsmessage.Type
		from                 message
		answers, authorities int
	}{
		{"an alias and its address", dnsmessage.TypeA, message{Answers: records{alias, a(good)}}, 2, 0},
		{"a private address besides", dnsmessage.TypeA, message{Answers: records{alias, a(good)}, Additionals: records{a(private)}, Authorities: records{ns}}, 2, 0},
		{"a private address among them", dnsmessage.TypeA, message{Answers: records{a(good), a(private)}}, withheld, 0},
		{"no such record", dnsmessage.TypeA, message{Authorities: records{soa, ns, a(private)}}, 0, 1},
		{"something else", dnsmessage.TypeTXT, message{Answers: records{a(private), ns}}, 0, 0},
		{"another class", dnsmessage.TypeA, message{Answers: records{other}}, 0, 0},
		{"a service", dnsmessage.TypeHTTPS, message{Answers: records{https(four, good[:])}}, 1, 0},
		{"a service here", dnsmessage.TypeHTTPS, message{Answers: records{https(four, append(good[:], private[:]...))}}, withheld, 0},
		{"a service here, by IPv6", dnsmessage.TypeHTTPS, message{Answers: records{https(six, net.ParseIP("fd00::1"))}}, withheld, 0},
		{"a service with half an address", dnsmessage.TypeHTTPS, message{Answers: records{https(four, private[:3])}}, withheld, 0},
		{"another kind of service here", dnsmessage.TypeSVCB, message{Answers: records{svcb}}, withheld, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLab(t)
			l.resolver(map[string][]netip.Addr{"example.com.": nil}, func(raw []byte) []byte {
				var m dnsmessage.Message
				if err := m.Unpack(raw); err != nil {
					return nil
				}
				m.Answers, m.Authorities, m.Additionals = c.from.Answers, c.from.Authorities, c.from.Additionals
				out, err := m.Pack()
				if err != nil {
					t.Error(err)
				}
				return out
			})
			m, err := l.ask("example.com.", c.kind, "udp")
			if (m.RCode == dnsmessage.RCodeNameError) != (c.answers == withheld) {
				t.Errorf("the guest is told %v", m.RCode)
			}
			if err != nil || len(m.Answers) != max(c.answers, 0) || len(m.Authorities) != c.authorities || len(m.Additionals) != 0 {
				t.Errorf("%v with %d answers, %d authorities, and %d more, %v; want %d and %d", m.RCode, len(m.Answers), len(m.Authorities), len(m.Additionals), err, c.answers, c.authorities)
			}
		})
	}
}

// An answer too long for the guest's datagrams says so, and comes whole over TCP.
func TestDNSLongAnswers(t *testing.T) {
	l := newLab(t)
	var many []netip.Addr
	for i := range 60 {
		many = append(many, netip.AddrFrom4([4]byte{93, 184, 1, byte(i)}))
	}
	l.resolver(map[string][]netip.Addr{"example.com.": many}, nil)
	for _, c := range []struct {
		network string
		takes   int // the largest datagram the guest says it takes
		whole   bool
	}{{"udp", 0, false}, {"udp", 100, false}, {"udp", 1232, true}, {"tcp", 0, true}} {
		q := question("example.com.", dnsmessage.TypeA)
		if c.takes > 0 {
			q.Additionals = []dnsmessage.Resource{edns()}
			q.Additionals[0].Header.Class = dnsmessage.Class(c.takes) //nolint:gosec // small
		}
		m, err := l.send53(q, c.network)
		if err != nil || m.Truncated == c.whole || len(m.Answers) != map[bool]int{true: len(many)}[c.whole] {
			t.Errorf("over %s in %d bytes: %d answers, truncated %t, %v", c.network, c.takes, len(m.Answers), m.Truncated, err)
		}
	}
}

func TestSystemResolvers(t *testing.T) {
	path := t.TempDir() + "/resolv.conf"
	text := "# a comment\nsearch home.example\nnameserver 192.168.1.1\nnameserver fe80::1%en0\nnameserver nonsense\nnameserver\noptions ndots:1\nnameserver 127.0.0.1\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range systemResolvers(path) {
		got = append(got, r.String())
	}
	if want := "192.168.1.1:53 [fe80::1%en0]:53 127.0.0.1:53"; strings.Join(got, " ") != want {
		t.Errorf("got %v, want %s", got, want)
	}
	if got := systemResolvers(path + ".none"); got != nil {
		t.Errorf("without the file: %v", got)
	}
}

// Whatever bytes a guest or a resolver sends, reading them ends in an answer or nothing, never a panic.
func FuzzDNS(f *testing.F) {
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 1}, Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("1.1.168.192.in-addr.arpa."), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET}}}
	raw, _ := q.Pack()
	f.Add(raw)
	f.Add([]byte{0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xc0, 0x0c, 0, 1, 0, 1})
	n := &Network{ctx: context.Background(), cfg: Config{Near: func() ([]netip.Prefix, error) { return near, nil }, Resolvers: func() []netip.AddrPort { return nil }}}
	f.Fuzz(func(_ *testing.T, b []byte) {
		n.answer(b, "udp")
		if m, ok := parse(b, 1, q.Questions[0]); ok {
			n.records(q.Questions[0], m)
		}
	})
}
