package libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// fakeVirt is a hypervisor in memory. It keeps what it's given, so tests can check it, and fails
// the calls named in fail.
type fakeVirt struct {
	mu       sync.Mutex
	vms      map[uuid.UUID]*domainInfo
	xml      map[uuid.UUID]string
	networks map[string]string
	filters  []string
	volumes  map[string][]byte
	fail     map[string]error
	free     uint64
	starts   int
	shutdown int           // requests to shut down
	deaf     bool          // guests ignore them
	block    chan struct{} // uploads wait for it
	booting  chan struct{} // starting a VM waits for it
}

func newFake() *fakeVirt {
	return &fakeVirt{vms: map[uuid.UUID]*domainInfo{}, xml: map[uuid.UUID]string{}, networks: map[string]string{},
		volumes: map[string][]byte{}, fail: map[string]error{}, free: 100 << 30}
}

// on locks f and returns the error its call named what should fail with.
func (f *fakeVirt) on(what string) (func(), error) {
	f.mu.Lock()
	return f.mu.Unlock, f.fail[what]
}

func (f *fakeVirt) setFail(what string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[what] = err
}

// away makes every call fail, as when libvirt is stopped, until it's back.
func (f *fakeVirt) away(is bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range []string{"check", "domains", "domain", "startDomain", "shutdownDomain", "destroyDomain", "resumeDomain", "undefineDomain", "startNetwork",
		"removeNetwork", "defineFilter", "preparePool", "poolFree", "volume", "createVolume", "upload", "removeVolume"} {
		delete(f.fail, call)
		if is {
			f.fail[call] = errAway
		}
	}
}

// now is a copy of what it has, to look at while the driver works.
func (f *fakeVirt) now() fakeState {
	f.mu.Lock()
	defer f.mu.Unlock()
	vms := map[uuid.UUID]domainInfo{}
	for id, vm := range f.vms {
		vms[id] = *vm
	}
	return fakeState{vms, maps.Clone(f.networks), maps.Clone(f.volumes), slices.Clone(f.filters), f.starts, f.shutdown}
}

type fakeState struct {
	vms              map[uuid.UUID]domainInfo
	networks         map[string]string
	volumes          map[string][]byte
	filters          []string
	starts, shutdown int
}

func (f *fakeVirt) with(do func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	do()
}

func (f *fakeVirt) check(context.Context) error {
	done, err := f.on("check")
	defer done()
	return err
}

func (f *fakeVirt) domains(_ context.Context, prefix string) ([]domainInfo, error) {
	done, err := f.on("domains")
	defer done()
	var out []domainInfo
	for _, vm := range f.vms {
		if strings.HasPrefix(vm.name, prefix) {
			out = append(out, *vm)
		}
	}
	return out, err
}

func (f *fakeVirt) domain(_ context.Context, id uuid.UUID) (domainInfo, error) {
	done, err := f.on("domain")
	defer done()
	if vm := f.vms[id]; vm != nil && err == nil {
		return *vm, nil
	} else if err != nil {
		return domainInfo{}, err
	}
	return domainInfo{}, errNotFound
}

func (f *fakeVirt) startDomain(ctx context.Context, raw string) error {
	f.mu.Lock()
	booting := f.booting
	f.mu.Unlock()
	if booting != nil {
		select {
		case <-booting:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done, err := f.on("startDomain")
	defer done()
	if err != nil {
		return err
	}
	var d struct {
		Name string `xml:"name"`
		UUID string `xml:"uuid"`
	}
	if err := xml.Unmarshal([]byte(raw), &d); err != nil {
		return err
	}
	attempt, _, err := readDomain(raw)
	if err != nil {
		return err
	}
	id := uuid.MustParse(d.UUID)
	f.starts++
	f.vms[id], f.xml[id] = &domainInfo{id: id, name: d.Name, power: powerOn, attempt: attempt, cid: uint32(2 + f.starts)}, raw //nolint:gosec // a few starts
	return nil
}

func (f *fakeVirt) off(id uuid.UUID, clean bool) {
	if vm := f.vms[id]; vm != nil {
		vm.power, vm.clean, vm.cid = powerOff, clean, 0
	}
}

func (f *fakeVirt) shutdownDomain(_ context.Context, id uuid.UUID) error {
	done, err := f.on("shutdownDomain")
	defer done()
	f.shutdown++
	if !f.deaf && err == nil {
		f.off(id, true)
	}
	return err
}

func (f *fakeVirt) destroyDomain(_ context.Context, id uuid.UUID) error {
	done, err := f.on("destroyDomain")
	defer done()
	if err == nil {
		f.off(id, true)
	}
	return err
}

func (f *fakeVirt) resumeDomain(_ context.Context, id uuid.UUID) error {
	done, err := f.on("resumeDomain")
	defer done()
	f.vms[id].power = powerOn
	return err
}

func (f *fakeVirt) undefineDomain(_ context.Context, id uuid.UUID) error {
	done, err := f.on("undefineDomain")
	defer done()
	if err == nil {
		delete(f.vms, id)
	}
	return err
}

func (f *fakeVirt) startNetwork(_ context.Context, name, raw string) error {
	done, err := f.on("startNetwork")
	defer done()
	if err == nil {
		f.networks[name] = raw
	}
	return err
}

func (f *fakeVirt) removeNetwork(_ context.Context, name string) error {
	done, err := f.on("removeNetwork")
	defer done()
	if err == nil {
		delete(f.networks, name)
	}
	return err
}

func (f *fakeVirt) defineFilter(_ context.Context, raw string) error {
	done, err := f.on("defineFilter")
	defer done()
	if err == nil {
		f.filters = append(f.filters, raw)
	}
	return err
}

func (f *fakeVirt) preparePool(context.Context) error {
	done, err := f.on("preparePool")
	defer done()
	return err
}

func (f *fakeVirt) poolFree(context.Context) (uint64, error) {
	done, err := f.on("poolFree")
	defer done()
	return f.free, err
}

func (f *fakeVirt) volume(_ context.Context, name string) (string, error) {
	done, err := f.on("volume")
	defer done()
	if _, has := f.volumes[name]; !has && err == nil {
		err = errNotFound
	}
	return "/pool/" + name, err
}

func (f *fakeVirt) createVolume(_ context.Context, name, raw string) (string, error) {
	done, err := f.on("createVolume")
	defer done()
	if _, has := f.volumes[name]; has {
		return "", fmt.Errorf("volume %s exists", name)
	}
	if err == nil {
		f.volumes[name] = []byte(raw)
	}
	return "/pool/" + name, err
}

func (f *fakeVirt) upload(ctx context.Context, name string, r io.Reader, size int64) error {
	f.mu.Lock()
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	done, err := f.on("upload")
	defer done()
	if int64(len(raw)) != size {
		return errors.New("wrong size")
	}
	if err == nil {
		f.volumes[name] = raw
	}
	return err
}

func (f *fakeVirt) removeVolume(_ context.Context, name string) error {
	done, err := f.on("removeVolume")
	defer done()
	if err == nil {
		delete(f.volumes, name)
	}
	return err
}

func (f *fakeVirt) close() {}

const testRef = "test-image"

// testImage is a VM image whose file is already in the driver's directory, so nothing is downloaded.
var testImage = []byte("a VM image")

// rig is a driver on a fake hypervisor, whose guests answer over Unix sockets.
type rig struct {
	t     *testing.T
	d     *Driver
	hv    *fakeVirt
	opts  Options
	guest string // the guest's sshd
	// unusable is why libvirt can't be used as the driver starts, or nil.
	unusable error
	addrs    atomic.Pointer[[]netip.Prefix]
}

// on gives this machine these addresses.
func (r *rig) on(addrs ...string) {
	var out []netip.Prefix
	for _, a := range addrs {
		out = append(out, netip.MustParsePrefix(a))
	}
	r.addrs.Store(&out)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "lv") // t.TempDir is too long for a Unix socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := &rig{t: t, hv: newFake(), opts: Options{Root: filepath.Join(dir, "s"), Log: slog.New(slog.NewTextHandler(t.Output(), nil))}, guest: filepath.Join(dir, "guest")}
	r.on("192.168.1.0/24", "192.168.1.5/32")
	r.open()
	return r
}

// open starts a driver on the rig's files and hypervisor, as a restarted agent does.
func (r *rig) open() {
	r.t.Helper()
	d, err := newDriver(r.opts, r.hv, "arm64", r.unusable)
	if err != nil {
		r.t.Fatal(err)
	}
	sum := sha(testImage)
	d.images = map[string]map[string]vmguest.Image{testRef: {"arm64": {URL: "http://127.0.0.1:1/none", SHA256: sum}}}
	if err := os.WriteFile(filepath.Join(d.opts.Root, "images", sum+".img"), testImage, 0o600); err != nil {
		r.t.Fatal(err)
	}
	d.grace = 50 * time.Millisecond
	d.addresses = func() ([]netip.Prefix, error) { return slices.Clone(*r.addrs.Load()), nil }
	d.dialGuest = func(ctx context.Context, _ uint32) (vmguest.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, "unix", r.guest)
		if err != nil {
			return nil, err
		}
		return c.(*net.UnixConn), nil
	}
	r.d = d
	r.t.Cleanup(d.Close)
}

// sshd makes guests answer as OpenSSH does, and then repeat what they're sent.
func (r *rig) sshd() {
	r.t.Helper()
	ln, err := net.Listen("unix", r.guest)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.WriteString(c, "SSH-2.0-test\r\n")
				_, _ = io.Copy(c, c)
			}()
		}
	}()
}

func desired() protocol.Desired {
	return protocol.Desired{ID: uuid.New(), Mode: protocol.ModeRun, Attempt: 1, Kind: domain.KindVM, Driver: domain.DriverLibvirt,
		Accelerator: domain.AcceleratorCPU, VCPUs: 2, MemoryMiB: 4096, DiskGiB: 40, ImageID: "ubuntu-24.04",
		Runtime: protocol.Runtime{Ref: testRef}, SSHPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample me@laptop"}
}

func (r *rig) run(w protocol.Desired) {
	r.t.Helper()
	if err := r.d.Run(context.Background(), w); err != nil {
		r.t.Fatal(err)
	}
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
	for range 500 {
		st, _ = r.status(id)
		if st.State == state && (len(code) == 0 || st.Code == code[0]) {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("status is %s %q, want %s %v", st.State, st.Code, state, code)
	return st
}

func (r *rig) gone(id uuid.UUID) {
	r.t.Helper()
	for range 500 {
		if _, has := r.status(id); !has {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatal("the VM is still there")
}
