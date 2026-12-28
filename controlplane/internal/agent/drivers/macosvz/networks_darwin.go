package macosvz

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

// networks are the ones this Mac is on, for a supervisor. Most of what lists them is denied to it once
// it's confined, so it opens two sockets before that. On one it asks for this Mac's addresses, each with
// its network, whenever it needs them. On the other the kernel announces changes, of which it needs the
// routers: nearly all are on those networks anyway, but one needn't be.
type networks struct {
	ask int // the first socket

	mu      sync.Mutex
	routers map[netip.Addr]bool
	lost    error // why the routers aren't known any more, if so
}

func followNetworks() (*networks, error) {
	ask, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return nil, fmt.Errorf("follow this Mac's networks: %w", err)
	}
	unix.CloseOnExec(ask)
	n := &networks{ask: ask, routers: map[netip.Addr]bool{}}
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, unix.AF_UNSPEC)
	if err != nil {
		_ = unix.Close(ask)
		return nil, fmt.Errorf("follow this Mac's networks: %w", err)
	}
	unix.CloseOnExec(fd)
	// Room for a burst, as when it wakes up: the kernel drops what doesn't fit, without a word.
	err = errors.Join(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 512<<10), unix.SetNonblock(fd, true))
	changes := os.NewFile(uintptr(fd), "routes") // once it's non-blocking, or closing it would wait for a read
	if err == nil {
		var raw []byte
		if raw, err = route.FetchRIB(unix.AF_INET, route.RIBTypeRoute, 0); err == nil { // after the socket's open, so no change is missed
			err = n.apply(raw)
		}
	}
	if err == nil {
		_, err = n.list()
	}
	if err != nil {
		_, _ = changes.Close(), unix.Close(ask)
		return nil, fmt.Errorf("list this Mac's networks: %w", err)
	}
	go n.follow(changes)
	return n, nil
}

// follow applies the changes as they come. Once it can't, the routers aren't known any more.
func (n *networks) follow(changes io.Reader) {
	b := make([]byte, 64<<10)
	for {
		size, err := changes.Read(b)
		if err == nil {
			err = n.apply(b[:size])
		}
		if err != nil {
			n.mu.Lock()
			n.lost = fmt.Errorf("follow this Mac's networks: %w", err)
			n.mu.Unlock()
			return
		}
	}
}

// apply notes what the kernel's messages say. Those of kinds that don't name a router are skipped unread.
func (n *networks) apply(raw []byte) error {
	for len(raw) >= 4 {
		size := int(raw[0]) | int(raw[1])<<8
		if size < 4 || size > len(raw) {
			return errors.New("the kernel sent half a message")
		}
		one, kind := raw[:size], int(raw[3])
		raw = raw[size:]
		switch kind {
		case unix.RTM_ADD, unix.RTM_CHANGE, unix.RTM_GET:
		default:
			continue
		}
		messages, err := route.ParseRIB(route.RIBTypeRoute, one)
		if err != nil {
			return err
		}
		for _, m := range messages {
			n.note(m)
		}
	}
	return nil
}

func (n *networks) note(m route.Message) {
	r, ok := m.(*route.RouteMessage)
	if !ok || r.Flags&syscall.RTF_GATEWAY == 0 || len(r.Addrs) <= unix.RTAX_GATEWAY {
		return
	}
	// One router can have many routes, so it's never forgotten.
	if router, ok := r.Addrs[unix.RTAX_GATEWAY].(*route.Inet4Addr); ok {
		n.mu.Lock()
		n.routers[netip.AddrFrom4(router.IP)] = true
		n.mu.Unlock()
	}
}

// list is this Mac's own addresses, each with the network it's on, and its routers, as
// vmguest.MachineAddresses has them.
func (n *networks) list() ([]netip.Prefix, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.lost != nil {
		return nil, n.lost
	}
	out, err := interfaceNetworks(n.ask)
	if err != nil {
		return nil, fmt.Errorf("list this Mac's networks: %w", err)
	}
	for router := range n.routers {
		out = append(out, netip.PrefixFrom(router, 32))
	}
	return out, nil
}

// What a socket is asked: every interface's addresses, and the network of one.
const (
	nameSize = unix.IFNAMSIZ
	// ifreqSize is a struct ifreq: an interface's name, and an address, which is longer for some kinds.
	ifreqSize    = nameSize + unix.SizeofSockaddrInet4
	addressStart = nameSize + 4 // in one with an IPv4 address
)

// interfaceNetworks are this Mac's own IPv4 addresses, and the networks they're on.
func interfaceNetworks(socket int) ([]netip.Prefix, error) {
	raw, err := interfaceAddresses(socket)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for len(raw) >= ifreqSize {
		size := nameSize + max(int(raw[nameSize]), unix.SizeofSockaddrInet4)
		if size > len(raw) {
			return nil, errors.New("the kernel sent half an address")
		}
		if raw[nameSize+1] == unix.AF_INET {
			ip := netip.AddrFrom4([4]byte(raw[addressStart:]))
			one := bytes.Clone(raw[:ifreqSize]) // with the address too: an interface can have several
			if err := ioctl(socket, unix.SIOCGIFNETMASK, one); err != nil {
				return nil, err
			}
			bits, all := net.IPMask(one[addressStart:][:4]).Size()
			if all == 0 {
				return nil, errors.New("the kernel sent something that isn't a network")
			}
			out = append(out, netip.PrefixFrom(ip, bits).Masked(), netip.PrefixFrom(ip, 32))
		}
		raw = raw[size:]
	}
	return out, nil
}

// interfaceAddresses is a struct ifreq for each address of this Mac's.
func interfaceAddresses(socket int) ([]byte, error) {
	for room := 16 << 10; room <= 4<<20; room *= 2 {
		buf := make([]byte, room)
		conf := binary.NativeEndian.AppendUint32(nil, uint32(room))                                           //nolint:gosec // above
		conf = binary.NativeEndian.AppendUint64(conf, uint64(uintptr(unsafe.Pointer(unsafe.SliceData(buf))))) //nolint:gosec // a struct ifconf, which is packed
		err := ioctl(socket, unix.SIOCGIFCONF, conf)
		runtime.KeepAlive(buf)
		if err != nil {
			return nil, err
		}
		// It leaves out what doesn't fit, without a word.
		if used := int(binary.NativeEndian.Uint32(conf)); used >= 0 && used < room/2 {
			return buf[:used], nil
		}
	}
	return nil, errors.New("this Mac has too many addresses")
}

func ioctl(fd int, request uintptr, arg []byte) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(unsafe.SliceData(arg)))) //nolint:gosec,staticcheck // as large as the request says; x/sys exports no wrapper for these requests
	if errno != 0 {
		return errno
	}
	return nil
}
