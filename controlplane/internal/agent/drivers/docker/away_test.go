package docker

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// set changes the fake Engine while the driver uses it.
func (f *fakeEngine) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeEngine) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.containers {
		if c.info.State.Running {
			n++
		}
	}
	return n
}

func reopen(t *testing.T, d *Driver) *Driver {
	t.Helper()
	d.Close()
	again, err := newDriver(d.opts, d.engine, d.check, d.uid, d.gid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	return again
}

// offers asks for the statuses, as every sync does, then checks what the driver offers.
func offers(t *testing.T, d *Driver, when string, want ...domain.AcceleratorKind) {
	t.Helper()
	if _, err := d.Statuses(context.Background()); err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	if got := d.Accelerators(); !slices.Equal(got, want) {
		t.Errorf("%s: offers %v, want %v", when, got, want)
	}
}

func isUnchecked(st protocol.Status) bool {
	return st.State == protocol.StateProgressing && st.Code == protocol.CodeUnchecked
}

var l40s = Device{ID: "GPU-a", Model: "NVIDIA L40S", MemoryMiB: 46068}

func onGPU(w protocol.Desired) protocol.Desired {
	w.Accelerator, w.Devices, w.DeviceModels = domain.AcceleratorNVIDIA, 1, []string{l40s.Model}
	return w
}

// An agent that starts while Docker is down still has the driver if there are workloads here. Without
// it, they'd be reported gone, and deleting one would seem to work while it ran on.
func TestAnAgentThatStartsWithoutDocker(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f, l40s)
	ctx := context.Background()
	w := onGPU(desired())
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	ready := awaitStatus(t, d, w.ID, isReady)

	f.set(func() { f.away = true })
	empty := d.opts
	empty.Root = filepath.Join(t.TempDir(), "new")
	if none, err := newDriver(empty, d.engine, d.check, d.uid, d.gid); err == nil {
		none.Close()
		t.Error("a driver that can't run workloads, and has none, was offered")
	}
	if _, err := os.Stat(empty.Root); !os.IsNotExist(err) {
		t.Errorf("a driver that isn't there left its directory: %v", err)
	}

	again := reopen(t, d)
	offers(t, again, "started without Docker")
	awaitStatus(t, again, w.ID, isUnchecked)
	if err := again.Run(ctx, onGPU(desired())); agent.CodeOf(err) != protocol.CodeDriverProblem {
		t.Errorf("a workload for a GPU not looked for yet: %v, want the machine's problem, not the workload's", err)
	}
	f.set(func() { f.away = false })
	if back := awaitStatus(t, again, w.ID, isReady); back.Access.Token != ready.Access.Token {
		t.Error("the workload was started again, not found again")
	}
	offers(t, again, "Docker back", domain.AcceleratorCPU, domain.AcceleratorNVIDIA)
	if err := again.Run(ctx, onGPU(desired())); agent.CodeOf(err) != protocol.CodeDevicesBusy {
		t.Errorf("the GPU of a workload found again was free: %v", err)
	}
}

// While Docker is down the machine's other workloads are still reported, so an error here won't do,
// and what was asked of its own is done once it's back.
func TestDockerGoesAwayAndComesBack(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f, l40s)
	ctx := context.Background()
	offers(t, d, "a working Docker", domain.AcceleratorCPU, domain.AcceleratorNVIDIA)
	runs, stops, removes := desired(), desired(), desired()
	for _, w := range []protocol.Desired{runs, stops, removes} {
		if err := d.Run(ctx, w); err != nil {
			t.Fatal(err)
		}
		awaitStatus(t, d, w.ID, isReady)
	}

	stopped := desired()
	if err := d.Run(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, stopped.ID, isReady)
	if err := d.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, stopped.ID, isStopped)

	f.set(func() { f.away = true })
	offers(t, d, "Docker stopped")
	awaitStatus(t, d, runs.ID, isUnchecked)
	if err := d.Stop(ctx, stops.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, removes.ID); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, stops.ID, isUnchecked)
	awaitStatus(t, d, removes.ID, isUnchecked) // still there: nothing says it's gone

	// Placed here just before: one without a GPU waits, one that ran here before included.
	waits := desired()
	stopped.Attempt = 2
	for _, w := range []protocol.Desired{waits, stopped} {
		if err := d.Run(ctx, w); err != nil {
			t.Fatal(err)
		}
		awaitStatus(t, d, w.ID, isUnchecked)
	}
	if err := d.Run(ctx, onGPU(desired())); agent.CodeOf(err) != protocol.CodeDriverProblem {
		t.Errorf("a GPU was allocated, or its workload called invalid, without Docker: %v", err)
	}

	f.set(func() { f.away = false })
	awaitStatus(t, d, runs.ID, isReady)
	awaitStatus(t, d, waits.ID, isReady)
	if st := awaitStatus(t, d, stopped.ID, isReady); st.Attempt != 2 {
		t.Errorf("attempt %d runs, want 2", st.Attempt)
	}
	awaitStatus(t, d, stops.ID, isStopped)
	awaitRemoved(t, d, removes.ID)
	offers(t, d, "Docker back", domain.AcceleratorCPU, domain.AcceleratorNVIDIA)
	if n := f.running(); n != 3 {
		t.Errorf("%d containers run, want 3", n)
	}
	f.set(func() {
		if len(f.containers) != 4 {
			t.Errorf("%d containers, want those 3 and the stopped one: an older attempt's goes", len(f.containers))
		}
	})
}

// A container whose state here was lost isn't gone because Docker is.
func TestAStrayContainerWhileDockerIsAway(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	w := desired()
	if err := d.Run(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	if err := os.Remove(filepath.Join(d.dir(w.ID), "state.json")); err != nil {
		t.Fatal(err)
	}
	isStray := func(st protocol.Status) bool { return st.Code == protocol.CodeDriverProblem }
	awaitStatus(t, d, w.ID, isStray)
	f.set(func() { f.away = true })
	awaitStatus(t, d, w.ID, isUnchecked)
	awaitStatus(t, d, w.ID, isUnchecked)
	// The next agent has never listed them, but their directories are here.
	d = reopen(t, d)
	awaitStatus(t, d, w.ID, isUnchecked)
	f.set(func() { f.away = false })
	awaitStatus(t, d, w.ID, isStray)
	if err := d.Stop(context.Background(), w.ID); err != nil {
		t.Fatal(err)
	}
	isStopped := func(st protocol.Status) bool { return st.State == protocol.StateStopped }
	awaitStatus(t, d, w.ID, isStopped)
	f.set(func() { f.away = true })
	awaitStatus(t, d, w.ID, isStopped) // Docker can't have started it since
	awaitStatus(t, d, w.ID, isStopped)
}

// A Docker restarted with other settings between two statuses is noticed too, in a few minutes.
func TestDockerIsCheckedNowAndThen(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	f.set(func() { f.info["MemoryLimit"] = false })
	offers(t, d, "just checked", domain.AcceleratorCPU)
	d.mu.Lock()
	d.checked = d.checked.Add(-checkEvery)
	d.mu.Unlock()
	offers(t, d, "without memory limits")
}

// A Docker that comes back unable to protect this machine, such as one without memory limits, is
// offered nothing and starts nothing, though what it already runs is still checked on and stopped.
func TestADockerThatComesBackUnsafe(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	f.set(func() { f.away = true })
	offers(t, d, "Docker stopped")
	f.set(func() { f.away = false; f.info["MemoryLimit"] = false })
	offers(t, d, "Docker back without memory limits")
	awaitStatus(t, d, w.ID, isReady)

	waits := desired()
	if err := d.Run(ctx, waits); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		awaitStatus(t, d, waits.ID, isUnchecked)
	}
	if n := f.running(); n != 1 {
		t.Errorf("%d containers run, want 1: none starts without memory limits", n)
	}
	if err := d.Stop(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isStopped)

	called, off := context.WithCancel(ctx)
	off()
	f.set(func() { f.info["MemoryLimit"] = true })
	if _, err := d.Statuses(called); err == nil {
		t.Error("a check that was called off gave an answer")
	}
	was := *d.problem.Load()
	d.assess(called, nil) // called off after Docker answered
	if now := d.problem.Load(); now == nil || *now != was {
		t.Error("a check that was called off decided something")
	}
	offers(t, d, "limits back", domain.AcceleratorCPU)
	awaitStatus(t, d, waits.ID, isReady)
}

// One container Docker can't describe is that workload's trouble, not the machine's.
func TestOneWorkloadThatCannotBeChecked(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	w := desired()
	if err := d.Run(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	f.set(func() { f.inspectFailures = 1 })
	all, err := d.Statuses(context.Background())
	if err != nil || len(all) != 1 || !isUnchecked(all[0]) {
		t.Fatalf("got %+v, %v; want it unchecked", all, err)
	}
	offers(t, d, "a working Docker", domain.AcceleratorCPU)
	awaitStatus(t, d, w.ID, isReady)
}

// A check after Docker comes back finds the GPUs anew, but failing to list them doesn't take them
// away while Docker can still use them.
func TestGPUsAfterDockerComesBack(t *testing.T) {
	d := newTestDriver(t, newFakeEngine(t), l40s)
	other := Device{ID: "GPU-b", Model: "NVIDIA L40S", MemoryMiB: 46068}
	for _, c := range []struct {
		when string
		gpus found
		want []Device
	}{
		{"listing them failed", found{nvidia: true}, []Device{l40s}},
		{"another was added", found{nvidia: true, devices: []Device{l40s, other}}, []Device{l40s, other}},
		{"the NVIDIA runtime was removed", found{}, nil},
	} {
		d.found(c.gpus)
		if got := d.gpus(); !slices.Equal(got, c.want) {
			t.Errorf("%s: GPUs %v, want %v", c.when, got, c.want)
		}
	}
}

// The API version is chosen again when Docker is replaced by a release that refuses the last one,
// whether anyone saw it stop or not.
func TestAnotherDockerRelease(t *testing.T) {
	for name, c := range map[string]struct{ newest, oldest, want string }{
		"an older one": {"1.41", "1.12", "/v1.41/info"},
		"a newer one":  {"1.52", "1.44", "/v1.47/info"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeEngine(t)
			if name == "a newer one" {
				f.apiVersion = "1.43"
			}
			d := newTestDriver(t, f)
			w := desired()
			if err := d.Run(context.Background(), w); err != nil {
				t.Fatal(err)
			}
			awaitStatus(t, d, w.ID, isReady)
			f.set(func() { f.apiVersion, f.minAPIVersion = c.newest, c.oldest })
			offers(t, d, "it refuses the last version")
			offers(t, d, "asked with another", domain.AcceleratorCPU)
			if got := d.engine.path("/info"); got != c.want {
				t.Errorf("path %s, want %s", got, c.want)
			}
			awaitStatus(t, d, w.ID, isReady)
		})
	}
}

// hangUp ends a request with no answer, as a Docker that has stopped does.
func hangUp(w http.ResponseWriter) {
	if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
		_ = conn.Close()
	}
}
