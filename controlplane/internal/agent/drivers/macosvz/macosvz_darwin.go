package macosvz

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/process"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmnet"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
)

// Options configure the driver.
type Options struct {
	Root string // private persistent state
	Runs string // short parent for per-VM Unix sockets; empty means ~/.einsora/run
	Log  *slog.Logger
}

// Phases of a VM's attempt, as libvirt's.
const (
	preparing = "preparing"
	running   = "running"
	stopping  = "stopping"
	stopped   = "stopped"
	removing  = "removing"
	failed    = "failed"
)

const (
	// prepareTimeout bounds a preparation, downloading the image included.
	prepareTimeout = 30 * time.Minute
	// lateStop is how much longer than its guest's grace a supervisor gets before it's stopped itself.
	lateStop = 15 * time.Second
	// offTimeout is how long macOS gets to end a VM whose processes are gone.
	offTimeout = 5 * time.Second
)

type state struct {
	Desired    protocol.Desired `json:"desired"`
	Phase      string           `json:"phase"`
	Job        string           `json:"job"` // names this attempt's preparation, so an older one can't act on it
	Run        string           `json:"run"` // its socket's directory
	Supervisor process.Proc     `json:"supervisor"`
	Helper     process.Proc     `json:"helper"`
	Disk       bool             `json:"disk"`  // its disk was made, so a missing one is lost, not new
	Ready      bool             `json:"ready"` // its sshd has answered in this attempt
	Code       protocol.Code    `json:"code,omitempty"`
}

func (st state) processes() []process.Proc { return []process.Proc{st.Supervisor, st.Helper} }

// Driver implements agent.Driver.
type Driver struct {
	opts    Options
	runs    string
	einsora string // this binary, which supervisors run
	helper  []byte // the Swift program that runs a VM
	problem error  // why no VM can start here, if none can
	client  *http.Client
	images  map[string]map[string]vmguest.Image
	grace   time.Duration
	ctx     context.Context
	cancel  context.CancelFunc

	mu     sync.Mutex
	locks  map[uuid.UUID]*sync.Mutex
	jobs   map[uuid.UUID]context.CancelFunc
	closed bool
	wg     sync.WaitGroup
	image  chan struct{} // held while a base image is made
}

// New checks that this Mac can run VMs, and prepares the driver's directory.
func New(opts Options) (*Driver, error) {
	if runtime.GOARCH != "arm64" {
		return nil, errors.New("macos-vz needs an Apple Silicon Mac")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return nil, err
	}
	return newDriver(opts, exe, builtIn())
}

// newDriver makes a driver whose supervisors run einsora, with this helper. If no VM can start here
// there's no driver, unless it has VMs: without one they'd be reported gone, and deleting them would
// leave their disks. Then it offers nothing for new VMs, and looks after the ones it has.
func newDriver(opts Options, einsora string, helper []byte) (*Driver, error) {
	// Before anything is made on disk, so a build without the helper leaves nothing behind.
	if len(helper) == 0 && !vmguest.HasVMs(opts.Root) {
		return nil, errNoHelper
	}
	root, err := vmguest.PrivateDirectory(opts.Root)
	if err != nil {
		return nil, err
	}
	opts.Root = root
	for _, sub := range []string{"workloads", "images"} {
		if _, err := vmguest.PrivateDirectory(filepath.Join(root, sub)); err != nil {
			return nil, err
		}
	}
	if opts.Runs == "" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return nil, errors.New("macos-vz needs the user's home directory, or EINSORA_AGENT_RUN_DIR, for its VMs' sockets")
		}
		opts.Runs = filepath.Join(home, ".einsora", "run")
	}
	runs, err := vmguest.PrivateDirectory(opts.Runs)
	if err != nil {
		return nil, err
	}
	if len(runs)+1+8+len("/ssh.sock") > protocol.MaxSocketPath {
		return nil, errors.New("macos-vz Unix socket paths are too long; set a shorter EINSORA_AGENT_RUN_DIR")
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	installed, problem := install(helper, filepath.Join(root, "helper"))
	if problem == nil {
		problem = check(einsora, installed, root)
	}
	if problem != nil {
		if !vmguest.HasVMs(root) {
			return nil, problem
		}
		opts.Log.Warn("no VM can start here; the ones here are still looked after", "err", problem)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Driver{opts: opts, runs: runs, einsora: einsora, helper: helper, problem: problem, client: &http.Client{}, images: vmguest.Images,
		grace: shutdownGrace, ctx: ctx, cancel: cancel, locks: map[uuid.UUID]*sync.Mutex{}, jobs: map[uuid.UUID]context.CancelFunc{},
		image: make(chan struct{}, 1)}, nil
}

func (d *Driver) Name() string { return domain.DriverMacOSVZ }

// Accelerators is only CPU: Linux guests get no GPU from the Virtualization framework (ADR-0047).
func (d *Driver) Accelerators() []domain.AcceleratorKind {
	if d.problem != nil {
		return nil
	}
	return []domain.AcceleratorKind{domain.AcceleratorCPU}
}

// Close stops this driver's own work. VMs carry on, and the next agent finds them.
func (d *Driver) Close() {
	d.mu.Lock()
	d.closed = true
	d.cancel()
	d.mu.Unlock()
	d.wg.Wait()
}

func (d *Driver) lock(id uuid.UUID) *sync.Mutex {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.locks[id] == nil {
		d.locks[id] = &sync.Mutex{}
	}
	return d.locks[id]
}

func (d *Driver) dir(id uuid.UUID) string {
	return filepath.Join(d.opts.Root, "workloads", id.String())
}
func (d *Driver) socket(st state) string { return filepath.Join(d.runs, st.Run, "ssh.sock") }

func (d *Driver) write(st state) error {
	return vmguest.WriteJSON(filepath.Join(d.dir(st.Desired.ID), "state.json"), st)
}

func (d *Driver) read(id uuid.UUID) (state, bool, error) {
	var st state
	err := vmguest.ReadJSON(filepath.Join(d.dir(id), "state.json"), &st)
	if errors.Is(err, os.ErrNotExist) {
		return state{}, false, nil
	}
	if err != nil {
		return state{}, false, err
	}
	_, bad := hex.DecodeString(st.Run)
	if st.Desired.ID != id || st.Desired.Attempt < 1 || bad != nil || (len(st.Run) != 8 && (st.Run != "" || st.Phase != removing)) {
		return state{}, false, errors.New("invalid macos-vz workload state")
	}
	return st, true, nil
}

// schedule prepares or stops a VM in the background, one job at a time each.
func (d *Driver) schedule(st state) {
	id := st.Desired.ID
	d.mu.Lock()
	if d.closed || d.jobs[id] != nil {
		d.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, prepareTimeout)
	d.jobs[id] = cancel
	d.wg.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.wg.Done()
		defer cancel()
		defer func() { d.mu.Lock(); delete(d.jobs, id); d.mu.Unlock() }()
		if st.Phase == preparing {
			d.prepare(ctx, st)
		} else {
			d.finishStop(ctx, st)
		}
	}()
}

func (d *Driver) cancelJob(id uuid.UUID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cancel := d.jobs[id]; cancel != nil {
		cancel()
	}
}

func (d *Driver) Run(_ context.Context, w protocol.Desired) error {
	if err := vmguest.Validate(w); err != nil {
		return agent.WithCode(protocol.CodeInvalid, err)
	}
	if _, ok := d.images[w.Runtime.Ref]["arm64"]; !ok {
		return agent.WithCode(protocol.CodeInvalid, fmt.Errorf("no VM image %q for arm64", w.Runtime.Ref))
	}
	lock := d.lock(w.ID)
	lock.Lock()
	defer lock.Unlock()
	previous, known, err := d.read(w.ID)
	if err != nil {
		return err
	}
	if known && previous.Desired.Attempt == w.Attempt {
		if previous.Phase == preparing {
			d.schedule(previous)
		}
		return nil // attempts are never started again without a new admission
	}
	if known && (previous.Phase == preparing || previous.Phase == running || previous.Phase == stopping || previous.Phase == removing) {
		return errors.New("the previous attempt hasn't stopped")
	}
	if _, err := vmguest.PrivateDirectory(d.dir(w.ID)); err != nil {
		return err
	}
	run := previous.Run
	if run == "" {
		if run, err = vmguest.ReserveRun(d.runs); err != nil {
			return err
		}
	}
	job, err := vmguest.RandomHex(16)
	if err != nil {
		return err
	}
	// Without state here, only a first attempt may make a disk: a later one's was here, and is lost.
	st := state{Desired: w, Phase: preparing, Job: job, Run: run, Disk: previous.Disk || !known && w.Attempt > 1}
	if err := d.write(st); err != nil {
		return err
	}
	d.schedule(st)
	return nil
}

func (d *Driver) prepare(ctx context.Context, st state) {
	id := st.Desired.ID
	base, err := "", d.problem
	if err == nil {
		base, err = d.base(ctx, d.images[st.Desired.Runtime.Ref]["arm64"])
	}
	if err == nil {
		err = d.clear(ctx, st)
	}
	lock := d.lock(id)
	lock.Lock()
	defer lock.Unlock()
	current, known, readErr := d.read(id)
	if readErr != nil || !known || current.Job != st.Job || current.Phase != preparing || d.ctx.Err() != nil {
		return // stopped, removed, or shutting down meanwhile: then the next agent carries on
	}
	if err == nil {
		err = d.boot(&current, base)
	}
	if err != nil {
		d.opts.Log.Warn("couldn't prepare a VM", "workload", id, "err", redact.Secrets(err.Error()))
		current.Phase, current.Code = stopping, agent.CodeOf(err) // whatever started is stopped
	} else {
		current.Phase = running
	}
	if err := d.write(current); err != nil {
		d.opts.Log.Error("couldn't record a VM's state", "workload", id, "err", err)
	}
}

// clear ends what's left of this attempt if an agent died as it started it. That VM was turned on a
// moment ago at most, or not yet, so it's started again from the top.
func (d *Driver) clear(ctx context.Context, st state) error {
	if !process.StopAll(st.processes(), 0) {
		return errors.New("its processes are still running")
	}
	// Ones that weren't recorded yet end by themselves, when their supervisor has waited long enough.
	return waitOff(ctx, d.dir(st.Desired.ID), startTimeout+offTimeout)
}

// waitOff waits for dir's VM to be off.
func waitOff(ctx context.Context, dir string, limit time.Duration) error {
	for end := time.Now().Add(limit); ; {
		err := unlocked(dir)
		if err == nil || time.Now().After(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// boot makes what st's VM needs and starts it. Every step can be done again, so an interrupted
// preparation starts from the top.
func (d *Driver) boot(st *state, base string) error {
	w, dir := st.Desired, d.dir(st.Desired.ID)
	held, err := lock(dir)
	if err != nil {
		return err
	}
	defer func() { _ = held.Close() }() // its helper has it by then
	vm, err := vmguest.PrivateDirectory(filepath.Join(dir, vmDir))
	if err != nil {
		return err
	}
	disk := filepath.Join(vm, diskFile)
	switch _, err := os.Lstat(disk); {
	case errors.Is(err, os.ErrNotExist) && st.Disk:
		return agent.WithCode(protocol.CodeDiskMissing, errors.New("the VM's disk is missing"))
	case errors.Is(err, os.ErrNotExist):
		if err := d.clone(base, filepath.Join(dir, diskFile+".part"), disk, w.DiskGiB); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	st.Disk = true
	if err := d.write(*st); err != nil {
		return err
	}
	mac := vmguest.MAC(w.ID)
	if err := seed(filepath.Join(dir, seedFile), w, mac); err != nil {
		return err
	}
	for _, name := range []string{reportFile, logName} { // the last attempt's
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	helper, err := install(d.helper, filepath.Join(d.opts.Root, "helper")) // it's there, unless something damaged it since
	if err != nil {
		return err
	}
	return d.start(st, held, helper, mac)
}

// seed makes the VM's cloud-init disk.
func seed(path string, w protocol.Desired, mac string) error {
	user, err := vmguest.CloudConfig(w.SSHPublicKey)
	if err != nil {
		return err
	}
	meta, err := vmguest.MetaData(w.ID)
	if err != nil {
		return err
	}
	network, err := vmguest.NetworkConfig(mac, netip.PrefixFrom(vmnet.Guest, vmnet.Subnet.Bits()), vmnet.Gateway)
	if err != nil {
		return err
	}
	iso, err := vmguest.SeedISO([]vmguest.SeedFile{{Name: "meta-data", Data: []byte(meta)}, {Name: "user-data", Data: []byte(user)},
		{Name: "network-config", Data: []byte(network)}}, time.Now())
	if err != nil {
		return err
	}
	return os.WriteFile(path, iso, 0o600)
}

func (d *Driver) Stop(_ context.Context, id uuid.UUID) error   { return d.requestStop(id, false) }
func (d *Driver) Remove(_ context.Context, id uuid.UUID) error { return d.requestStop(id, true) }

func (d *Driver) requestStop(id uuid.UUID, remove bool) error {
	lock := d.lock(id)
	lock.Lock()
	defer lock.Unlock()
	st, known, err := d.read(id)
	if err != nil {
		return err
	}
	switch {
	case !known && !remove:
		return nil
	case !known:
		// Recorded first, so a removal that fails halfway is seen and tried again.
		if _, err := vmguest.PrivateDirectory(d.dir(id)); err != nil {
			return err
		}
		st = state{Desired: protocol.Desired{ID: id, Attempt: 1, Kind: domain.KindVM}}
	case st.Phase == removing:
		d.schedule(st)
		return nil
	case !remove && (st.Phase == stopped || st.Phase == stopping):
		if st.Phase == stopping {
			d.schedule(st)
		}
		return nil
	}
	st.Phase, st.Code = stopping, ""
	if remove {
		st.Phase = removing
	}
	if err := d.write(st); err != nil {
		return err
	}
	d.cancelJob(id) // a preparation, or a stop that waits for a guest that's being removed now
	d.schedule(st)
	return nil
}

// finishStop turns a VM off and cleans up after it. The wait for a guest to shut down holds no lock,
// so the machine keeps reporting meanwhile.
func (d *Driver) finishStop(ctx context.Context, st state) {
	id := st.Desired.ID
	if err := d.powerDown(ctx, st); err != nil {
		if d.ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			d.opts.Log.Warn("couldn't stop a VM; trying again", "workload", id, "err", err)
		}
		return
	}
	lock := d.lock(id)
	lock.Lock()
	defer lock.Unlock()
	current, known, err := d.read(id)
	if err != nil || !known || current.Job != st.Job || current.Phase != st.Phase {
		return
	}
	if err := d.cleanUp(current); err != nil {
		d.opts.Log.Warn("couldn't clean up after a VM; trying again", "workload", id, "err", redact.Secrets(err.Error()))
	}
}

// powerDown ends a VM: its supervisor asks the guest to shut down, and turns it off if it doesn't. A
// VM that's being removed, or whose guest never came up, has nothing to shut down in order.
func (d *Driver) powerDown(ctx context.Context, st state) error {
	if st.Phase != removing && st.Ready {
		process.Terminate(st.Supervisor)
		for deadline := time.Now().Add(d.grace + lateStop); process.Alive(st.Supervisor) && time.Now().Before(deadline); {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	if !process.StopAll(st.processes(), 0) { // the helper goes with its supervisor, unless it hangs
		return errors.New("its processes are still running")
	}
	return waitOff(ctx, d.dir(st.Desired.ID), offTimeout) // the last word: whoever has the disk holds its lock
}

func (d *Driver) cleanUp(st state) error {
	id := st.Desired.ID
	if st.Run != "" {
		if err := os.Remove(d.socket(st)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if st.Phase != removing {
		st.Phase = stopped
		if st.Code != "" {
			st.Phase = failed
		}
		return d.write(st)
	}
	if st.Run != "" {
		if err := os.RemoveAll(filepath.Join(d.runs, st.Run)); err != nil {
			return err
		}
	}
	// Its state last: until that's gone, removing it is tried again.
	entries, err := os.ReadDir(d.dir(id))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != "state.json" {
			if err := os.RemoveAll(filepath.Join(d.dir(id), e.Name())); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(d.dir(id))
}

func (d *Driver) Statuses(ctx context.Context) ([]protocol.Status, error) {
	entries, err := os.ReadDir(filepath.Join(d.opts.Root, "workloads"))
	if err != nil {
		return nil, err
	}
	var out []protocol.Status
	for _, entry := range entries {
		id, err := uuid.Parse(entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}
		st, known, err := d.status(ctx, id)
		if err != nil {
			return nil, err
		}
		if known {
			out = append(out, st)
		}
	}
	return out, nil
}

func (d *Driver) status(ctx context.Context, id uuid.UUID) (protocol.Status, bool, error) {
	st, known, err := d.read(id) // files are replaced whole, so it can always be read
	if err != nil || !known {
		return protocol.Status{}, false, err
	}
	s := protocol.Status{ID: id, Attempt: st.Desired.Attempt, State: protocol.StateProgressing}
	lock := d.lock(id)
	if st.Phase == preparing || st.Phase == stopping || st.Phase == removing {
		// It may be being started or cleaned up right now, which mustn't hold up everything else
		// the machine has to report.
		if !lock.TryLock() {
			return s, true, nil
		}
	} else {
		lock.Lock()
	}
	defer lock.Unlock()
	if st, known, err = d.read(id); err != nil || !known {
		return protocol.Status{}, false, err
	}
	s.Attempt = st.Desired.Attempt
	switch st.Phase {
	case preparing:
		s.Code = protocol.CodeVMImage
		if st.Disk {
			s.Code = protocol.CodeStarting
		}
		d.schedule(st)
	case stopping, removing:
		d.schedule(st)
	case stopped:
		s.State = protocol.StateStopped
	case failed:
		s.State, s.Code = protocol.StateFailed, st.Code
	case running:
		if !on(st) {
			// It's off, and nobody asked for that here. A guest that had come up and was shut down
			// has stopped by itself; anything else is a failure.
			var end ended
			if err := vmguest.ReadJSON(filepath.Join(d.dir(id), reportFile), &end); err != nil || !end.Clean || !st.Ready {
				st.Code = protocol.CodeExited
				d.opts.Log.Warn("a VM ended by itself", "workload", id, "why", d.lastWords(id))
			}
			st.Phase = stopping
			if err := d.write(st); err != nil {
				return s, false, err
			}
			d.schedule(st)
			break
		}
		if !st.Ready {
			s.Code = protocol.CodeStarting
			if !vmguest.AnswersSSH(ctx, func(ctx context.Context) (vmguest.Conn, error) { return dialSocket(ctx, d.socket(st)) }) {
				break
			}
			st.Ready = true
			if err := d.write(st); err != nil {
				return s, false, err
			}
		}
		s.State, s.Code, s.Access = protocol.StateReady, "", &protocol.Access{Socket: d.socket(st)}
	default:
		return s, false, errors.New("unknown macos-vz workload phase")
	}
	return s, true, nil
}

// on reports whether a VM's processes are both there. Neither lasts without the other, so if one is gone
// the other gets a moment to go too, and to say how the VM ended.
func on(st state) bool {
	if process.Alive(st.Supervisor) && process.Alive(st.Helper) {
		return true
	}
	for end := time.Now().Add(time.Second); (process.Alive(st.Supervisor) || process.Alive(st.Helper)) && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func dialSocket(ctx context.Context, path string) (vmguest.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return c.(*net.UnixConn), nil
}

// lastWords is the end of the log of a VM's processes, which says why it ended. A guest that broke its
// supervisor could write there, so it's for this Mac's owner and never for a workload's timeline.
func (d *Driver) lastWords(id uuid.UUID) string {
	f, err := os.Open(filepath.Join(d.dir(id), logName))
	if err != nil {
		return "it left no log"
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "it left no log"
	}
	raw := make([]byte, min(info.Size(), 4096))
	size, _ := f.ReadAt(raw, info.Size()-int64(len(raw)))
	lines := strings.Split(strings.TrimSpace(string(raw[:size])), "\n")
	return redact.Secrets(strings.Join(lines[max(0, len(lines)-3):], "; "))
}
