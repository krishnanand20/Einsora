package libvirt

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestLifecycle(t *testing.T) {
	r := newRig(t)
	w := desired()
	n := namesFor(r.d.instance, w.ID)
	r.run(w)
	r.wait(w.ID, protocol.StateProgressing, protocol.CodeStarting) // on, but its sshd doesn't answer yet
	r.sshd()
	st := r.wait(w.ID, protocol.StateReady)
	if saved, _, _ := r.d.read(w.ID); st.Attempt != 1 || st.Access == nil || *st.Access != (protocol.Access{Socket: r.d.socket(saved)}) {
		t.Errorf("status %+v: want attempt 1, and its sshd's socket without a token (ADR-0046)", st)
	}
	r.hv.with(func() {
		if r.hv.networks[n.network] == "" || r.hv.volumes[n.disk] == nil || r.hv.volumes[n.seed] == nil || len(r.hv.filters) != 1 {
			t.Errorf("networks %v, volumes %v, %d filters", r.hv.networks, r.hv.volumes, len(r.hv.filters))
		}
	})

	// Through the socket to the guest and back.
	saved, _, _ := r.d.read(w.ID)
	socket := r.d.socket(saved)
	c, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "hello\n")
	in := bufio.NewReader(c)
	for _, want := range []string{"SSH-2.0-test\r\n", "hello\n"} {
		if got, err := in.ReadString('\n'); got != want {
			t.Fatalf("through the socket: %q, %v; want %q", got, err, want)
		}
	}

	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	r.hv.with(func() {
		if r.hv.shutdown == 0 || r.hv.networks[n.network] != "" || r.hv.volumes[n.disk] == nil {
			t.Error("stopping asks the guest to shut down, removes its network, and keeps its disk")
		}
	})
	if _, err := in.ReadByte(); err == nil {
		t.Error("a session outlived its VM")
	}
	if _, err := net.Dial("unix", socket); err == nil {
		t.Error("the socket of a stopped VM still answers")
	}

	r.run(w) // the same attempt never starts again
	if st, _ := r.status(w.ID); st.State != protocol.StateStopped || r.hv.now().starts != 1 {
		t.Errorf("the same attempt started again: %+v", st)
	}
	disk := string(r.hv.now().volumes[n.disk])
	w.Attempt = 2
	r.run(w)
	if st := r.wait(w.ID, protocol.StateReady); st.Attempt != 2 || string(r.hv.now().volumes[n.disk]) != disk {
		t.Errorf("attempt 2 runs on the same disk: %+v", st)
	}

	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.gone(w.ID)
	if len(r.hv.now().vms) != 0 || len(r.hv.now().networks) != 0 || len(r.hv.now().volumes) != 2 { // the base image, and its marker
		t.Errorf("left behind: %v, %v, %d volumes", r.hv.now().vms, r.hv.now().networks, len(r.hv.now().volumes))
	}
	if left, _ := os.ReadDir(r.d.runs); len(left) != 0 {
		t.Errorf("run directories left behind: %v", left)
	}
	if err := r.d.Remove(context.Background(), w.ID); err != nil { // again is fine
		t.Fatal(err)
	}
	r.gone(w.ID)
}

func TestRunRefusesWhatItCannotRun(t *testing.T) {
	r := newRig(t)
	for name, change := range map[string]func(*protocol.Desired){
		"a notebook":           func(w *protocol.Desired) { w.Kind = domain.KindNotebook },
		"a GPU":                func(w *protocol.Desired) { w.Accelerator, w.Devices = domain.AcceleratorNVIDIA, 1 },
		"a device on CPU":      func(w *protocol.Desired) { w.Devices = 1 },
		"no key":               func(w *protocol.Desired) { w.SSHPublicKey = "" },
		"two lines of key":     func(w *protocol.Desired) { w.SSHPublicKey += "\nssh-ed25519 AAAA other" },
		"no disk size":         func(w *protocol.Desired) { w.DiskGiB = 0 },
		"no memory":            func(w *protocol.Desired) { w.MemoryMiB = 0 },
		"no CPUs":              func(w *protocol.Desired) { w.VCPUs = 0 },
		"an image it lacks":    func(w *protocol.Desired) { w.Runtime.Ref = "https://example.com/any.img" },
		"an attempt before 1":  func(w *protocol.Desired) { w.Attempt = 0 },
		"no workload identity": func(w *protocol.Desired) { w.ID = uuid.Nil },
	} {
		w := desired()
		change(&w)
		if err := r.d.Run(context.Background(), w); agent.CodeOf(err) != protocol.CodeInvalid || err == nil {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(r.d.opts.Root, "workloads")); len(entries) != 0 {
		t.Errorf("refused VMs left state: %v", entries)
	}
}

// A VM shut down from inside has stopped; one that crashed, or went off before it ever came up, or
// while the machine was off, has failed.
func TestAGuestThatGoesOffByItself(t *testing.T) {
	for name, c := range map[string]struct {
		clean, up bool
		vanish    bool
		want      protocol.State
	}{
		"shut down from inside":       {clean: true, up: true, want: protocol.StateStopped},
		"crashed":                     {clean: false, up: true, want: protocol.StateFailed},
		"off before it came up":       {clean: true, up: false, want: protocol.StateFailed},
		"deleted by hand in libvirt":  {up: true, vanish: true, want: protocol.StateFailed},
		"crashed before it was ready": {want: protocol.StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			w := desired()
			if c.up {
				r.sshd()
			}
			r.run(w)
			if c.up {
				r.wait(w.ID, protocol.StateReady)
			} else {
				r.wait(w.ID, protocol.StateProgressing, protocol.CodeStarting)
			}
			r.hv.with(func() {
				r.hv.off(w.ID, c.clean)
				if c.vanish {
					delete(r.hv.vms, w.ID)
				}
			})
			st := r.wait(w.ID, c.want)
			if c.want == protocol.StateFailed && st.Code != protocol.CodeExited {
				t.Errorf("code %q", st.Code)
			}
			if len(r.hv.now().networks) != 0 {
				t.Error("its network is still up")
			}
			if r.hv.now().starts != 1 {
				t.Error("it was started again")
			}
		})
	}
}

// A guest that ignores the request to shut down is turned off, and the machine keeps reporting
// while it waits.
func TestADeafGuestIsTurnedOff(t *testing.T) {
	r := newRig(t)
	r.sshd()
	r.hv.with(func() { r.hv.deaf = true })
	r.d.grace = 300 * time.Millisecond
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if st, _ := r.status(w.ID); st.State != protocol.StateProgressing || time.Since(began) > 200*time.Millisecond {
		t.Errorf("status while stopping: %+v after %s", st, time.Since(began))
	}
	r.wait(w.ID, protocol.StateStopped)
	if time.Since(began) < 250*time.Millisecond {
		t.Error("it was turned off before its time to shut down was over")
	}
}

// Removing a VM doesn't wait for its guest: its disk is going anyway.
func TestRemovingDoesNotWait(t *testing.T) {
	r := newRig(t)
	r.sshd()
	r.hv.with(func() { r.hv.deaf = true })
	r.d.grace = time.Hour
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	if err := r.d.Stop(context.Background(), w.ID); err != nil { // waiting for the guest
		t.Fatal(err)
	}
	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.gone(w.ID)
}

func TestAFailedStartIsCleanedUpAndReported(t *testing.T) {
	broken := errors.New("broken")
	for name, c := range map[string]struct {
		fail string
		with func(*rig)
		want protocol.Code
	}{
		"the network": {fail: "startNetwork", want: protocol.CodeDriverProblem},
		"the filter":  {fail: "defineFilter", want: protocol.CodeDriverProblem},
		"the VM":      {fail: "startDomain", want: protocol.CodeDriverProblem},
		"the pool":    {fail: "preparePool", want: protocol.CodeDriverProblem},
		"a full disk": {with: func(r *rig) { r.hv.free = 1 << 30 }, want: protocol.CodeDiskFull},
		"the image": {with: func(r *rig) {
			_ = os.WriteFile(filepath.Join(r.d.opts.Root, "images", sha(testImage)+".img"), []byte("damaged"), 0o600)
		}, want: protocol.CodeImage},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if c.fail != "" {
				r.hv.setFail(c.fail, broken)
			}
			if c.with != nil {
				c.with(r)
			}
			w := desired()
			r.run(w)
			r.wait(w.ID, protocol.StateFailed, c.want)
			if len(r.hv.now().networks) != 0 {
				t.Error("its network is still up")
			}
			for _, vm := range r.hv.now().vms {
				if vm.power != powerOff {
					t.Error("it's still on")
				}
			}
			// Once the cause is gone, a new attempt works, even if the first got no further than its image.
			if c.fail != "" {
				r.hv.setFail(c.fail, nil)
				r.sshd()
				w.Attempt = 2
				r.run(w)
				r.wait(w.ID, protocol.StateReady)
			}
		})
	}
}

// Without the filter, a VM never starts: it would reach the network around its machine.
func TestNoVMWithoutItsFilter(t *testing.T) {
	r := newRig(t)
	r.hv.setFail("defineFilter", errors.New("no ebtables"))
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateFailed)
	if r.hv.now().starts != 0 {
		t.Error("a VM started without its network filter")
	}
}

func TestAMissingDiskIsNeverReplaced(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	disk := namesFor(r.d.instance, w.ID).disk
	r.hv.with(func() { delete(r.hv.volumes, disk) })
	w.Attempt = 2
	r.run(w)
	r.wait(w.ID, protocol.StateFailed, protocol.CodeDiskMissing)

	other := desired() // one that ran here before the driver's state was lost
	other.Attempt = 3
	r.run(other)
	r.wait(other.ID, protocol.StateFailed, protocol.CodeDiskMissing)
	for name := range r.hv.now().volumes {
		if strings.Contains(name, w.ID.String()) && strings.HasSuffix(name, ".qcow2") || strings.Contains(name, other.ID.String()) {
			t.Errorf("%s was made in its place", name)
		}
	}
}

// A new agent finds running VMs, carries on preparing ones that weren't started yet, and finishes
// stopping others.
func TestANewAgentCarriesOn(t *testing.T) {
	r := newRig(t)
	r.sshd()
	r.d.grace = time.Hour
	up := desired()
	r.run(up)
	r.wait(up.ID, protocol.StateReady)
	r.hv.with(func() { r.hv.block, r.hv.deaf = make(chan struct{}), true })
	cut := desired()
	r.run(cut)                                                    // stuck uploading its seed
	if err := r.d.Stop(context.Background(), up.ID); err != nil { // stuck waiting for its guest
		t.Fatal(err)
	}
	kept := desired()
	r.d.Close()
	r.hv.with(func() { r.hv.block, r.hv.deaf = nil, false })
	r.open()
	r.wait(cut.ID, protocol.StateReady)
	r.wait(up.ID, protocol.StateStopped)
	r.run(kept)
	r.wait(kept.ID, protocol.StateReady)
	r.d.Close()
	r.open()
	if st := r.wait(kept.ID, protocol.StateReady); st.Attempt != 1 || r.hv.now().starts != 3 {
		t.Errorf("%+v after %d starts: want the same VM, still running", st, r.hv.now().starts)
	}
	saved, _, _ := r.d.read(kept.ID)
	c, err := net.Dial("unix", r.d.socket(saved))
	if err != nil {
		t.Fatalf("its socket isn't served again: %v", err)
	}
	_ = c.Close()
}

// VMs without state here are reported, stopped with their disk kept, and removed whole.
func TestVMsWithoutState(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	w.Attempt = 1
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	other := uuid.New()
	r.hv.with(func() { r.hv.vms[other] = &domainInfo{id: other, name: "someone-elses", power: powerOn} })
	r.d.unbridge(w.ID)
	if err := os.RemoveAll(r.d.dir(w.ID)); err != nil {
		t.Fatal(err)
	}
	if st, has := r.status(w.ID); !has || st.State != protocol.StateProgressing || st.Attempt != 1 {
		t.Fatalf("status %+v, %v", st, has)
	}
	if _, has := r.status(other); has {
		t.Error("another program's VM was reported")
	}
	if err := r.d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(w.ID, protocol.StateStopped)
	n := namesFor(r.d.instance, w.ID)
	if r.hv.now().volumes[n.disk] == nil {
		t.Error("stopping it removed its disk")
	}
	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	r.gone(w.ID)
	has := func(id uuid.UUID) bool { _, ok := r.hv.now().vms[id]; return ok }
	if r.hv.now().volumes[n.disk] != nil || has(w.ID) || !has(other) {
		t.Error("removing it removes what's its own, and nothing else")
	}
}

// Removing is tried again until all of it worked, and says so meanwhile.
func TestRemovingIsRetried(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	r.hv.setFail("removeVolume", errors.New("busy"))
	if err := r.d.Remove(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if st, has := r.status(w.ID); !has || st.State != protocol.StateProgressing {
			t.Fatalf("status %+v, %v while its disk is still there", st, has)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.hv.setFail("removeVolume", nil)
	r.gone(w.ID)
}

func TestAFullDiskPausesAndResumes(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	r.hv.with(func() { r.hv.vms[w.ID].power, r.hv.free = powerPausedDiskFull, 1<<20 })
	r.wait(w.ID, protocol.StateProgressing, protocol.CodeDiskFull)
	r.wait(w.ID, protocol.StateProgressing, protocol.CodeDiskFull) // it stays paused
	r.hv.with(func() { r.hv.free = 50 << 30 })
	r.wait(w.ID, protocol.StateReady)
	r.hv.with(func() { r.hv.vms[w.ID].power = powerPaused }) // by someone here, who can resume it
	r.wait(w.ID, protocol.StateProgressing, protocol.CodePaused)
}

// The filter follows the public networks this machine is on while VMs run.
func TestTheFilterFollowsThisMachinesAddresses(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	if n := len(r.hv.now().filters); n != 1 {
		t.Fatalf("%d filters defined, want 1 until something changes", n)
	}
	r.on("203.0.113.0/24", "203.0.113.9/32")
	r.hv.setFail("defineFilter", errors.New("busy"))
	r.wait(w.ID, protocol.StateReady)
	r.hv.setFail("defineFilter", nil)
	r.wait(w.ID, protocol.StateReady) // tried again
	if n := len(r.hv.now().filters); n != 2 || !strings.Contains(r.hv.now().filters[1], "dstipaddr='203.0.113.0' dstipmask='24'") {
		t.Errorf("%d filters; the last doesn't drop this machine's new network", n)
	}
}

// A libvirt that's away takes nothing else on the machine with it, and its VMs aren't taken for gone:
// they carry on without it, and what was asked of them is done once it's back.
func TestLibvirtAway(t *testing.T) {
	r := newRig(t)
	r.sshd()
	r.hv.away(true)
	if all, err := r.d.Statuses(context.Background()); err != nil || len(all) != 0 {
		t.Errorf("with no VMs: %v, %v; want nothing to report", all, err)
	}
	late, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if all, err := r.d.Statuses(late); err != nil || len(all) != 0 {
		t.Errorf("with no VMs and a libvirt that hangs: %v, %v; want nothing to report", all, err)
	}
	called, off := context.WithCancel(context.Background())
	off()
	if _, err := r.d.Statuses(called); err == nil {
		t.Error("a check that was called off was taken for libvirt being away")
	}

	// Launched meanwhile: it starts once libvirt is back.
	w, idle := desired(), desired()
	r.run(w)
	r.wait(w.ID, protocol.StateProgressing, protocol.CodeUnchecked)
	r.hv.away(false)
	r.wait(w.ID, protocol.StateReady)
	r.run(idle)
	r.wait(idle.ID, protocol.StateReady)
	if err := r.d.Stop(context.Background(), idle.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(idle.ID, protocol.StateStopped)

	r.hv.away(true)
	if st := r.wait(w.ID, protocol.StateProgressing, protocol.CodeUnchecked); st.Attempt != 1 {
		t.Errorf("status %+v", st)
	}
	r.wait(idle.ID, protocol.StateStopped) // known without asking
	if err := r.d.Remove(context.Background(), idle.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(idle.ID, protocol.StateProgressing, protocol.CodeUnchecked)
	r.hv.away(false)
	r.gone(idle.ID)
	r.wait(w.ID, protocol.StateReady)
	if r.hv.now().starts != 2 {
		t.Errorf("%d VMs started, want 2: one was started again", r.hv.now().starts)
	}
}

// An agent that starts while libvirt is unusable still has the driver if there are VMs here. Without
// it, they'd be reported gone, and deleting one would seem to work while it ran on.
func TestAnAgentThatStartsWithoutLibvirt(t *testing.T) {
	r := newRig(t)
	r.sshd()
	if d, err := newDriver(Options{Root: filepath.Join(filepath.Dir(r.opts.Root), "new")}, r.hv, "arm64", errAway); err == nil {
		d.Close()
		t.Error("a driver that can't run VMs, and has none, was offered")
	}
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	r.d.Close()
	r.hv.away(true)
	r.unusable = errAway
	r.open()
	r.wait(w.ID, protocol.StateProgressing, protocol.CodeUnchecked)
	r.hv.away(false)
	r.wait(w.ID, protocol.StateReady)
}

// New VMs are offered a place here only while libvirt can run them. One that answers again but can't
// use KVM offers none, though the VMs it has are still checked on.
func TestWhatIsOfferedFollowsLibvirt(t *testing.T) {
	r := newRig(t)
	r.sshd()
	offers := func(when string, want bool) {
		t.Helper()
		if _, err := r.d.Statuses(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(r.d.Accelerators(), domain.AcceleratorCPU); got != want {
			t.Errorf("%s: offers CPU %v, want %v", when, got, want)
		}
	}
	offers("a working libvirt", true)
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	r.hv.away(true)
	offers("libvirt stopped", false)
	r.hv.away(false)
	r.hv.setFail("check", errors.New("libvirt can't use KVM on this machine"))
	offers("libvirt back without KVM", false)
	r.wait(w.ID, protocol.StateReady)
	called, off := context.WithCancel(context.Background())
	off()
	r.hv.setFail("check", nil)
	if _, err := r.d.Statuses(called); err != nil {
		t.Fatal(err)
	}
	if len(r.d.Accelerators()) != 0 {
		t.Error("a check that was called off decided something")
	}
	offers("libvirt back", true)

	r.d.Close()
	r.unusable = errors.New("libvirt can't use KVM on this machine")
	r.open()
	if len(r.d.Accelerators()) != 0 {
		t.Error("a driver that starts without a usable libvirt offers CPU")
	}
	r.hv.setFail("check", r.unusable)
	offers("started without KVM", false)

	// Placed here just before: they wait, and one that's stopped meanwhile was never here to lose its
	// disk.
	waits, stops := desired(), desired()
	r.run(waits)
	r.run(stops)
	r.wait(waits.ID, protocol.StateProgressing, protocol.CodeUnchecked)
	if err := r.d.Stop(context.Background(), stops.ID); err != nil {
		t.Fatal(err)
	}
	r.wait(stops.ID, protocol.StateStopped)
	if n := r.hv.now().starts; n != 1 {
		t.Errorf("%d VMs started, want 1: none starts without KVM", n)
	}
	r.hv.setFail("check", nil)
	offers("KVM is back", true)
	r.wait(waits.ID, protocol.StateReady)
	stops.Attempt = 2
	r.run(stops)
	r.wait(stops.ID, protocol.StateReady)
}

// A call cut short by a restart of libvirt means it's away, whatever go-libvirt says of it; what
// libvirt itself answers doesn't.
func TestALostConnection(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"interrupted":       {golibvirt.ErrInterrupted, true},
		"already closed":    {syscall.EINVAL, true},
		"a broken pipe":     {fmt.Errorf("send: %w", &net.OpError{Op: "write", Net: "unix", Err: syscall.EPIPE}), true},
		"libvirt's answer":  {golibvirt.Error{Code: uint32(golibvirt.ErrNoDomain), Message: "no domain"}, false},
		"the driver's own":  {errors.New("read libvirt's capabilities: EOF"), false},
		"nothing went away": {nil, false},
	} {
		if got := lost(c.err); got != c.want {
			t.Errorf("%s: lost %v, want %v", name, got, c.want)
		}
	}
}

// A VM that's slow to start doesn't hold up what the machine says of its others.
func TestASlowStartHoldsNothingUp(t *testing.T) {
	r := newRig(t)
	r.sshd()
	quick, slow := desired(), desired()
	r.run(quick)
	r.wait(quick.ID, protocol.StateReady)
	booting := make(chan struct{})
	r.hv.with(func() { r.hv.booting = booting })
	r.run(slow)
	r.wait(slow.ID, protocol.StateProgressing)
	began := time.Now()
	for range 50 { // while its start is under way
		r.wait(quick.ID, protocol.StateReady)
		time.Sleep(time.Millisecond)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("reports took %s", took)
	}
	close(booting)
	r.wait(slow.ID, protocol.StateReady)
}

// A guest's socket never reaches another VM that was given the same vsock address.
func TestAReusedVsockAddress(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	st, _, err := r.d.read(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	greeting := func() string {
		c, err := net.Dial("unix", r.d.socket(st))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		b := make([]byte, 4)
		n, _ := c.Read(b)
		return string(b[:n])
	}
	if got := greeting(); got != "SSH-" {
		t.Errorf("the guest said %q", got)
	}
	r.hv.with(func() { r.hv.off(w.ID, true) }) // and the next VM started gets its address
	if got := greeting(); got != "" {
		t.Errorf("after it went off, its socket reached a guest that said %q", got)
	}
}

// A start that failed before there was a disk doesn't make later ones look for one.
func TestAStartWithoutANetworkCanBeTriedAgain(t *testing.T) {
	r := newRig(t)
	r.sshd()
	w := desired()
	r.on("0.0.0.0/0")
	if err := r.d.Run(context.Background(), w); err == nil {
		t.Fatal("it started with no network free")
	}
	r.wait(w.ID, protocol.StateFailed, protocol.CodeDriverProblem)
	r.on("192.168.1.0/24")
	w.Attempt = 2
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
}

func TestSubnets(t *testing.T) {
	r := newRig(t)
	r.on("10.213.0.0/30", "10.213.0.5/32")
	a, b := desired(), desired()
	r.run(a)
	r.run(b)
	sa, _, _ := r.d.read(a.ID)
	sb, _, _ := r.d.read(b.ID)
	if sa.Subnet.String() != "10.213.0.8/30" || sb.Subnet.String() != "10.213.0.12/30" {
		t.Errorf("subnets %s and %s", sa.Subnet, sb.Subnet)
	}
	r.on("10.0.0.0/8")
	if got, err := r.d.freeSubnet(nil, uuid.New()); err != nil || got.String() != "172.29.0.0/30" {
		t.Errorf("on a 10/8 network: %s, %v", got, err)
	}
	r.on("0.0.0.0/0")
	if got, err := r.d.freeSubnet(nil, uuid.New()); err == nil {
		t.Errorf("%s, with nothing free", got)
	}
}

func TestFetchImage(t *testing.T) {
	body := []byte("image content")
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/gone" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	ctx, dir := context.Background(), t.TempDir()
	good := image{URL: srv.URL + "/ok", SHA256: sha(body)}
	path, err := fetchImage(ctx, srv.Client(), good, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(body) { //nolint:gosec // the test's own file
		t.Errorf("got %q", got)
	}
	if _, err := fetchImage(ctx, srv.Client(), good, dir); err != nil || hits != 1 {
		t.Errorf("a file already there, and right, was downloaded again (%d requests, %v)", hits, err)
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchImage(ctx, srv.Client(), good, dir); err != nil || hits != 2 {
		t.Errorf("a damaged file is fetched again (%d requests, %v)", hits, err)
	}
	for _, bad := range []image{{URL: srv.URL + "/ok", SHA256: sha([]byte("another"))}, {URL: srv.URL + "/gone", SHA256: sha([]byte("x"))}} {
		if path, err := fetchImage(ctx, srv.Client(), bad, dir); err == nil {
			t.Errorf("%s was accepted as %s", bad.URL, path)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".download-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// An upload that was cut short is never used as a base.
func TestAHalfUploadedImageIsMadeAgain(t *testing.T) {
	r := newRig(t)
	r.sshd()
	name := prefix(r.d.instance) + "base-" + sha(testImage)[:16] + ".qcow2"
	r.hv.with(func() { r.hv.volumes[name] = []byte("a VM") })
	w := desired()
	r.run(w)
	r.wait(w.ID, protocol.StateReady)
	if got := string(r.hv.now().volumes[name]); got != string(testImage) {
		t.Errorf("the base is %q", got)
	}
	if left, _ := os.ReadDir(filepath.Join(r.d.opts.Root, "images")); len(left) != 0 {
		t.Errorf("the downloaded copy wasn't removed: %v", left)
	}
}
