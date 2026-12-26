// Package libvirt runs VMs on Linux machines with KVM (ADR-0045), through the system libvirt daemon.
// Each VM has its own disk, network, and filter: it reaches the internet, and nothing on its
// machine or the network around it. Its sshd is served over vsock and joined to a private Unix
// socket here, so no port opens anywhere.
package libvirt

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
)

type Options struct {
	Root   string // private persistent state
	Runs   string // short parent for per-VM Unix sockets; empty means Root/run
	Socket string // libvirt's local socket; empty means /run/libvirt/libvirt-sock
	Log    *slog.Logger
}

// Phases of a VM's attempt, as docker's.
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
	// shutdownGrace is how long a guest gets to shut down before it's turned off. It's asked again
	// every shutdownRepeat, since one that's still booting ignores the first request.
	shutdownGrace  = time.Minute
	shutdownRepeat = 10 * time.Second
	// probeTimeout bounds asking a booting guest whether its sshd answers yet.
	probeTimeout = 500 * time.Millisecond
	// stepTimeout bounds what's done holding a VM's lock: starting it, once its image is here, and
	// cleaning up after it.
	stepTimeout = time.Minute
	// newDiskFree is what the pool must have free for a new disk, and resumeFree for a VM that was
	// paused because the disk was full.
	newDiskFree = 5 << 30
	resumeFree  = 1 << 30
)

type state struct {
	Desired protocol.Desired `json:"desired"`
	Phase   string           `json:"phase"`
	Job     string           `json:"job"`    // names this attempt's preparation, so an older one can't act on it
	Run     string           `json:"run"`    // its socket's directory
	Subnet  netip.Prefix     `json:"subnet"` // its network's /30
	Disk    bool             `json:"disk"`   // its disk was made, so a missing one is lost, not new
	Ready   bool             `json:"ready"`  // its sshd has answered in this attempt
	Code    protocol.Code    `json:"code,omitempty"`
}

type Driver struct {
	opts      Options
	hv        hypervisor
	instance  string
	runs      string
	arch      string
	client    *http.Client
	images    map[string]map[string]image
	dialGuest func(ctx context.Context, cid uint32) (guestConn, error)
	addresses func() ([]netip.Prefix, error) // this machine's own, with their networks
	grace     time.Duration
	ctx       context.Context
	cancel    context.CancelFunc

	mu      sync.Mutex
	locks   map[uuid.UUID]*sync.Mutex
	jobs    map[uuid.UUID]context.CancelFunc
	bridges map[uuid.UUID]*bridge
	closed  bool
	wg      sync.WaitGroup
	alloc   sync.Mutex    // choosing subnets
	image   chan struct{} // held while a base image is fetched
	guardMu sync.Mutex
	guarded string                 // the filter libvirt has
	problem atomic.Pointer[string] // why libvirt can't run VMs now, if it can't
}

// New connects to this machine's libvirt, and refuses one that can't use KVM.
func New(opts Options) (*Driver, error) {
	if runtime.GOOS != "linux" { // KVM is Linux's
		return nil, errors.New("the libvirt driver runs on Linux hosts only")
	}
	if opts.Socket == "" {
		opts.Socket = "/run/libvirt/libvirt-sock"
	}
	if !filepath.IsAbs(opts.Socket) {
		return nil, errors.New("EINSORA_LIBVIRT_SOCKET must be an absolute local Unix socket path")
	}
	c := &conn{socket: opts.Socket}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d, err := newDriver(opts, c, runtime.GOARCH, c.check(ctx))
	if err != nil {
		c.close()
		return nil, err
	}
	return d, nil
}

// newDriver makes a driver on hv, which unusable says is no good, if it isn't nil. Then there's no
// driver, unless it has VMs here: without one they'd be reported gone, and deleting them would seem
// to work while they ran on. With one they're reported as unchecked until libvirt is back, and it
// offers nothing for new VMs until libvirt passes the check.
func newDriver(opts Options, hv hypervisor, arch string, unusable error) (*Driver, error) {
	if unusable != nil && !hasVMs(opts.Root) {
		return nil, unusable
	}
	root, err := privateDirectory(opts.Root)
	if err != nil {
		return nil, err
	}
	opts.Root = root
	for _, sub := range []string{"workloads", "images"} {
		if _, err := privateDirectory(filepath.Join(root, sub)); err != nil {
			return nil, err
		}
	}
	runs := opts.Runs
	if runs == "" {
		runs = filepath.Join(root, "run")
	}
	if runs, err = privateDirectory(runs); err != nil {
		return nil, err
	}
	if len(runs)+1+8+len("/ssh.sock") > protocol.MaxSocketPath {
		return nil, fmt.Errorf("libvirt Unix socket paths are too long; set a shorter EINSORA_AGENT_RUN_DIR")
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	instance := sha256.Sum256([]byte(root))
	ctx, cancel := context.WithCancel(context.Background())
	d := &Driver{opts: opts, hv: hv, instance: hex.EncodeToString(instance[:8]), runs: runs, arch: arch,
		client: &http.Client{}, images: images, dialGuest: dialVsock, addresses: machineAddresses, grace: shutdownGrace,
		ctx: ctx, cancel: cancel, locks: map[uuid.UUID]*sync.Mutex{}, jobs: map[uuid.UUID]context.CancelFunc{},
		bridges: map[uuid.UUID]*bridge{}, image: make(chan struct{}, 1)}
	d.judge(unusable)
	return d, nil
}

// judge records whether libvirt can run VMs now: err is why not. It logs when that changes.
func (d *Driver) judge(err error) {
	var now *string
	if err != nil {
		text := redact.Secrets(err.Error())
		now = &text
	}
	was := d.problem.Swap(now)
	switch {
	case now != nil && (was == nil || *was != *now):
		d.opts.Log.Warn("can't use libvirt: no VM starts here, and those here may not be checked, stopped, or removed, until it works again", "err", *now)
	case now == nil && was != nil:
		d.opts.Log.Info("libvirt works again")
	}
}

// hasVMs reports whether a driver with this state directory has any workloads.
func hasVMs(root string) bool {
	entries, err := os.ReadDir(filepath.Join(root, "workloads"))
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return uuid.Validate(e.Name()) == nil })
}

// assess decides whether libvirt can run VMs, given the error, if any, of listing them. One that
// answers but couldn't run them before is checked again.
func (d *Driver) assess(ctx context.Context, err error) {
	if err == nil {
		if d.problem.Load() == nil {
			return
		}
		if err = d.hv.check(ctx); errors.Is(ctx.Err(), context.Canceled) { // nobody's asking any more
			return
		}
	}
	d.judge(err)
}

func (d *Driver) Name() string { return domain.DriverLibvirt }

// Accelerators is only CPU until GPUs can be passed through (ADR-0045), and nothing while libvirt
// can't run VMs, so none are placed here meanwhile.
func (d *Driver) Accelerators() []domain.AcceleratorKind {
	if d.problem.Load() != nil {
		return nil
	}
	return []domain.AcceleratorKind{domain.AcceleratorCPU}
}

// Close stops this driver's own work. VMs carry on, and the next agent finds them.
func (d *Driver) Close() {
	d.mu.Lock()
	d.closed = true
	d.cancel()
	bridges := d.bridges
	d.bridges = map[uuid.UUID]*bridge{}
	d.mu.Unlock()
	for _, b := range bridges {
		b.close()
	}
	d.wg.Wait()
	d.hv.close()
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
	return writeJSON(filepath.Join(d.dir(st.Desired.ID), "state.json"), st)
}

func (d *Driver) read(id uuid.UUID) (state, bool, error) {
	var st state
	err := readJSON(filepath.Join(d.dir(id), "state.json"), &st)
	if errors.Is(err, os.ErrNotExist) {
		return state{}, false, nil
	}
	if err != nil {
		return state{}, false, err
	}
	_, bad := hex.DecodeString(st.Run)
	if st.Desired.ID != id || st.Desired.Attempt < 1 || bad != nil || (len(st.Run) != 8 && (st.Run != "" || st.Phase != removing)) {
		return state{}, false, fmt.Errorf("invalid libvirt workload state")
	}
	return st, true, nil
}

// states reads every VM's state, without waiting for one that's being started: files are replaced
// whole, so they can always be read.
func (d *Driver) states() ([]state, error) {
	entries, err := os.ReadDir(filepath.Join(d.opts.Root, "workloads"))
	if err != nil {
		return nil, err
	}
	var out []state
	for _, entry := range entries {
		id, err := uuid.Parse(entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}
		st, known, err := d.read(id)
		if err != nil {
			return nil, err
		}
		if known {
			out = append(out, st)
		}
	}
	return out, nil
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
	if err := validateDesired(w); err != nil {
		return agent.WithCode(protocol.CodeInvalid, err)
	}
	if _, ok := d.images[w.Runtime.Ref][d.arch]; !ok {
		return agent.WithCode(protocol.CodeInvalid, fmt.Errorf("no VM image %q for %s", w.Runtime.Ref, d.arch))
	}
	d.alloc.Lock()
	defer d.alloc.Unlock()
	all, err := d.states()
	if err != nil {
		return err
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
	if known && activePhase(previous.Phase) {
		return fmt.Errorf("the previous attempt hasn't stopped")
	}
	if _, err := privateDirectory(d.dir(w.ID)); err != nil {
		return err
	}
	run := previous.Run
	if run == "" {
		if run, err = reserveRun(d.runs); err != nil {
			return err
		}
	}
	job, err := randomHex(16)
	if err != nil {
		return err
	}
	// Without state here, only a first attempt may make a disk: a later one's was here, and is lost
	// if libvirt doesn't have it. So this is recorded before anything else that can fail.
	st := state{Desired: w, Phase: failed, Code: protocol.CodeDriverProblem, Job: job, Run: run, Disk: previous.Disk || !known && w.Attempt > 1}
	if err := d.write(st); err != nil {
		return err
	}
	if st.Subnet, err = d.freeSubnet(all, w.ID); err != nil {
		return err
	}
	st.Phase, st.Code = preparing, ""
	if err := d.write(st); err != nil {
		return err
	}
	d.schedule(st)
	return nil
}

func activePhase(phase string) bool {
	return phase == preparing || phase == running || phase == stopping || phase == removing
}

// subnetPools are where VMs' /30s come from, in order: private ranges homes and offices rarely use.
var subnetPools = []netip.Prefix{
	netip.MustParsePrefix("10.213.0.0/16"),
	netip.MustParsePrefix("172.29.0.0/16"),
	netip.MustParsePrefix("192.168.213.0/24"),
}

// freeSubnet picks a /30 that no other VM here has, and that isn't on a network this machine is
// connected to, whose addresses it would hide.
func (d *Driver) freeSubnet(all []state, id uuid.UUID) (netip.Prefix, error) {
	taken, err := d.addresses()
	if err != nil {
		return netip.Prefix{}, err
	}
	for _, st := range all {
		if st.Desired.ID != id && st.Subnet.IsValid() {
			taken = append(taken, st.Subnet)
		}
	}
	for _, pool := range subnetPools {
		for subnet := netip.PrefixFrom(pool.Addr(), 30); pool.Contains(subnet.Addr()); {
			if !slices.ContainsFunc(taken, subnet.Overlaps) {
				return subnet, nil
			}
			next := subnet.Addr()
			for range 4 {
				next = next.Next()
			}
			subnet = netip.PrefixFrom(next, 30)
		}
	}
	return netip.Prefix{}, fmt.Errorf("no free network for another VM")
}

// machineAddresses are this machine's own addresses, each with the network it's on, and its gateways,
// which may be on none of them, as on many rented servers.
func machineAddresses() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("list this machine's addresses: %w", err)
	}
	var out []netip.Prefix
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() {
			out = append(out, p.Masked(), netip.PrefixFrom(p.Addr(), 32))
		}
	}
	routes, err := os.ReadFile("/proc/net/route")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list this machine's routes: %w", err)
	}
	return append(out, gateways(string(routes))...), nil
}

// gateways are the routers in Linux's /proc/net/route: its third column, in hexadecimal, with the
// bytes in this machine's order, which is little-endian wherever the driver runs.
func gateways(routes string) []netip.Prefix {
	var out []netip.Prefix
	for line := range strings.Lines(routes) {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		n, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || n == 0 { // the header, or a network this machine is on
			continue
		}
		var a [4]byte
		binary.LittleEndian.PutUint32(a[:], uint32(n))
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(a), 32))
	}
	return out
}

// guard gives libvirt the filter every guest's interface uses, again whenever the networks this
// machine is on change. libvirt applies a new version to running VMs at once.
func (d *Driver) guard(ctx context.Context) error {
	prefixes, err := d.addresses()
	if err != nil {
		return err
	}
	name := filterName(d.instance)
	text := filterXML(name, uuid.NewSHA1(uuid.NameSpaceURL, []byte(metadataNS+"/"+name)), publicNetworks(prefixes))
	d.guardMu.Lock()
	defer d.guardMu.Unlock()
	if text == d.guarded {
		return nil
	}
	if err := d.hv.defineFilter(ctx, text); err != nil {
		return fmt.Errorf("define the network filter: %w", err)
	}
	d.guarded = text
	return nil
}

// base returns the path of the volume holding img, fetching and uploading it if needed. An upload
// that was cut short leaves a volume without its marker, which nothing uses: disks are only made
// once the marker is there. It's made again.
func (d *Driver) base(ctx context.Context, img image) (string, error) {
	select { // one at a time: several VMs usually want the same image
	case d.image <- struct{}{}:
		defer func() { <-d.image }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := d.hv.preparePool(ctx); err != nil {
		return "", err
	}
	name := prefix(d.instance) + "base-" + img.SHA256[:16]
	marker, volume := name+".complete", name+".qcow2"
	_, err := d.hv.volume(ctx, marker)
	if err == nil {
		path, err := d.hv.volume(ctx, volume)
		if err == nil || !errors.Is(err, errNotFound) {
			return path, err
		}
		err = d.hv.removeVolume(ctx, marker) // its image was deleted by hand
		if err != nil {
			return "", err
		}
	} else if !errors.Is(err, errNotFound) {
		return "", err
	}
	if err := d.hv.removeVolume(ctx, volume); err != nil {
		return "", err
	}
	d.opts.Log.Info("getting a VM image; this happens once", "url", img.URL)
	file, err := fetchImage(ctx, d.client, img, filepath.Join(d.opts.Root, "images"))
	if err != nil {
		return "", agent.WithCode(protocol.CodeImage, err)
	}
	f, err := os.Open(file) //nolint:gosec // the image just checked, in the driver's private directory
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	path, err := d.hv.createVolume(ctx, volume, rawVolumeXML(volume, info.Size()))
	if err != nil {
		return "", err
	}
	if err := d.hv.upload(ctx, volume, contextReader{ctx, f}, info.Size()); err != nil {
		return "", err
	}
	if _, err := d.hv.createVolume(ctx, marker, rawVolumeXML(marker, 0)); err != nil {
		return "", err
	}
	if err := os.Remove(file); err != nil {
		d.opts.Log.Warn("couldn't remove a downloaded VM image", "err", err)
	}
	return path, nil
}

func (d *Driver) prepare(ctx context.Context, st state) {
	if d.problem.Load() != nil {
		return // it waits until libvirt can run it: the next status tries again
	}
	id := st.Desired.ID
	base, err := d.base(ctx, d.images[st.Desired.Runtime.Ref][d.arch])
	lock := d.lock(id)
	lock.Lock()
	defer lock.Unlock()
	current, known, readErr := d.read(id)
	if readErr != nil || !known || current.Job != st.Job || current.Phase != preparing || ctx.Err() != nil && d.ctx.Err() != nil {
		return // stopped, removed, or shutting down meanwhile
	}
	if err == nil {
		bootCtx, cancel := context.WithTimeout(ctx, stepTimeout)
		err = d.boot(bootCtx, &current, base)
		cancel()
	}
	if err != nil {
		if d.ctx.Err() != nil || errors.Is(err, errAway) {
			return // carried on by the next agent, or once libvirt is back: the next status tries again
		}
		d.opts.Log.Warn("couldn't prepare a VM", "workload", id, "err", redact.Secrets(err.Error()))
		current.Phase, current.Code = stopping, agent.CodeOf(err) // whatever started is turned off
	} else {
		current.Phase = running
	}
	if err := d.write(current); err != nil {
		d.opts.Log.Error("couldn't record a VM's state", "workload", id, "err", err)
	}
}

// boot makes what st's VM needs and starts it. Every step can be done again, so an interrupted
// preparation starts from the top; a VM this attempt already started is left running.
func (d *Driver) boot(ctx context.Context, st *state, base string) error {
	w := st.Desired
	n := namesFor(d.instance, w.ID)
	switch info, err := d.hv.domain(ctx, w.ID); {
	case err == nil && info.power != powerOff && info.attempt == w.Attempt:
		return nil
	case err == nil && info.power != powerOff:
		return fmt.Errorf("another attempt of this VM is still running")
	case err != nil && !errors.Is(err, errNotFound):
		return err
	}
	disk, err := d.hv.volume(ctx, n.disk)
	switch {
	case errors.Is(err, errNotFound) && st.Disk:
		return agent.WithCode(protocol.CodeDiskMissing, fmt.Errorf("the VM's disk %s is missing", n.disk))
	case errors.Is(err, errNotFound):
		free, err := d.hv.poolFree(ctx)
		if err != nil {
			return err
		}
		if free < newDiskFree {
			return agent.WithCode(protocol.CodeDiskFull, fmt.Errorf("the storage pool has only %d MiB free", free>>20))
		}
		if disk, err = d.hv.createVolume(ctx, n.disk, diskXML(n.disk, w.DiskGiB, base)); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	st.Disk = true
	if err := d.write(*st); err != nil {
		return err
	}
	seed, err := d.seed(ctx, n.seed, w)
	if err != nil {
		return err
	}
	if err := d.guard(ctx); err != nil {
		return err
	}
	mac := macFor(w.ID)
	if err := d.hv.startNetwork(ctx, n.network, networkXML(n.network, "ein"+st.Run, mac, w.ID, st.Subnet)); err != nil {
		return err
	}
	gateway, guest := hosts(st.Subnet)
	return d.hv.startDomain(ctx, domainXML(domainSpec{Names: n, Instance: d.instance, W: w, Arch: d.arch, DiskPath: disk, SeedPath: seed,
		MAC: mac, Guest: guest, Gateway: gateway, FilterName: filterName(d.instance)}))
}

// seed makes the VM's cloud-init disk.
func (d *Driver) seed(ctx context.Context, name string, w protocol.Desired) (string, error) {
	user, err := cloudConfig(w.SSHPublicKey)
	if err != nil {
		return "", err
	}
	meta, err := metaData(w.ID)
	if err != nil {
		return "", err
	}
	iso, err := seedISO([]seedFile{{"meta-data", []byte(meta)}, {"user-data", []byte(user)}}, time.Now())
	if err != nil {
		return "", err
	}
	if err := d.hv.removeVolume(ctx, name); err != nil {
		return "", err
	}
	path, err := d.hv.createVolume(ctx, name, rawVolumeXML(name, int64(len(iso))))
	if err != nil {
		return "", err
	}
	return path, d.hv.upload(ctx, name, bytes.NewReader(iso), int64(len(iso)))
}

// macFor is the VM's MAC address: always the same, so its guest finds the same interface every time.
func macFor(id uuid.UUID) string {
	sum := sha256.Sum256(id[:])
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", sum[0], sum[1], sum[2])
}

func (d *Driver) Stop(ctx context.Context, id uuid.UUID) error   { return d.requestStop(ctx, id, false) }
func (d *Driver) Remove(ctx context.Context, id uuid.UUID) error { return d.requestStop(ctx, id, true) }

func (d *Driver) requestStop(ctx context.Context, id uuid.UUID, remove bool) error {
	lock := d.lock(id)
	lock.Lock()
	defer lock.Unlock()
	st, known, err := d.read(id)
	if err != nil {
		return err
	}
	switch {
	case !known && !remove:
		// One this driver has no state for: turned off, with its disk kept.
		if err := d.hv.destroyDomain(ctx, id); err != nil {
			return err
		}
		return d.hv.removeNetwork(ctx, namesFor(d.instance, id).network)
	case !known:
		// Recorded first, so a removal that fails halfway is seen and tried again.
		if _, err := privateDirectory(d.dir(id)); err != nil {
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
		if d.ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errAway) {
			d.opts.Log.Warn("couldn't stop a VM; trying again", "workload", id, "err", redact.Secrets(err.Error()))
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
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	if err := d.cleanUp(ctx, current); err != nil && !errors.Is(err, errAway) {
		d.opts.Log.Warn("couldn't clean up after a VM; trying again", "workload", id, "err", redact.Secrets(err.Error()))
	}
}

func (d *Driver) powerDown(ctx context.Context, st state) error {
	id := st.Desired.ID
	deadline := time.Now().Add(d.grace)
	if st.Phase == removing || !st.Ready {
		deadline = time.Now() // its disk is going, or it never came up: nothing to shut down in order
	}
	var asked time.Time
	for {
		info, err := d.hv.domain(ctx, id)
		switch {
		case errors.Is(err, errNotFound) || err == nil && info.power == powerOff:
			return nil
		case err != nil:
			return err
		case !time.Now().Before(deadline) || info.power != powerOn: // a paused guest can't shut down
			if err := d.hv.destroyDomain(ctx, id); err != nil {
				return err
			}
		case time.Since(asked) >= shutdownRepeat:
			if err := d.hv.shutdownDomain(ctx, id); err != nil {
				return err
			}
			asked = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(d.grace/10, time.Second)):
		}
	}
}

func (d *Driver) cleanUp(ctx context.Context, st state) error {
	id := st.Desired.ID
	n := namesFor(d.instance, id)
	d.unbridge(id)
	if err := d.hv.removeNetwork(ctx, n.network); err != nil {
		return err
	}
	if st.Phase != removing {
		st.Phase = stopped
		if st.Code != "" {
			st.Phase = failed
		}
		return d.write(st)
	}
	if err := d.hv.undefineDomain(ctx, id); err != nil {
		return err
	}
	for _, name := range []string{n.disk, n.seed} {
		if err := d.hv.removeVolume(ctx, name); err != nil {
			return err
		}
	}
	if st.Run != "" {
		if err := os.RemoveAll(filepath.Join(d.runs, st.Run)); err != nil {
			return err
		}
	}
	return os.RemoveAll(d.dir(id)) // its state last: until then, removing it is tried again
}

func (d *Driver) Statuses(ctx context.Context) ([]protocol.Status, error) {
	all, err := d.states()
	if err != nil {
		return nil, err
	}
	have, err := d.hv.domains(ctx, prefix(d.instance))
	if err != nil && errors.Is(ctx.Err(), context.Canceled) { // nobody's asking any more
		return nil, err
	}
	// A libvirt that's stopped, stuck, or being updated mustn't take the machine's other workloads
	// offline with it, nor make its own VMs look gone: they carry on without it.
	away := err != nil
	vms := map[uuid.UUID]domainInfo{}
	for _, info := range have {
		vms[info.id] = info
	}
	if len(all) > 0 && !away {
		if err := d.guard(ctx); err != nil { // tried again at the next status, in seconds
			d.opts.Log.Warn("couldn't update the network filter", "err", redact.Secrets(err.Error()))
		}
	}
	var out []protocol.Status
	for _, saved := range all {
		info, on := vms[saved.Desired.ID]
		st, known, err := d.status(ctx, saved.Desired.ID, info, on, away)
		if err != nil {
			return nil, err
		}
		if known {
			out = append(out, st)
		}
		delete(vms, saved.Desired.ID)
	}
	for id, info := range vms { // VMs of ours without state here: the agent decides
		if _, known, err := d.read(id); err != nil || known {
			continue // started since the list was made
		}
		st := protocol.Status{ID: id, Attempt: max(info.attempt, 1), State: protocol.StateStopped, Code: protocol.CodeDriverProblem}
		if info.power != powerOff {
			st.State = protocol.StateProgressing
		}
		out = append(out, st)
	}
	d.assess(ctx, err)
	return out, nil
}

// status is one VM's, given what libvirt said of it (if it had it) before its state was read, or that
// libvirt is away.
func (d *Driver) status(ctx context.Context, id uuid.UUID, info domainInfo, has, away bool) (protocol.Status, bool, error) {
	st, known, err := d.read(id)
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
		if away || d.problem.Load() != nil {
			s.Code = protocol.CodeUnchecked
		}
		d.schedule(st)
	case stopping, removing:
		if away {
			s.Code = protocol.CodeUnchecked
		}
		d.schedule(st)
	case stopped:
		s.State = protocol.StateStopped
	case failed:
		s.State, s.Code = protocol.StateFailed, st.Code
	case running:
		if away {
			s.Code = protocol.CodeUnchecked
			break
		}
		if !has || info.power == powerOff {
			// It may have started after the list was made, so ask again.
			info, err = d.hv.domain(ctx, id)
			if err != nil && !errors.Is(err, errNotFound) {
				if errors.Is(ctx.Err(), context.Canceled) {
					return s, false, err
				}
				d.opts.Log.Warn("couldn't check on a VM", "workload", id, "err", redact.Secrets(err.Error()))
				s.Code = protocol.CodeUnchecked
				break
			}
		}
		if err != nil || info.power == powerOff {
			// It's off, and nobody asked for that here. A guest that had come up and was shut down
			// has stopped by itself; anything else is a failure.
			if err != nil || !info.clean || !st.Ready {
				st.Code = protocol.CodeExited
			}
			st.Phase = stopping
			if err := d.write(st); err != nil {
				return s, false, err
			}
			d.schedule(st)
			break
		}
		if err := d.awake(ctx, &st, info, &s); err != nil {
			// This VM's problem alone: the machine's other workloads are still reported.
			d.opts.Log.Warn("couldn't check on a VM", "workload", id, "err", redact.Secrets(err.Error()))
			s.State, s.Code = protocol.StateProgressing, protocol.CodeUnchecked
		}
	default:
		return s, false, fmt.Errorf("unknown libvirt workload phase")
	}
	return s, true, nil
}

// awake fills in the status of a VM that's on.
func (d *Driver) awake(ctx context.Context, st *state, info domainInfo, s *protocol.Status) error {
	id := st.Desired.ID
	switch info.power {
	case powerPausedDiskFull:
		s.Code = protocol.CodeDiskFull
		if free, err := d.hv.poolFree(ctx); err == nil && free >= resumeFree {
			if err := d.hv.resumeDomain(ctx, id); err != nil {
				d.opts.Log.Warn("couldn't resume a VM paused by a full disk", "workload", id, "err", redact.Secrets(err.Error()))
			}
		}
		return nil
	case powerPaused:
		s.Code = protocol.CodePaused
		return nil
	}
	s.Code = protocol.CodeStarting
	if err := d.bridge(*st, info.cid); err != nil {
		return err
	}
	if !st.Ready {
		if !d.answers(ctx, info.cid) {
			return nil
		}
		st.Ready = true
		if err := d.write(*st); err != nil {
			return err
		}
	}
	s.State, s.Code, s.Access = protocol.StateReady, "", &protocol.Access{Socket: d.socket(*st)}
	return nil
}

// answers reports whether the guest's sshd answers on vsock.
func (d *Driver) answers(ctx context.Context, cid uint32) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	c, err := d.dialGuest(ctx, cid)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	deadline, _ := ctx.Deadline()
	if err := c.SetReadDeadline(deadline); err != nil {
		return false
	}
	banner := make([]byte, 4)
	n, err := c.Read(banner)
	return err == nil && string(banner[:n]) == "SSH-"
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
