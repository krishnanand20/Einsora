package vmnet

import (
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// maxFrame is the largest frame read: anything longer than the link's MTU is dropped by the stack.
const maxFrame = 64 << 10

// link is the stack's end of the wire to the guest.
type link struct {
	frames io.ReadWriteCloser
	guest  tcpip.LinkAddress

	mu         sync.RWMutex
	dispatcher stack.NetworkDispatcher
}

// receive hands the guest's frames to the stack until the link closes.
func (l *link) receive() error {
	b := make([]byte, maxFrame)
	for {
		size, err := l.frames.Read(b)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if l.accepts(b[:size]) {
			l.deliver(b[:size])
		}
	}
}

// deliver gives the stack a copy of a frame.
func (l *link) deliver(frame []byte) {
	l.mu.RLock()
	to := l.dispatcher
	l.mu.RUnlock()
	if to == nil {
		return
	}
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
	defer pkt.DecRef()
	to.DeliverNetworkPacket(0, pkt)
}

// accepts decides which of the guest's frames the stack sees: ARP, and TCP and UDP over IPv4, from its
// own addresses only. The stack would answer pings to every address in the world itself, which would
// tell the guest that things are there that aren't.
func (l *link) accepts(frame []byte) bool {
	if len(frame) < header.EthernetMinimumSize {
		return false
	}
	eth := header.Ethernet(frame)
	if eth.SourceAddress() != l.guest {
		return false
	}
	body := frame[header.EthernetMinimumSize:]
	switch eth.Type() {
	case header.ARPProtocolNumber:
		return true
	case header.IPv4ProtocolNumber:
		if len(body) < header.IPv4MinimumSize {
			return false
		}
		ip := header.IPv4(body)
		p := ip.TransportProtocol()
		return ip.SourceAddress() == tcpip.AddrFrom4(Guest.As4()) && (p == header.TCPProtocolNumber || p == header.UDPProtocolNumber)
	}
	return false
}

// WritePackets sends the stack's packets to the guest.
func (l *link) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	sent := 0
	for _, pkt := range pkts.AsSlice() {
		v := pkt.ToView()
		err := l.send(v.AsSlice())
		v.Release()
		if err != nil {
			return sent, &tcpip.ErrNoBufferSpace{}
		}
		sent++
	}
	return sent, nil
}

// send writes one frame. macOS refuses one when the guest's end is full, instead of waiting, so this
// does, for as long as a busy guest may need: past that the frame is dropped, as on any network.
func (l *link) send(frame []byte) error {
	wait := 20 * time.Microsecond
	for {
		_, err := l.frames.Write(frame)
		if !errors.Is(err, syscall.ENOBUFS) || wait > 5*time.Millisecond {
			return err
		}
		time.Sleep(wait)
		wait *= 2
	}
}

func (l *link) Attach(d stack.NetworkDispatcher) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dispatcher = d
}

func (l *link) IsAttached() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.dispatcher != nil
}

// MTU is the largest frame: the Ethernet layer above takes its header off it.
func (l *link) MTU() uint32                                  { return MTU + header.EthernetMinimumSize }
func (l *link) SetMTU(uint32)                                {}
func (l *link) MaxHeaderLength() uint16                      { return 0 }
func (l *link) LinkAddress() tcpip.LinkAddress               { return gatewayMAC }
func (l *link) SetLinkAddress(tcpip.LinkAddress)             {}
func (l *link) Capabilities() stack.LinkEndpointCapabilities { return 0 }
func (l *link) Wait()                                        {}
func (l *link) ARPHardwareType() header.ARPHardwareType      { return header.ARPHardwareEther }
func (l *link) AddHeader(*stack.PacketBuffer)                {}
func (l *link) ParseHeader(*stack.PacketBuffer) bool         { return true }
func (l *link) Close()                                       {}
func (l *link) SetOnCloseAction(func())                      {}

// unreachable reports whether err says nothing listens at the other end of a UDP flow.
func unreachable(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.ENETDOWN)
}
