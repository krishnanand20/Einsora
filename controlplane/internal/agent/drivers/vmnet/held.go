package vmnet

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// What a connection from this machine has received and the guest hasn't taken, or has sent and the far
// side hasn't, waits in this machine's kernel, in memory that all programs' connections share. A guest
// could leave none for the rest: each connection may have megabytes waiting, and small packets take up
// several times their size. So what counts is the memory, not the bytes in it.
const (
	// defaultHeld is how much of it a guest's connections may take up, unless it's told.
	defaultHeld = 64 << 20
	// checkHeld is how often it's added up while there are any, and checkMany while there are more than
	// many: they can fill up faster. In checkMany, 1 Gbit/s of small packets takes up 10 MB. Adding up takes
	// about a microsecond for each.
	checkHeld = 100 * time.Millisecond
	checkMany = 20 * time.Millisecond
	many      = 32
	// tellHeld is how often too much of it is logged.
	tellHeld = 10 * time.Minute
)

// perConnection is the most that may wait each way for one TCP connection, in bytes: little enough that
// tens of them can wait at once in ordinary use, as when a guest's disk is slower than its downloads, and
// no more than macOS would allow by itself. Far servers send no more than this per round trip.
func perConnection(held int64) int { return int(min(max(held/many, 256<<10), 4<<20)) }

// Check reports whether this process can tell what its connections take up. If it can't, no guest should
// get a network.
func Check() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err == nil {
		_, err = taken(fd)
		_ = unix.Close(fd)
	}
	if err != nil {
		return fmt.Errorf("what a VM's connections take up: %w", err)
	}
	return nil
}

// hold limits what may wait for a connection from this machine, and counts it until it's let go of. End
// ends the connection for the guest too.
func (n *Network) hold(out net.Conn, end func()) error {
	var err error
	switch c := out.(type) {
	case *net.TCPConn:
		most := perConnection(n.held.Load())
		if err = control(c, resettable); err == nil {
			err = c.SetReadBuffer(most)
		}
		if err == nil {
			err = c.SetWriteBuffer(most)
		}
	case *net.UDPConn:
		err = c.SetReadBuffer(udpBuffer)
	default:
		err = fmt.Errorf("a %T can't be limited", out)
	}
	if err != nil {
		n.warned.Do(func() { n.cfg.Log.Warn("can't limit a VM's connections, so they're refused", "err", err) })
		return err
	}
	n.open.Store(out, end)
	select {
	case n.opened <- struct{}{}:
	default:
	}
	return nil
}

// watch keeps what the guest's connections take up within bounds, while there are any.
func (n *Network) watch() {
	var told time.Time
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-n.opened:
		}
		for left := 1; left > 0; {
			pause := checkHeld
			if left > many {
				pause = checkMany
			}
			select {
			case <-n.ctx.Done():
				return
			case <-time.After(pause):
			}
			var ended int
			if left, ended = n.trim(); ended > 0 && time.Since(told) >= tellHeld {
				told = time.Now()
				n.cfg.Log.Warn("a VM's connections took up too much of this machine's network memory: ended the ones with the most", "ended", ended)
			}
		}
	}
}

// trim ends the connections that take up the most, until the rest are within bounds. It reports how many
// there were, and how many of them it ended.
func (n *Network) trim() (open, ended int) {
	type holder struct {
		end   func()
		bytes int64
	}
	var all []holder
	var total int64
	n.open.Range(func(c, end any) bool {
		bytes := int64(holds(c.(net.Conn)))
		all = append(all, holder{end.(func()), bytes})
		total += bytes
		return true
	})
	slices.SortFunc(all, func(a, b holder) int { return cmp.Compare(b.bytes, a.bytes) })
	for ; total > n.held.Load(); ended++ {
		all[ended].end()
		total -= all[ended].bytes
	}
	return len(all), ended
}

// finish closes a connection from this machine once the far side has all that was sent, or resets it if
// that takes too long. Until then it's one of the guest's flows, and what it takes up is counted. A
// connection that ended for the guest by breaking does so for the far side too.
func (n *Network) finish(out net.Conn, whole bool) {
	sent := n.wait(func() bool { return unsent(out) == 0 })
	if whole && sent {
		_ = out.Close()
	} else {
		reset(out)
	}
	n.open.Delete(out)
}

// reset ends a connection at once, with whatever it still holds.
func reset(c net.Conn) {
	if t, ok := c.(*net.TCPConn); ok {
		_ = t.SetLinger(0)
	}
	_ = c.Close()
}

// holds is how much of this machine's memory a connection takes up. One that has ended takes none.
func holds(c net.Conn) (bytes int) {
	_ = control(c, func(fd int) (err error) { bytes, err = taken(fd); return err })
	return bytes
}

// unsent is how many bytes the far side of a connection hasn't confirmed.
func unsent(c net.Conn) (bytes int) {
	_ = control(c, func(fd int) error { bytes = unconfirmed(fd); return nil })
	return bytes
}

// control does something with a connection's socket.
func control(c net.Conn, do func(fd int) error) error {
	s, ok := c.(syscall.Conn)
	if !ok {
		return fmt.Errorf("a %T has no socket", c)
	}
	raw, err := s.SyscallConn()
	if err != nil {
		return err
	}
	var done error
	if err := raw.Control(func(fd uintptr) { done = do(int(fd)) }); err != nil {
		return err
	}
	return done
}
