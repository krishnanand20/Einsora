//go:build darwin

package macosvz

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmnet"
)

// TestMain lets this test binary stand in for einsora, which runs itself as each VM's supervisor, and
// for the VM helper.
func TestMain(m *testing.M) {
	if len(os.Args) < 2 {
		os.Exit(m.Run())
	}
	switch os.Args[1] {
	case Command:
		if err := Supervise(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "supervisor:", err)
			os.Exit(1)
		}
		os.Exit(0)
	case "check":
		os.Exit(0)
	case "run":
		fakeHelper()
	case "probe-supervisor":
		var err error
		if around, err = confined(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		probe(os.Args[2:])
	case "probe":
		probe(os.Args[2:])
	case "fill-log": // writes more than a supervisor may, and carries on
		if err := limited(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for range 5 << 10 {
			_, _ = os.Stdout.WriteString(strings.Repeat("noise ", 200) + "\n")
		}
		fmt.Fprintln(os.Stderr, "still here")
		os.Exit(0)
	default:
		os.Exit(m.Run())
	}
}

// How a fake VM behaves: the first line of its disk, which comes from the image it's cloned from.
const (
	obeys    = "obeys"    // shuts down when asked
	deaf     = "deaf"     // never shuts down, and answers nothing it's asked
	mute     = "mute"     // on, but its sshd never answers
	brief    = "brief"    // shuts down by itself, before its sshd ever answered
	broken   = "broken"   // doesn't start
	helpless = "helpless" // its helper doesn't notice that its supervisor is gone
)

// bootsAt is where a fake VM counts its boots, on its disk.
const bootsAt = 4096

// fakeHelper does what einsora-vz does, without a VM: its "guest's sshd" says its version and then
// obeys a few commands. It runs in the helper's sandbox, as the real one does.
func fakeHelper() {
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	if err != nil {
		os.Exit(1)
	}
	var c struct {
		CPUs, MemoryMiB            int
		MAC, Disk, Seed, Variables string
	}
	if err := json.Unmarshal(line, &c); err != nil || c.CPUs == 0 || c.MemoryMiB == 0 || c.MAC == "" {
		fmt.Fprintln(os.Stderr, "not a VM:", string(line))
		os.Exit(1)
	}
	disk, err := os.OpenFile(c.Disk, os.O_RDWR, 0)
	if err == nil {
		err = unix.Flock(int(disk.Fd()), unix.LOCK_EX|unix.LOCK_NB) // as the process macOS runs a VM in does
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	first, _ := bufio.NewReader(io.NewSectionReader(disk, 0, 100)).ReadString('\n')
	how := strings.TrimSpace(first)
	boots := make([]byte, 1)
	_, _ = disk.ReadAt(boots, bootsAt)
	boots[0]++
	if _, err := disk.WriteAt(boots, bootsAt); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(c.Variables, []byte("efi"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if how == broken {
		fmt.Fprintln(os.Stderr, "couldn't start the VM: it's broken")
		os.Exit(1)
	}
	fmt.Println("started")
	off := func() {
		fmt.Println("stopped")
		os.Exit(0)
	}
	if how == brief {
		off()
	}
	go func() {
		for {
			line, err := in.ReadString('\n')
			switch {
			case err != nil && how == helpless:
				time.Sleep(time.Minute)
				os.Exit(1)
			case err != nil:
				os.Exit(1)
			case line == "stop\n" && how != deaf:
				off()
			}
		}
	}()
	request, sent := make([]byte, 8), map[uint32]int{}
	var unreceived atomic.Int64
	for {
		if n, err := unix.Read(4, request); err != nil || n != len(request) {
			select {} // its supervisor is gone, which the loop above notices
		}
		id, port := request[:4], binary.NativeEndian.Uint32(request[4:])
		if port == 0 { // it has arrived
			_ = unix.Close(sent[binary.NativeEndian.Uint32(id)])
			delete(sent, binary.NativeEndian.Uint32(id))
			unreceived.Store(int64(len(sent)))
			continue
		}
		if how == mute || port != sshPort {
			_ = unix.Sendmsg(4, id, nil, nil, 0)
			continue
		}
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		if err != nil {
			os.Exit(1)
		}
		_ = unix.Sendmsg(4, id, unix.UnixRights(pair[0]), nil, 0)
		sent[binary.NativeEndian.Uint32(id)] = pair[0]
		unreceived.Store(int64(len(sent)))
		go func() {
			guest := os.NewFile(uintptr(pair[1]), "guest")
			defer func() { _ = guest.Close() }()
			_, _ = io.WriteString(guest, "SSH-2.0-fake\r\n")
			commands := bufio.NewReader(guest)
			for {
				command, err := commands.ReadString('\n')
				if err != nil {
					return
				}
				switch command {
				case "poweroff\n":
					off()
				case "crash\n":
					fmt.Fprintln(os.Stderr, "the VM stopped: it crashed")
					os.Exit(1)
				case "sent\n":
					_, _ = fmt.Fprintf(guest, "%d\n", unreceived.Load())
				case "describe\n":
					_, _ = fmt.Fprintf(guest, "boot %d, %d CPUs, %d MiB, %d variables\n", boots[0], c.CPUs, c.MemoryMiB, len(os.Environ()))
				default:
					_, _ = io.WriteString(guest, command)
				}
			}
		}()
	}
}

// around is what a confined probe knows of this Mac's networks.
var around *networks

// probe tries, inside a sandbox, each thing it's given as "verb argument", and says how it went.
func probe(tries []string) {
	for _, try := range tries {
		verb, arg, _ := strings.Cut(try, " ")
		fmt.Printf("%s\t%v\n", verb, attempt(verb, arg))
	}
	os.Exit(0)
}

func attempt(verb, arg string) error {
	name, _, _ := strings.Cut(verb, ":")
	switch name {
	case "read":
		_, err := os.ReadFile(arg)
		return err
	case "list":
		_, err := os.ReadDir(arg)
		return err
	case "write":
		return os.WriteFile(arg, []byte("x"), 0o600)
	case "remove":
		return os.Remove(arg)
	case "link": // a second name for a file, somewhere it may read
		from, to, _ := strings.Cut(arg, " ")
		if err := os.Link(from, to); err != nil {
			return err
		}
		_, err := os.ReadFile(to)
		return err
	case "symlink":
		return os.Symlink("/private/etc/hosts", arg)
	case "clone":
		from, to, _ := strings.Cut(arg, " ")
		return unix.Clonefile(from, to, 0)
	case "run":
		_, err := os.StartProcess(arg, []string{arg}, &os.ProcAttr{})
		return err
	case "know": // this Mac's networks, as they were listed outside
		now, err := around.list()
		if err == nil && fmt.Sprint(sorted(now)) != arg {
			err = fmt.Errorf("it knows %v, not %s", sorted(now), arg)
		}
		return err
	case "raw": // connects as Go's net package wouldn't: it changes some addresses first
		var network, address string
		var port int
		if _, err := fmt.Sscan(arg, &network, &address, &port); err != nil {
			return err
		}
		family, kind, to := unix.AF_INET, unix.SOCK_STREAM, unix.Sockaddr(nil)
		ip := netip.MustParseAddr(address)
		if to = (&unix.SockaddrInet6{Port: port, Addr: ip.As16()}); ip.Is4() {
			to = &unix.SockaddrInet4{Port: port, Addr: ip.As4()}
		} else {
			family = unix.AF_INET6
		}
		if network == "udp" {
			kind = unix.SOCK_DGRAM
		}
		fd, err := unix.Socket(family, kind, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		return unix.Connect(fd, to)
	case "hear-of-changes": // it forgets the router, and has to hear of it again
		around.mu.Lock()
		clear(around.routers)
		around.mu.Unlock()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			around.mu.Lock()
			heard, lost := len(around.routers) > 0, around.lost
			around.mu.Unlock()
			if heard || lost != nil {
				return lost
			}
		}
		return errors.New("it heard nothing")
	case "networks":
		_, err := net.InterfaceAddrs()
		return err
	case "processes":
		_, err := unix.SysctlKinfoProcSlice("kern.proc.all")
		return err
	case "environment": // another process's, with its arguments
		var pid int
		if _, err := fmt.Sscan(arg, &pid); err != nil {
			return err
		}
		_, err := unix.SysctlRaw("kern.procargs2", pid)
		return err
	case "about": // what else tells a process about another: a kind of question, whom it's about, and the rest
		var call, pid, flavor, detail uintptr
		if _, err := fmt.Sscan(arg, &call, &pid, &flavor, &detail); err != nil {
			return err
		}
		b := make([]byte, 4096)
		if _, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, call, pid, flavor, detail, uintptr(unsafe.Pointer(unsafe.SliceData(b))), uintptr(len(b))); errno != 0 { //nolint:gosec,staticcheck // as vmnet's
			return errno
		}
		return nil
	case "sockets": // what vmnet asks of its connections, and how it resets them
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		_, sent := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NWRITE)
		flags := string(binary.NativeEndian.AppendUint32(binary.NativeEndian.AppendUint32(nil, 1), 1))
		return errors.Join(vmnet.Check(), sent, unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_NP_EXTENSIONS, flags),
			unix.SetsockoptLinger(fd, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1}))
	case "listen", "connect":
		return socket(name, arg)
	case "signal":
		var pid int
		if _, err := fmt.Sscan(arg, &pid); err != nil {
			return err
		}
		return syscall.Kill(pid, 0)
	}
	return fmt.Errorf("no such verb")
}
