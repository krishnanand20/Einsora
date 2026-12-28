package macosvz

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmnet"
)

const (
	// shutdownGrace is how long a guest gets to shut down before it's turned off. It's asked again
	// every shutdownRepeat, since one that's still booting ignores the first request.
	shutdownGrace  = time.Minute
	shutdownRepeat = 10 * time.Second
	// startTimeout bounds starting the VM, and connectTimeout a connection to its guest.
	startTimeout   = 30 * time.Second
	connectTimeout = 5 * time.Second
	// frameBuffer is what each end of the guest's network holds for the other.
	frameBuffer = 2 << 20
	sshPort     = 22
	// maxWritten is the most a supervisor may write to its log, or it could fill this Mac's disk.
	maxWritten = 4 << 20
	// maxMemory is what a supervisor's memory is kept to, by freeing it sooner: above what all its
	// guest's connections can hold at once (vmnet).
	maxMemory = 600 << 20
)

// ended is how a VM ended, as its supervisor reports it. Clean means its guest shut down in order.
type ended struct {
	Clean bool `json:"clean"`
}

// wires are what a supervisor is given, as its file descriptors from 3 on (see Driver.start).
type wires struct {
	frames, requests *net.UnixConn
	orders           io.WriteCloser
	said             io.Reader
	ssh              net.Listener
	report           io.Writer
}

func given() (wires, error) {
	var w wires
	conn := func(fd uintptr) (*net.UnixConn, error) {
		f := os.NewFile(fd, "socket")
		defer func() { _ = f.Close() }()
		c, err := net.FileConn(f) // a copy
		if err != nil {
			return nil, err
		}
		u, ok := c.(*net.UnixConn)
		if !ok {
			return nil, errors.New("not a Unix socket")
		}
		return u, nil
	}
	var err error
	if w.frames, err = conn(3); err != nil {
		return w, err
	}
	if w.requests, err = conn(4); err != nil {
		return w, err
	}
	w.orders, w.said, w.report = os.NewFile(5, "orders"), os.NewFile(6, "said"), os.NewFile(8, "report")
	f := os.NewFile(7, "ssh")
	defer func() { _ = f.Close() }()
	w.ssh, err = net.FileListener(f)
	return w, err
}

// Supervise looks after a running VM until it ends: what `einsora vm-supervisor` does. SIGTERM asks the
// guest to shut down, and turns it off if it hasn't after a while. If the supervisor dies, the VM does.
func Supervise(args []string) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	signal.Ignore(syscall.SIGHUP)
	if err := limited(); err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "check" { // whether one could run here
		_, err := confined()
		return err
	}
	if len(args) != 4 {
		return errNotByHand
	}
	mac, err := net.ParseMAC(args[1])
	if err != nil {
		return err
	}
	grace, err := time.ParseDuration(args[2])
	if err != nil {
		return err
	}
	held, err := strconv.ParseInt(args[3], 10, 64)
	if err != nil || held <= 0 {
		return errNotByHand
	}
	w, err := given()
	if err != nil {
		return fmt.Errorf("%w: %w", errNotByHand, err)
	}
	near, err := confined()
	if err != nil {
		return err
	}
	clean, err := supervise(w, vmnet.Config{Frames: w.frames, MAC: mac, Near: near.list, Held: held}, grace, stop, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if failed := json.NewEncoder(w.report).Encode(ended{Clean: clean}); err == nil {
		err = failed
	}
	return err
}

// limited keeps this process from using up the Mac's memory and disk. Writing more than it may just
// fails: Go ignores the signal that would end it.
func limited() error {
	debug.SetMemoryLimit(maxMemory)
	return unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: maxWritten, Max: maxWritten})
}

// confined confines this process, once it has what it can't get afterwards.
func confined() (*networks, error) {
	near, err := followNetworks()
	if err != nil {
		return nil, err
	}
	_, _ = time.Now().Zone() // read from a file the first time
	return near, errors.Join(confine(), vmnet.Check())
}

var errNotByHand = errors.New("a VM's supervisor is only started by einsora itself")

// supervise looks after the VM, and reports whether its guest shut down in order, asked to or not.
func supervise(w wires, link vmnet.Config, grace time.Duration, stop <-chan os.Signal, log *slog.Logger) (bool, error) {
	off := func() { _ = w.orders.Close() } // the end of its helper's input turns the VM off
	defer off()
	link.Log = log
	network, err := vmnet.Start(link)
	if err != nil {
		return false, err
	}
	defer network.Close()
	guest := newConnector(w.requests)
	defer guest.close()
	said := make(chan string)
	go func() {
		lines := bufio.NewScanner(w.said)
		for lines.Scan() {
			said <- lines.Text()
		}
		close(said)
	}()

	var (
		on, clean, stopping bool
		deadline            = time.After(startTimeout)
		again               <-chan time.Time
	)
	ask := func() {
		_, _ = io.WriteString(w.orders, "stop\n") // a helper that's gone has ended the VM anyway
		again = time.After(shutdownRepeat)
	}
	for {
		select {
		case line, ok := <-said:
			switch {
			case !ok: // the helper is gone, and so is the VM
				if clean || stopping {
					return clean, nil
				}
				return false, errOff
			case line == "started" && !on:
				on = true
				if !stopping {
					deadline = nil
				}
				defer vmguest.Serve(context.Background(), w.ssh, guest.dial).Close()
				log.Info("the VM started")
			case line == "stopped":
				clean = true
			}
		case <-stop:
			if !stopping {
				stopping, deadline = true, time.After(grace)
				log.Info("asking the guest to shut down")
				ask()
			}
		case <-again:
			ask()
		case <-deadline:
			if !stopping {
				return false, errors.New("the VM didn't start in time")
			}
			log.Info("the guest didn't shut down in time, so it's turned off")
			deadline, again = nil, nil
			off()
		}
	}
}

var errOff = errors.New("the VM ended, and its guest hadn't shut down")

// connector gets connections to the guest from the helper: it sends a request, and the answer has the
// connection's file descriptor, if there's one. It then says that it has it: macOS now and then breaks
// a socket on its way between processes if its sender closes it too early, so the helper waits for that.
type connector struct {
	c  *net.UnixConn
	wg sync.WaitGroup

	mu      sync.Mutex
	next    uint32
	waiting map[uint32]chan vmguest.Conn
}

func newConnector(c *net.UnixConn) *connector {
	g := &connector{c: c, waiting: map[uint32]chan vmguest.Conn{}}
	g.wg.Go(g.receive)
	return g
}

func (g *connector) close() {
	_ = g.c.Close()
	g.wg.Wait()
}

// dial connects to the guest's sshd.
func (g *connector) dial(ctx context.Context) (vmguest.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	got := make(chan vmguest.Conn, 1)
	g.mu.Lock()
	g.next++
	id := g.next
	g.waiting[id] = got
	g.mu.Unlock()
	if err := g.send(id, sshPort); err != nil {
		g.forget(id)
		return nil, err
	}
	select {
	case c := <-got:
		if c == nil {
			return nil, errors.New("the guest refused the connection")
		}
		return c, nil
	case <-ctx.Done():
		if !g.forget(id) { // it's been answered meanwhile
			if c := <-got; c != nil {
				_ = c.Close()
			}
		}
		return nil, ctx.Err()
	}
}

// send asks for a connection to port, or with port 0 says that the one asked for has arrived.
func (g *connector) send(id, port uint32) error {
	_, err := g.c.Write(binary.NativeEndian.AppendUint32(binary.NativeEndian.AppendUint32(nil, id), port))
	return err
}

// forget drops a request nobody waits for any more, or reports that it's been answered.
func (g *connector) forget(id uint32) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, waiting := g.waiting[id]
	delete(g.waiting, id)
	return waiting
}

func (g *connector) receive() {
	body, control := make([]byte, 4), make([]byte, unix.CmsgSpace(4))
	for {
		n, size, _, _, err := g.c.ReadMsgUnix(body, control)
		if err != nil {
			return
		}
		c := received(control[:size])
		if n == len(body) {
			id := binary.NativeEndian.Uint32(body)
			if c != nil {
				_ = g.send(id, 0) // a helper that's gone needs no telling
			}
			g.mu.Lock()
			if got := g.waiting[id]; got != nil {
				delete(g.waiting, id)
				got <- c // it has room for one, and only gets one
				c = nil
			}
			g.mu.Unlock()
		}
		if c != nil {
			_ = c.Close()
		}
	}
}

// received is the connection in a message's control data, or nil.
func received(control []byte) vmguest.Conn {
	messages, err := unix.ParseSocketControlMessage(control)
	if err != nil || len(messages) != 1 {
		return nil
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 1 {
		return nil
	}
	unix.CloseOnExec(fds[0])
	if err := unix.SetNonblock(fds[0], true); err != nil {
		_ = unix.Close(fds[0])
		return nil
	}
	return vsockConn{os.NewFile(uintptr(fds[0]), "vsock")}
}

// vsockConn is a connection to a guest. Go's net package doesn't know its kind of socket, but the
// runtime polls any non-blocking file.
type vsockConn struct{ *os.File }

func (c vsockConn) CloseWrite() error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var shut error
	if err := raw.Control(func(fd uintptr) { shut = unix.Shutdown(int(fd), unix.SHUT_WR) }); err != nil {
		return err
	}
	return shut
}
