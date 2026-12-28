//go:build darwin

package macosvz

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/process"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// self is this test binary, which stands in for einsora and for the VM helper.
var self = sync.OnceValues(func() (string, []byte) {
	path, err := os.Executable()
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		panic(err)
	}
	program, err := os.ReadFile(path) //nolint:gosec // this test itself
	if err != nil {
		panic(err)
	}
	return path, program
})

// rig is a driver whose VMs are fake, with real supervisors, sandboxes, disks, and sockets.
type rig struct {
	t      *testing.T
	d      *Driver
	opts   Options
	helper []byte
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	runs, err := os.MkdirTemp("/tmp", "vz") // short, for the sockets' paths
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runs) })
	_, helper := self()
	r := &rig{t: t, helper: helper, opts: Options{Root: filepath.Join(dir, "state"), Runs: runs, Log: slog.New(slog.NewTextHandler(t.Output(), nil))}}
	r.open()
	t.Cleanup(func() {
		r.d.Close()
		for _, id := range r.ids() { // whatever a failed test left running
			st, _, _ := r.d.read(id)
			st.Phase = removing
			_ = r.d.powerDown(context.Background(), st)
		}
	})
	for _, how := range []string{obeys, deaf, mute, brief, broken, helpless} {
		if err := os.WriteFile(filepath.Join(r.d.opts.Root, "images", sha([]byte(how))+".raw"), []byte(how+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// open starts an agent's driver, as when the agent starts.
func (r *rig) open() {
	r.t.Helper()
	path, _ := self()
	d, err := newDriver(r.opts, path, r.helper)
	if err != nil {
		r.t.Fatal(err)
	}
	d.grace = 30 * time.Second // far more than any fake guest needs
	d.images = map[string]map[string]vmguest.Image{}
	for _, how := range []string{obeys, deaf, mute, brief, broken, helpless} {
		d.images[how] = map[string]vmguest.Image{"arm64": {SHA256: sha([]byte(how))}}
	}
	r.d = d
}

func (r *rig) ids() []uuid.UUID {
	entries, _ := os.ReadDir(filepath.Join(r.d.opts.Root, "workloads"))
	var out []uuid.UUID
	for _, e := range entries {
		if id, err := uuid.Parse(e.Name()); err == nil {
			out = append(out, id)
		}
	}
	return out
}

func desired(how string) protocol.Desired {
	return protocol.Desired{ID: uuid.New(), Mode: protocol.ModeRun, Attempt: 1, Kind: domain.KindVM, Driver: domain.DriverMacOSVZ,
		Accelerator: domain.AcceleratorCPU, VCPUs: 2, MemoryMiB: 4096, DiskGiB: 40, ImageID: "ubuntu-24.04",
		Runtime: protocol.Runtime{Ref: how}, SSHPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample me@laptop"}
}

func (r *rig) run(w protocol.Desired) {
	r.t.Helper()
	if err := r.d.Run(context.Background(), w); err != nil {
		r.t.Fatal(err)
	}
}

// up runs a VM until it's ready, and returns its state.
func (r *rig) up(w protocol.Desired) state {
	r.t.Helper()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	return r.state(w.ID)
}

// alive reports whether any of a VM's processes is.
func alive(st state) bool { return slices.ContainsFunc(st.processes(), process.Alive) }

func (r *rig) state(id uuid.UUID) state {
	r.t.Helper()
	st, known, err := r.d.read(id)
	if err != nil || !known {
		r.t.Fatalf("state of %s: %v %v", id, known, err)
	}
	return st
}

// status is the VM's current status, or false if the driver has none.
func (r *rig) status(id uuid.UUID) (protocol.Status, bool) {
	r.t.Helper()
	all, err := r.d.Statuses(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	for _, st := range all {
		if st.ID == id {
			return st, true
		}
	}
	return protocol.Status{}, false
}

// wait polls until the VM has state (and code, if given).
func (r *rig) wait(id uuid.UUID, state protocol.State, code ...protocol.Code) protocol.Status {
	r.t.Helper()
	var st protocol.Status
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		st, _ = r.status(id)
		if st.State == state && (len(code) == 0 || st.Code == code[0]) {
			return st
		}
	}
	r.t.Fatalf("status is %s %q, want %s %v; its supervisor said: %s", st.State, st.Code, state, code, r.d.lastWords(id))
	return st
}

// gone waits until every VM is removed, and checks that nothing of them is left.
func (r *rig) gone(procs ...process.Proc) {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if all, err := r.d.Statuses(context.Background()); err != nil {
			r.t.Fatal(err)
		} else if len(all) == 0 {
			break
		} else if time.Now().After(end) {
			r.t.Fatalf("still there: %+v", all)
		}
	}
	for end := time.Now().Add(5 * time.Second); len(r.ids()) != 0; time.Sleep(time.Millisecond) { // each goes just after its state does
		if time.Now().After(end) {
			r.t.Fatalf("directories left behind: %v", r.ids())
		}
	}
	if left, _ := os.ReadDir(r.d.runs); len(left) != 0 {
		r.t.Errorf("run directories left behind: %v", left)
	}
	for _, p := range procs {
		if process.Alive(p) {
			r.t.Errorf("a process of a removed VM is still running: %+v", p)
		}
	}
}

// ssh sends line to the guest, through the socket, and returns its answer.
func (r *rig) ssh(st state, line string) string {
	r.t.Helper()
	c, err := net.Dial("unix", r.d.socket(st))
	if err != nil {
		r.t.Error(err)
		return ""
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(c, line+"\n")
	in := bufio.NewReader(c)
	if version, err := in.ReadString('\n'); version != "SSH-2.0-fake\r\n" {
		r.t.Errorf("the guest's sshd said %q, %v", version, err)
	}
	answer, _ := in.ReadString('\n')
	return strings.TrimSpace(answer)
}

func TestLifecycle(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	w := desired(obeys)
	first := r.up(w)
	if st, _ := r.status(w.ID); st.Attempt != 1 || st.Access == nil || *st.Access != (protocol.Access{Socket: r.d.socket(first)}) {
		t.Errorf("status %+v: want attempt 1, and its sshd's socket without a token (ADR-0046)", st)
	}
	if got := r.ssh(first, "describe"); got != "boot 1, 2 CPUs, 4096 MiB, 0 variables" {
		t.Errorf("the guest says %q", got)
	}
	disk := filepath.Join(r.d.dir(w.ID), vmDir, diskFile)
	if info, err := os.Stat(disk); err != nil || info.Size() != 40<<30 || info.Mode().Perm() != 0o600 {
		t.Errorf("the VM's disk: %v %v; want 40 GiB, private", info, err)
	}
	if !process.Alive(first.Supervisor) || !process.Alive(first.Helper) || first.Helper == first.Supervisor {
		t.Errorf("it runs as %+v and %+v", first.Supervisor, first.Helper)
	}

	// A session ends with its VM.
	session, err := net.Dial("unix", r.d.socket(first))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	_ = session.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, session); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("a session outlived its VM")
	}
	if alive(first) {
		t.Error("a stopped VM still has processes")
	}
	if _, err := os.Lstat(r.d.socket(first)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stopped VM still has its socket: %v", err)
	}
	var end ended
	if err := vmguest.ReadJSON(filepath.Join(r.d.dir(w.ID), reportFile), &end); err != nil || !end.Clean {
		t.Errorf("it ended %+v, %v: want its guest to have shut down", end, err)
	}

	r.run(w) // the same attempt never starts again
	time.Sleep(100 * time.Millisecond)
	if st, _ := r.status(w.ID); st.State != protocol.StateStopped {
		t.Errorf("the same attempt started again: %+v", st)
	}
	w.Attempt = 2
	second := r.up(w)
	if got := r.ssh(second, "describe"); !strings.HasPrefix(got, "boot 2,") || second.Supervisor == first.Supervisor {
		t.Errorf("attempt 2 runs on the same disk, in a new supervisor: %q", got)
	}
	w.Attempt = 3
	if err := r.d.Run(context.Background(), w); err == nil {
		t.Error("an attempt started while the last one was running")
	}

	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.gone(second.processes()...)
	if err := r.d.Remove(context.Background(), w.ID); err != nil { // again is fine
		t.Fatal(err)
	}
	r.gone()
}

func TestRunRefusesWhatItCannotRun(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for name, change := range map[string]func(*protocol.Desired){
		"a notebook":        func(w *protocol.Desired) { w.Kind = domain.KindNotebook },
		"a GPU":             func(w *protocol.Desired) { w.Accelerator, w.Devices = domain.AcceleratorApple, 1 },
		"no key":            func(w *protocol.Desired) { w.SSHPublicKey = "" },
		"an image it lacks": func(w *protocol.Desired) { w.Runtime.Ref = "https://example.com/any.img" },
	} {
		w := desired(obeys)
		change(&w)
		if err := r.d.Run(context.Background(), w); agent.CodeOf(err) != protocol.CodeInvalid || err == nil {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
	if ids := r.ids(); len(ids) != 0 {
		t.Errorf("refused VMs left state: %v", ids)
	}
}

// A VM shut down from inside has stopped; one that crashed, or lost its supervisor or helper, or went
// off before it ever came up, or never started, has failed. None has anything left running.
func TestAVMThatGoesOffByItself(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		how   string
		end   func(r *rig, st state)
		state protocol.State
	}{
		"shut down from inside":  {obeys, func(r *rig, st state) { r.ssh(st, "poweroff") }, protocol.StateStopped},
		"crashed":                {obeys, func(r *rig, st state) { r.ssh(st, "crash") }, protocol.StateFailed},
		"its supervisor crashed": {obeys, func(_ *rig, st state) { _ = syscall.Kill(st.Supervisor.PID, syscall.SIGKILL) }, protocol.StateFailed},
		"its supervisor crashed, and its helper hangs": {helpless, func(_ *rig, st state) { _ = syscall.Kill(st.Supervisor.PID, syscall.SIGKILL) }, protocol.StateFailed},
		"its helper was killed":                        {obeys, func(_ *rig, st state) { _ = syscall.Kill(st.Helper.PID, syscall.SIGKILL) }, protocol.StateFailed},
		"off before it came up":                        {brief, nil, protocol.StateFailed},
		"it didn't start":                              {broken, nil, protocol.StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			w := desired(c.how)
			if c.end == nil {
				r.run(w)
			} else {
				c.end(r, r.up(w))
			}
			var code protocol.Code
			if c.state == protocol.StateFailed {
				code = protocol.CodeExited
			}
			r.wait(w.ID, c.state, code)
			if st := r.state(w.ID); alive(st) || st.Helper.PID == 0 {
				t.Errorf("its processes are still running, or it had none: %+v", st)
			}
			if err := unlocked(r.d.dir(w.ID)); err != nil {
				t.Errorf("its disk is still in use: %v", err)
			}
			if err := r.d.Remove(context.Background(), w.ID); err != nil {
				t.Fatal(err)
			}
			r.gone()
		})
	}
}

func TestADeafGuestIsTurnedOff(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.d.grace = 300 * time.Millisecond
	w := desired(deaf)
	st := r.up(w)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	if alive(st) {
		t.Error("a deaf guest is still on")
	}
	var end ended
	if err := vmguest.ReadJSON(filepath.Join(r.d.dir(w.ID), reportFile), &end); err != nil || end.Clean {
		t.Errorf("it ended %+v, %v: want it recorded as turned off by its supervisor", end, err)
	}
}

// Removing deletes the disk, so there's nothing to shut down in order. Nor is there for a guest that
// never came up.
func TestNothingToWaitFor(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	kept, never := desired(deaf), desired(mute)
	r.up(kept)
	r.run(never)
	r.wait(never.ID, protocol.StateProgressing, protocol.CodeStarting)
	at := time.Now()
	if err := errors.Join(r.d.Remove(context.Background(), kept.ID), r.d.Stop(context.Background(), never.ID)); err != nil {
		t.Fatal(err)
	}
	r.wait(never.ID, protocol.StateStopped)
	if err := r.d.Remove(context.Background(), never.ID); err != nil {
		t.Fatal(err)
	}
	r.gone()
	if took := time.Since(at); took > r.d.grace/2 {
		t.Errorf("it took %s", took)
	}
}

// Removing one that's waiting for its guest to shut down doesn't wait either.
func TestRemovingCutsAStopShort(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	w := desired(deaf)
	r.up(w)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	at := time.Now()
	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.gone()
	if took := time.Since(at); took > r.d.grace/2 {
		t.Errorf("it took %s", took)
	}
}

func TestAMissingDiskIsNeverReplaced(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	w := desired(obeys)
	r.up(w)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	disk := filepath.Join(r.d.dir(w.ID), vmDir, diskFile)
	if err := os.Remove(disk); err != nil {
		t.Fatal(err)
	}
	w.Attempt = 2
	r.run(w)
	r.wait(w.ID, protocol.StateFailed, protocol.CodeDiskMissing)
	if _, err := os.Lstat(disk); !errors.Is(err, os.ErrNotExist) {
		t.Error("a lost disk was replaced with an empty one")
	}
	lost := desired(obeys) // its whole state is gone, as after deleting the driver's directory
	lost.Attempt = 2
	r.run(lost)
	r.wait(lost.ID, protocol.StateFailed, protocol.CodeDiskMissing)
}

// A lock that's let go of is free at once, though processes that are being started have copies of every
// open file for a moment.
func TestLocksAreLetGoOf(t *testing.T) {
	dir := t.TempDir()
	disk := filepath.Join(dir, vmDir, diskFile)
	if err := errors.Join(os.Mkdir(filepath.Dir(disk), 0o700), os.WriteFile(disk, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var others sync.WaitGroup
	defer others.Wait()
	defer close(stop)
	for range 4 {
		others.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("/usr/bin/true").Run()
				}
			}
		})
	}
	vm, err := os.Open(disk)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = vm.Close() }()
	for i := range 3000 {
		if err := unlocked(dir); err != nil {
			t.Fatalf("after %d times: %v", i, err)
		}
		if err := syscall.Flock(int(vm.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { // as macOS does for a VM
			t.Fatalf("the disk, after %d times: %v", i, err)
		}
		if err := syscall.Flock(int(vm.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
	}
}

// A restarted agent finds its VMs as they are: running, stopped, being stopped, or half prepared.
func TestANewAgentCarriesOn(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	on, stopping, half := desired(obeys), desired(deaf), desired(obeys)
	before := r.up(on)
	r.up(stopping)
	if err := r.d.Stop(context.Background(), stopping.ID); err != nil {
		t.Fatal(err)
	}
	r.run(half)
	r.wait(half.ID, protocol.StateReady)
	r.d.Close()
	// As if the agent had died just after it started this one.
	started := r.state(half.ID)
	st := started
	st.Phase, st.Ready = preparing, false
	if err := r.d.write(st); err != nil {
		t.Fatal(err)
	}

	r.open()
	r.wait(on.ID, protocol.StateReady)
	if after := r.state(on.ID); !slices.Equal(after.processes(), before.processes()) || after.Run != before.Run || r.ssh(after, "describe") != "boot 1, 2 CPUs, 4096 MiB, 0 variables" {
		t.Errorf("a running VM didn't just carry on: %+v, was %+v", after, before)
	}
	r.wait(half.ID, protocol.StateReady)
	if after := r.state(half.ID); alive(started) || !alive(after) || !strings.HasPrefix(r.ssh(after, "describe"), "boot 2,") {
		t.Errorf("a VM that had just been turned on wasn't started again from the top: %+v, was %+v", after, started)
	}
	if st, _ := r.status(stopping.ID); st.State != protocol.StateProgressing {
		t.Errorf("a VM that's still stopping is %s", st.State)
	}
	if err := r.d.Remove(context.Background(), stopping.ID); err != nil {
		t.Fatal(err)
	}
	for _, w := range []protocol.Desired{on, half} {
		if err := r.d.Remove(context.Background(), w.ID); err != nil {
			t.Fatal(err)
		}
	}
	r.gone(append(started.processes(), before.processes()...)...)
}

// Many at once, each through the socket and the helper to the guest and back. The helper keeps no copy
// of a connection once its supervisor has it, or its descriptors would run out.
func TestConnections(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	st := r.up(desired(obeys))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				if got := r.ssh(st, "hello"); got != "hello" {
					t.Errorf("the guest says %q", got)
				}
			}
		})
	}
	wg.Wait()
	for end := time.Now().Add(5 * time.Second); r.ssh(st, "sent") != "0"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the helper still has copies of connections its supervisor has")
		}
	}
}

// A VM's disk never has two VMs, whatever is or isn't recorded: its helper holds a lock until it's gone,
// and so does whatever runs from the disk.
func TestADiskNeverHasTwoVMs(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	w := desired(helpless)
	st := r.up(w)
	dir := r.d.dir(w.ID)
	// Its helper's own lock, which it has before macOS locks the disk.
	f, err := os.Open(filepath.Join(dir, lockFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("the helper doesn't hold its lock: %v", err)
	}
	_ = f.Close()
	unknown := st // to an agent that knows nothing of its processes
	unknown.Supervisor, unknown.Helper = process.Proc{}, process.Proc{}
	again := unknown
	if err := r.d.boot(&again, filepath.Join(r.d.opts.Root, "images", sha([]byte(helpless))+".raw")); err == nil {
		t.Error("a VM was started twice")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := r.d.powerDown(ctx, unknown); err == nil {
		t.Error("a VM that's on was declared off")
	}
	if !on(st) {
		t.Fatal("the VM went off")
	}
	// Even once only the helper is left.
	if err := syscall.Kill(st.Supervisor.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	for process.Alive(st.Supervisor) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := unlocked(dir); err == nil {
		t.Error("the lock was free while the helper was there")
	}
	r.wait(w.ID, protocol.StateFailed, protocol.CodeExited)
	if process.Alive(st.Helper) {
		t.Error("the helper is still there")
	}

	// And once it's gone but what macOS ran the VM in isn't.
	disk, err := os.Open(filepath.Join(dir, vmDir, diskFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(unlocked(dir), syscall.Flock(int(disk.Fd()), syscall.LOCK_EX)); err != nil {
		t.Fatal(err)
	}
	if err := unlocked(dir); err == nil {
		t.Error("the lock was free while the disk was in use")
	}
	_ = disk.Close()
	// A helper that broke out of what it does could leave anything in its disk's place.
	path := filepath.Join(dir, vmDir, diskFile)
	for name, put := range map[string]func() error{
		"a pipe": func() error { return syscall.Mkfifo(path, 0o600) }, "a link": func() error { return os.Symlink("/dev/zero", path) }, "nothing": func() error { return nil },
	} {
		if err := errors.Join(os.Remove(path), put()); err != nil {
			t.Fatal(err)
		}
		if err := unlocked(dir); err != nil {
			t.Errorf("with %s for a disk: %v", name, err)
		}
		if name == "nothing" {
			_ = os.WriteFile(path, nil, 0o600)
		}
	}
}

// An agent can die at any point of starting a VM. Whatever it left ends by itself, or is ended by the
// next one, which starts the VM.
func TestAnAgentThatDiesWhileStarting(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	w := desired(obeys)
	st := r.up(w)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	r.d.Close()
	// Its helper was started, and has the lock, but no VM and no supervisor.
	held, err := lock(r.d.dir(w.ID))
	if err != nil {
		t.Fatal(err)
	}
	input, orders, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	installed, _ := filepath.Glob(filepath.Join(r.d.opts.Root, "helper", "einsora-vz-*"))
	if len(installed) != 1 {
		t.Fatal(installed)
	}
	p, err := process.Start(process.Spec{Path: sandboxExec, Args: helperArgs(installed[0], r.d.dir(w.ID), "run"), Dir: "/", Env: []string{}, Input: input,
		Stdout: filepath.Join(t.TempDir(), "out"), Stderr: filepath.Join(t.TempDir(), "err"), Files: []*os.File{held, held, held}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = held.Close(), input.Close()
	st.Phase, st.Ready, st.Supervisor, st.Helper = preparing, false, process.Proc{}, process.Proc{}
	if err := r.d.write(st); err != nil {
		t.Fatal(err)
	}
	r.open()
	r.wait(w.ID, protocol.StateProgressing)
	time.Sleep(300 * time.Millisecond)
	if st, _ := r.status(w.ID); st.State != protocol.StateProgressing || !process.Alive(p) {
		t.Errorf("status %+v with an unknown helper there (%t)", st, process.Alive(p))
	}
	_ = orders.Close() // as when the last end of its input goes
	r.wait(w.ID, protocol.StateReady)
	if got := r.ssh(r.state(w.ID), "describe"); !strings.HasPrefix(got, "boot 2,") {
		t.Errorf("the guest says %q", got)
	}
}

// A VM that can't be recorded is never turned on: an agent that died just then would leave a VM that
// nobody knows of.
func TestAVMIsRecordedFirst(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	w := desired(obeys)
	st := r.up(w)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	dir := r.d.dir(w.ID)
	held, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	record := filepath.Join(dir, "state.json")
	if err := errors.Join(os.Remove(filepath.Join(dir, reportFile)), os.Remove(record), os.MkdirAll(filepath.Join(record, "in-the-way"), 0o700)); err != nil {
		t.Fatal(err)
	}
	helper, err := install(r.helper, filepath.Join(r.d.opts.Root, "helper"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.d.start(&st, held, helper, vmguest.MAC(w.ID)); err == nil {
		t.Error("a VM was started that couldn't be recorded")
	}
	if alive(st) {
		t.Error("its processes are still there")
	}
	boots := make([]byte, 1)
	disk, err := os.Open(filepath.Join(dir, vmDir, diskFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()
	if _, err := disk.ReadAt(boots, bootsAt); err != nil || boots[0] != 1 {
		t.Errorf("the guest has booted %d times, want once: %v", boots[0], err)
	}
	if err := errors.Join(os.RemoveAll(record), r.d.write(st)); err != nil { // so that it's cleaned up
		t.Fatal(err)
	}
}

// What a supervisor writes is limited, and only the end of it is read.
func TestALongLog(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := uuid.New()
	if err := os.MkdirAll(r.d.dir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.d.dir(id), logName), []byte(strings.Repeat("noise\n", 1<<20)+"one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.d.lastWords(id); got != "one; two; three" {
		t.Errorf("last words %q", got)
	}
	if got := r.d.lastWords(uuid.New()); got != "it left no log" {
		t.Errorf("without a log: %q", got)
	}
	// One that has written all it may writes no more, and otherwise carries on.
	path := filepath.Join(t.TempDir(), "log")
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	cmd, said := exec.Command(r.d.einsora, "fill-log"), &strings.Builder{} //nolint:gosec // this test itself
	cmd.Stdout, cmd.Stderr = log, said
	if err := cmd.Run(); err != nil || said.String() != "still here\n" {
		t.Errorf("with a full log it ended: %v, %s", err, said)
	}
	if info, err := os.Stat(path); err != nil || info.Size() > 4<<20 || info.Size() < 3<<20 {
		t.Errorf("its log has %d bytes, %v; want 4 MiB at most", info.Size(), err)
	}
}

// Without its helper, einsora offers no VMs, but it still looks after the ones it has.
func TestWithoutTheHelper(t *testing.T) {
	t.Parallel()
	path, _ := self()
	r := newRig(t)
	empty, runs := filepath.Join(t.TempDir(), "state"), r.opts.Runs
	if _, err := newDriver(Options{Root: empty, Runs: runs}, path, nil); !errors.Is(err, errNoHelper) {
		t.Errorf("a build without the helper: %v", err)
	}
	if _, err := os.Lstat(empty); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it left something behind: %v", err)
	}
	if _, err := newDriver(Options{Root: empty, Runs: runs}, path, []byte("#!/bin/sh\necho no VMs here >&2\nexit 1\n")); err == nil || !strings.Contains(err.Error(), "the VM helper says") {
		t.Errorf("a Mac that can't run VMs: %v", err)
	}

	if got := r.d.Accelerators(); !slices.Equal(got, []domain.AcceleratorKind{domain.AcceleratorCPU}) {
		t.Errorf("offers %v", got)
	}
	w := desired(obeys)
	before := r.up(w)
	r.d.Close()
	r.helper = nil
	r.open()
	if got := r.d.Accelerators(); len(got) != 0 {
		t.Errorf("offers %v without a helper", got)
	}
	r.wait(w.ID, protocol.StateReady)
	if got := r.ssh(before, "hello"); got != "hello" {
		t.Errorf("the guest says %q", got)
	}
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	w.Attempt = 2
	r.run(w)
	if st := r.wait(w.ID, protocol.StateFailed); st.Code == "" {
		t.Error("it failed without a reason")
	}
	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.gone()
}

// State it can't read stops the driver from saying anything, rather than reporting the VM gone.
func TestDamagedState(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := uuid.New()
	if _, err := vmguest.PrivateDirectory(r.d.dir(id)); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"not JSON":              "{",
		"another VM's":          `{"desired":{"id":"` + uuid.NewString() + `","attempt":1},"phase":"stopped","run":"0011aabb"}`,
		"a run directory above": `{"desired":{"id":"` + id.String() + `","attempt":1},"phase":"stopped","run":"../../.."}`,
		"no phase":              `{"desired":{"id":"` + id.String() + `","attempt":1},"run":"0011aabb"}`,
	} {
		if err := os.WriteFile(filepath.Join(r.d.dir(id), "state.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := r.d.Statuses(context.Background()); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if err := os.Remove(filepath.Join(r.d.dir(id), "state.json")); err != nil {
		t.Fatal(err)
	}
}
