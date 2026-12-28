package macosvz

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/process"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

const sandboxExec = "/usr/bin/sandbox-exec"

//go:embed helper.sb
var helperSandbox string

// A VM's directory has what only the agent writes, and the VM's own files in a directory of their own.
const (
	seedFile   = "seed.iso"
	reportFile = "ended.json" // how the VM ended, which its supervisor writes to the open file it's given
	lockFile   = "vm.lock"    // held by the helper, and by the agent as it starts one
	logName    = "supervisor.log"

	vmDir         = "vm"
	diskFile      = "disk.raw"
	variablesFile = "efi.vars"
)

// helperArgs has sandbox-exec run the helper in its sandbox. Paths are the profile's parameters, so none
// can be read as part of it.
func helperArgs(helper, dir, command string, args ...string) []string {
	return append([]string{"-D", "HELPER=" + helper, "-D", "SEED=" + filepath.Join(dir, seedFile), "-D", "VM=" + filepath.Join(dir, vmDir),
		"-p", helperSandbox, helper, command}, args...)
}

// start starts a VM's supervisor and its helper, which it then gives the VM. Both are recorded before
// that: an agent that dies meanwhile leaves two processes without a VM, which soon end by themselves,
// or a VM that the next agent knows of. What they share is made here and given to them open:
//
//   - the guest's network, a pair of sockets with one Ethernet frame in each datagram
//   - the supervisor's requests for connections to the guest, another pair
//   - the helper's input, on which the supervisor asks for the guest to shut down, and whose end turns
//     the VM off, so that it never outlives its supervisor; and its output
//   - for the supervisor alone, the socket the guest's sshd is served on, and where to report how the VM
//     ended; and for the helper, the VM's lock, which is held until it's gone
func (d *Driver) start(st *state, held *os.File, helper, mac string) (err error) {
	id, dir := st.Desired.ID, d.dir(st.Desired.ID)
	var open []*os.File // here, until both have them
	defer func() {
		for _, f := range open {
			_ = f.Close()
		}
	}()
	keep := func(a, b *os.File, err error) (*os.File, *os.File, error) {
		if err == nil {
			open = append(open, a, b)
		}
		return a, b, err
	}
	frames, theirFrames, err := keep(socketPair(frameBuffer))
	if err != nil {
		return err
	}
	requests, theirRequests, err := keep(socketPair(64 << 10))
	if err != nil {
		return err
	}
	input, orders, err := keep(os.Pipe())
	if err != nil {
		return err
	}
	said, output, err := keep(os.Pipe())
	if err != nil {
		return err
	}
	sshd, report, err := keep(d.outputs(st))
	if err != nil {
		return err
	}
	for _, f := range []*os.File{input, output} { // Swift's standard library waits for nothing
		if err := unix.SetNonblock(int(f.Fd()), false); err != nil {
			return err
		}
	}

	clusters, err := unix.SysctlUint32("kern.ipc.nmbclusters")
	if err != nil {
		return fmt.Errorf("this Mac's network memory: %w", err)
	}
	log := filepath.Join(dir, logName)
	defer func() {
		if err != nil {
			process.StopAll([]process.Proc{st.Supervisor, st.Helper}, 0)
		}
	}()
	st.Helper, err = process.Start(process.Spec{Path: sandboxExec, Args: helperArgs(helper, dir, "run", id.String()), Dir: "/", Env: []string{},
		Input: input, Output: output, Stderr: log, Files: []*os.File{theirFrames, theirRequests, held}})
	if err != nil {
		return err
	}
	may := strconv.FormatInt(share(int64(clusters)*2048, st.Desired.VCPUs, runtime.NumCPU()), 10)
	st.Supervisor, err = process.Start(process.Spec{Path: d.einsora, Args: []string{Command, id.String(), mac, d.grace.String(), may}, Dir: "/", Env: []string{},
		Stdout: log, Stderr: log, Files: []*os.File{frames, requests, orders, said, sshd, report}})
	if err != nil {
		return err
	}
	if err := d.write(*st); err != nil {
		return err
	}
	vm := filepath.Join(dir, vmDir)
	line, err := json.Marshal(map[string]any{"cpus": st.Desired.VCPUs, "memoryMiB": st.Desired.MemoryMiB, "mac": mac,
		"seed": filepath.Join(dir, seedFile), "disk": filepath.Join(vm, diskFile), "variables": filepath.Join(vm, variablesFile)})
	if err != nil {
		return err
	}
	if _, err := orders.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("give the VM helper its VM: %w", err)
	}
	return nil
}

// share is how much of this Mac's network memory, which all programs share, one VM's connections may take
// up. All VMs together get half, each by its CPUs: placement gives them no more CPUs than the Mac has.
func share(memory int64, vcpus, cpus int) int64 {
	return memory / 2 * int64(min(vcpus, cpus)) / int64(cpus)
}

// outputs are the socket a VM's sshd is served on, and the file its supervisor reports to.
func (d *Driver) outputs(st *state) (sshd, report *os.File, err error) {
	ln, err := vmguest.ListenSSH(d.socket(*st))
	if err != nil {
		return nil, nil, err
	}
	ln.SetUnlinkOnClose(false)
	defer func() { _ = ln.Close() }()
	if sshd, err = ln.File(); err != nil { // a copy, which goes on listening
		return nil, nil, err
	}
	report, err = os.OpenFile(filepath.Join(d.dir(st.Desired.ID), reportFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = sshd.Close()
	}
	return sshd, report, err
}

// socketPair makes a pair of connected datagram sockets.
func socketPair(buffer int) (*os.File, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(fds[0])
		unix.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("socket pair: %w", err)
	}
	a, b := os.NewFile(uintptr(fds[0]), "socket"), os.NewFile(uintptr(fds[1]), "socket")
	for _, fd := range fds {
		err = errors.Join(err, unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, buffer), unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, buffer))
	}
	if err != nil {
		_, _ = a.Close(), b.Close()
		return nil, nil, fmt.Errorf("socket pair: %w", err)
	}
	return a, b, nil
}

// lock takes the lock on dir's VM, or says that the VM may be on: its helper holds the lock until it's
// gone, and the process that macOS runs the VM in holds one on its disk.
func lock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600) //nolint:gosec // the agent's private directory
	if err != nil {
		return nil, err
	}
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		err = diskFree(filepath.Join(dir, vmDir, diskFile))
	}
	if err != nil {
		_ = release(f)
		return nil, fmt.Errorf("the VM is still on: %w", err)
	}
	return f, nil
}

// release lets go of a lock. Closing the file isn't enough: a process that's being started meanwhile has
// a copy of it for a moment, which would keep the lock.
func release(f *os.File) error {
	return errors.Join(unix.Flock(int(f.Fd()), unix.LOCK_UN), f.Close())
}

// diskFree reports whether anything has a VM's disk locked. Whatever else is there in its place, such as
// something its helper left, no VM runs from it.
func diskFree(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil //nolint:nilerr // there's no disk
	}
	defer func() { _, _ = unix.Flock(fd, unix.LOCK_UN), unix.Close(fd) }() // see release
	if err := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return err
	}
	return nil
}

// unlocked checks that dir's VM is off, whatever is or isn't recorded.
func unlocked(dir string) error {
	f, err := lock(dir)
	if err != nil {
		return err
	}
	return release(f)
}
