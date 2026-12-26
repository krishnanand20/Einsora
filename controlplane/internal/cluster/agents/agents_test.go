package agents_test

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

type fixture struct {
	st      store.Store
	hub     *agents.Hub
	machine domain.Machine
	owner   domain.Tenant
	guest   domain.Tenant
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	st := testutil.SeededStore(t)
	ctx := context.Background()
	m, err := agents.RegisterLocal(ctx, st, uuid.Nil, "internal", "studio", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{st: st, machine: m}
	_ = st.InTx(ctx, func(q store.Queries) error {
		f.owner, _ = q.TenantBySlug(ctx, "internal")
		f.guest, _ = q.TenantBySlug(ctx, "acme")
		return nil
	})
	f.hub = agents.New(st, testutil.Catalog(t), agents.Options{PollTimeout: 50 * time.Millisecond, AllowSim: true},
		slog.New(slog.DiscardHandler), nil)
	return f
}

// mac is a 36 GB Apple Silicon Mac's report with the sim driver.
func mac() *protocol.Inventory {
	return &protocol.Inventory{OS: "darwin", Arch: "arm64", CPUs: 11, MemoryMiB: 36 * 1024,
		Accelerators: []domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M3 Pro", Count: 1, MemoryMiB: 36 * 1024}},
		UsableCPUs:   9, UsableMemoryMiB: 27 * 1024,
		Drivers: []protocol.Driver{{Name: domain.DriverSim, Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple, domain.AcceleratorCPU}}}}
}

// place stores a workload placed on the fixture's machine, in state.
func (f fixture) place(t *testing.T, tenant domain.Tenant, kind domain.WorkloadKind, class string, state domain.State) domain.Workload {
	t.Helper()
	return f.placeOn(t, f.machine, tenant, kind, class, state)
}

func (f fixture) placeOn(t *testing.T, m domain.Machine, tenant domain.Tenant, kind domain.WorkloadKind, class string, state domain.State) domain.Workload {
	t.Helper()
	ctx := context.Background()
	image := map[domain.WorkloadKind]string{domain.KindNotebook: "pytorch-notebook", domain.KindEndpoint: "openai-endpoint", domain.KindVM: "ubuntu-24.04"}[kind]
	w := domain.Workload{ID: uuid.New(), TenantID: tenant.ID, Name: "w", Kind: kind, State: domain.StatePending, ImageID: image,
		GPUClass: class, GPUCount: 1, Params: map[string]string{domain.ParamModelURI: "hf://Qwen/Qwen2.5-0.5B-Instruct"},
		CreatedBy: "test", CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal}
	err := f.st.InTx(ctx, func(q store.Queries) error {
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		driver := domain.DriverSim
		if tenant.ID != m.TenantID {
			driver = domain.DriverMacOSVZ
		}
		if err := q.SetPlacement(ctx, w.ID, class, m.ID, driver); err != nil {
			return err
		}
		w.PlacedClass, w.MachineID, w.Driver = class, m.ID, driver
		w.Attempt++ // as SetPlacement counts it
		if state != domain.StatePending {
			w.State = state
			return q.UpdateWorkloadState(ctx, w.ID, domain.StatePending, state, testutil.T0)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// A VM is described with the size of its root disk, which its driver enforces (ADR-0045).
func TestAVMIsDescribedWithItsDisk(t *testing.T) {
	f := newFixture(t)
	vm := f.place(t, f.owner, domain.KindVM, "cpu-2c-4g", domain.StateProvisioning)
	resp, err := f.hub.Conn(f.machine.ID).Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Workloads) != 1 || resp.Workloads[0].ID != vm.ID || resp.Workloads[0].DiskGiB != 40 ||
		resp.Workloads[0].Kind != domain.KindVM || resp.Workloads[0].Accelerator != domain.AcceleratorCPU || resp.Workloads[0].Devices != 0 {
		t.Errorf("desired = %+v", resp.Workloads)
	}
}

func TestSyncSendsDesiredStateFromTheStore(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	running := f.place(t, f.owner, domain.KindNotebook, "apple-silicon-32gb", domain.StateProvisioning)
	stopped := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateStopping)
	stoppedEndpoint := f.place(t, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateStopping)
	deleting := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateDeleting)

	resp, err := f.hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
	if err != nil {
		t.Fatal(err)
	}
	modes := map[uuid.UUID]protocol.Desired{}
	for _, d := range resp.Workloads {
		modes[d.ID] = d
	}
	for id, want := range map[uuid.UUID]protocol.Mode{
		running.ID: protocol.ModeRun, stopped.ID: protocol.ModePark, stoppedEndpoint.ID: protocol.ModeRemove, deleting.ID: protocol.ModeRemove,
	} {
		if got := modes[id].Mode; got != want {
			t.Errorf("workload %s: mode %q, want %q", id, got, want)
		}
	}
	d := modes[running.ID]
	if d.Driver != domain.DriverSim || d.Accelerator != domain.AcceleratorApple || d.Devices != 1 || d.VCPUs != 6 ||
		d.MemoryMiB != 24*1024 || d.Runtime.Ref != "jupyterlab-pytorch-mps" || d.StrongIsolation {
		t.Errorf("desired = %+v", d)
	}
	if d.DiskGiB != 0 {
		t.Errorf("a notebook was given a root disk of %d GiB", d.DiskGiB)
	}
	if resp.SendInventory {
		t.Error("the inventory was sent; the hub mustn't ask again")
	}

	// The inventory is recorded on the machine, never its owner, name, or region.
	_ = f.st.InTx(ctx, func(q store.Queries) error {
		m, err := q.MachineByID(ctx, f.machine.ID)
		if err != nil || m.CPUs != 11 || m.MemoryMiB != 36*1024 || len(m.Accelerators) != 1 || m.LastSeenAt.IsZero() ||
			m.TenantID != f.machine.TenantID || m.Region != domain.RegionLocal {
			t.Errorf("machine after the first sync = %+v, %v", m, err)
		}
		return nil
	})
}

// A workload that isn't the machine owner's is marked as needing strong isolation, so the agent
// checks the driver too.
func TestGuestsNeedStrongIsolation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := domain.Machine{ID: uuid.New(), TenantID: f.owner.ID, Name: "pool-mac", Region: domain.RegionLocal, OS: "darwin",
		Arch: "arm64", Sharing: domain.SharingCommunity, CreatedAt: testutil.T0}
	if err := f.st.InTx(ctx, func(q store.Queries) error { return q.CreateMachine(ctx, pool) }); err != nil {
		t.Fatal(err)
	}
	guests := f.placeOn(t, pool, f.guest, domain.KindVM, "apple-silicon-32gb", domain.StateProvisioning)
	owners := f.placeOn(t, pool, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateProvisioning)
	resp, err := f.hub.Conn(pool.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range resp.Workloads {
		if want := d.ID == guests.ID; d.StrongIsolation != want || (d.ID != guests.ID && d.ID != owners.ID) {
			t.Errorf("workload %s: strong isolation %v, want %v", d.ID, d.StrongIsolation, want)
		}
	}
}

func TestInventoryIsCheckedAndDriversFiltered(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	bad := mac()
	bad.UsableMemoryMiB = bad.MemoryMiB + 1
	if _, err := f.hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: bad}); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.hub.Capacity(ctx); len(c.Machines) != 0 {
		t.Error("more usable memory than the machine has was accepted")
	}
	if _, err := f.hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: 99}); err == nil {
		t.Error("another protocol version was accepted")
	}

	noSim := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: 10 * time.Millisecond}, slog.New(slog.DiscardHandler), nil)
	inv := mac()
	inv.Drivers = append(inv.Drivers, protocol.Driver{Name: "made-up", Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple}},
		protocol.Driver{Name: domain.DriverMacOSNative, Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple, domain.AcceleratorNVIDIA}})
	if _, err := noSim.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: inv}); err != nil {
		t.Fatal(err)
	}
	c, _ := noSim.Capacity(ctx)
	if len(c.Machines) != 1 || len(c.Machines[0].Drivers) != 1 || c.Machines[0].Drivers[0].Name != domain.DriverMacOSNative ||
		len(c.Machines[0].Drivers[0].Accelerators) != 1 {
		t.Fatalf("capacity = %+v; want only macos-native, with only the accelerators it can use", c.Machines)
	}
	if c.Classes != nil || c.Machines[0].Devices["apple-silicon-32gb"] != 1 || c.Machines[0].VCPUs != 9 {
		t.Errorf("capacity = %+v; want the Mac's GPU as apple-silicon-32gb and its usable CPUs", c)
	}
}

func TestMachinesInOtherRegionsAreRefused(t *testing.T) {
	f := newFixture(t)
	other := agents.New(f.st, testutil.Catalog(t), agents.Options{Region: "eu-fra-1"}, slog.New(slog.DiscardHandler), nil)
	_, err := other.Conn(f.machine.ID).Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
	if code, _ := domain.CodeOf(err); code != domain.CodeForbidden {
		t.Errorf("a machine syncing with another region's control plane: %v", err)
	}
}

// An up-to-date agent waits for a change, and a nudge answers it at once.
func TestSyncWaitsForAChange(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hub := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: 5 * time.Second, AllowSim: true}, slog.New(slog.DiscardHandler), nil)
	conn := hub.Conn(f.machine.ID)
	first, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan protocol.SyncResponse)
	go func() {
		resp, _ := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Generation: first.Generation})
		done <- resp
	}()
	select {
	case <-done:
		t.Fatal("an up-to-date agent was answered without a change")
	case <-time.After(100 * time.Millisecond):
	}
	w := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateProvisioning)
	_ = hub.Run(ctx, cluster.Spec{Workload: w})
	select {
	case resp := <-done:
		if resp.Generation == first.Generation || len(resp.Workloads) != 1 {
			t.Errorf("after a nudge: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a nudge didn't wake the waiting agent")
	}
}

func TestObserveSaysWhatTheAgentReported(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var ws []domain.Workload
	for range 4 {
		ws = append(ws, f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateProvisioning))
	}
	ready, failed, odd, missing := ws[0], ws[1], ws[2], ws[3]
	ref := func(w domain.Workload) cluster.Ref {
		return cluster.Ref{ID: w.ID, Kind: w.Kind, MachineID: f.machine.ID, State: w.State, Attempt: w.Attempt}
	}

	if obs, reason, _ := f.hub.Observe(ctx, ref(ready)); obs != cluster.ObservedUnknown || reason != "" {
		t.Errorf("before the machine syncs, just after a restart: %s %q; want unknown, with nothing to say yet", obs, reason)
	}
	conn := f.hub.Conn(f.machine.ID)
	first, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
	if err != nil {
		t.Fatal(err)
	}
	if obs, _, _ := f.hub.Observe(ctx, ref(missing)); obs != cluster.ObservedProgressing {
		t.Errorf("before the agent applied its run: %s; want progressing, not absent", obs)
	}
	_, err = conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Generation: first.Generation, Applied: first.Generation,
		Statuses: []protocol.Status{
			{ID: ready.ID, Attempt: 1, State: protocol.StateReady},
			{ID: failed.ID, Attempt: 1, State: protocol.StateFailed, Code: protocol.CodeOutOfMemory},
			{ID: odd.ID, Attempt: 1, State: "exploded", Code: "rm -rf / at t-acme"},
		}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		w      domain.Workload
		obs    cluster.Observed
		reason string
	}{
		{ready, cluster.ObservedReady, ""},
		{failed, cluster.ObservedFailed, "it ran out of memory"},
		{odd, cluster.ObservedFailed, "its machine reported a problem"},
		{missing, cluster.ObservedAbsent, ""},
	} {
		want := tt
		obs, reason, err := f.hub.Observe(ctx, ref(tt.w))
		if err != nil || obs != want.obs || reason != want.reason {
			t.Errorf("Observe = %s %q %v; want %s %q", obs, reason, err, want.obs, want.reason)
		}
	}
	// A report about what the store no longer expects isn't the answer: after the workload is
	// stopped, its "ready" doesn't answer the stop.
	stopping := ready
	stopping.State = domain.StateStopping
	if obs, _, _ := f.hub.Observe(ctx, ref(stopping)); obs != cluster.ObservedProgressing {
		t.Errorf("a report about running, read for a stop: %s; want progressing", obs)
	}
	if obs, _, _ := f.hub.Observe(ctx, cluster.Ref{ID: ready.ID}); obs != cluster.ObservedAbsent {
		t.Errorf("a workload never placed on a machine: %s; want absent", obs)
	}
	if got := protocol.Reason("rm -rf / at t-acme"); got != "its machine reported a problem" {
		t.Errorf("an unknown code's reason = %q; an agent's words never reach a timeline", got)
	}
}

// A machine's agent that stops syncing goes offline: it isn't offered for placement, and its
// workloads read as unknown, not absent.
func TestOfflineMachines(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	clock := testutil.NewClock(testutil.T0)
	hub := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: time.Millisecond, OfflineAfter: time.Minute, AllowSim: true},
		slog.New(slog.DiscardHandler), clock.Now)
	if _, err := hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()}); err != nil {
		t.Fatal(err)
	}
	if c, _ := hub.Capacity(ctx); len(c.Machines) != 1 {
		t.Fatalf("online: %+v", c)
	}
	clock.Advance(2 * time.Minute)
	if c, _ := hub.Capacity(ctx); len(c.Machines) != 0 {
		t.Errorf("offline machine offered: %+v", c)
	}
	if obs, reason, _ := hub.Observe(ctx, cluster.Ref{ID: uuid.New(), MachineID: f.machine.ID}); obs != cluster.ObservedUnknown || reason != agents.Offline {
		t.Errorf("offline: %s %q", obs, reason)
	}
	// Gone too long: its workloads aren't running, so they mustn't stay running and accounted.
	clock.Advance(10 * time.Minute)
	if obs, reason, _ := hub.Observe(ctx, cluster.Ref{ID: uuid.New(), MachineID: f.machine.ID}); obs != cluster.ObservedFailed ||
		reason != "its machine has been offline for over 10m0s" {
		t.Errorf("lost: %s %q", obs, reason)
	}
}

// Right after a restart, while machines reconnect, the backend says it's settling, so nothing is
// queued for a machine that's about to come back.
func TestCapacitySettlesAfterARestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	clock := testutil.NewClock(testutil.T0)
	hub := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: time.Millisecond, AllowSim: true}, slog.New(slog.DiscardHandler), clock.Now)
	if c, _ := hub.Capacity(ctx); !c.Settling {
		t.Error("just started, with the machine not yet back: want settling")
	}
	if _, err := hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()}); err != nil {
		t.Fatal(err)
	}
	if c, _ := hub.Capacity(ctx); c.Settling || len(c.Machines) != 1 {
		t.Errorf("every machine is back: %+v", c)
	}
	quiet := agents.New(f.st, testutil.Catalog(t), agents.Options{}, slog.New(slog.DiscardHandler), clock.Now)
	clock.Advance(time.Minute)
	if c, _ := quiet.Capacity(ctx); c.Settling {
		t.Error("still settling after the reconnect window")
	}
}

// An agent's report must fit its machine: GPU counts decide who shares nothing, so they're never
// taken on trust.
func TestInventoryMustFitTheMachine(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for name, change := range map[string]func(*protocol.Inventory){
		"two Apple GPUs":           func(inv *protocol.Inventory) { inv.Accelerators[0].Count = 2 },
		"an Apple GPU on Linux":    func(inv *protocol.Inventory) { inv.OS = "linux" },
		"more GPU memory than RAM": func(inv *protocol.Inventory) { inv.Accelerators[0].MemoryMiB = inv.MemoryMiB + 1 },
		"an NVIDIA GPU on a Mac": func(inv *protocol.Inventory) {
			inv.Accelerators = append(inv.Accelerators, domain.Accelerator{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA L40S", Count: 1})
		},
	} {
		hub := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: time.Millisecond, AllowSim: true}, slog.New(slog.DiscardHandler), nil)
		inv := mac()
		change(inv)
		// Refused, but the machine still gets its desired state, so stops and removals reach it;
		// it isn't placeable, and it's asked for a report again.
		resp, err := hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: inv})
		if err != nil || !resp.SendInventory {
			t.Errorf("%s: %+v, %v; want desired state and a request for a new report", name, resp, err)
		}
		if c, _ := hub.Capacity(ctx); len(c.Machines) != 0 {
			t.Errorf("%s: the machine is offered for placement", name)
		}
	}
	// A driver for another OS is dropped.
	inv := mac()
	inv.Drivers = append(inv.Drivers, protocol.Driver{Name: domain.DriverDocker, Accelerators: []domain.AcceleratorKind{domain.AcceleratorCPU}})
	if _, err := f.hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: inv}); err != nil {
		t.Fatal(err)
	}
	c, _ := f.hub.Capacity(ctx)
	for _, d := range c.Machines[0].Drivers {
		if d.Name == domain.DriverDocker {
			t.Error("docker was accepted on a Mac")
		}
	}
}

func TestRegisterLocal(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	again, err := agents.RegisterLocal(ctx, f.st, uuid.Nil, "internal", "studio", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil || again.ID != f.machine.ID {
		t.Errorf("registering again = %+v, %v; want the same machine", again, err)
	}
	if _, err := agents.RegisterLocal(ctx, f.st, uuid.Nil, "internal", "studio", "darwin", "arm64", "eu-fra-1", testutil.T0); err == nil {
		t.Error("a machine moved region")
	}
	if _, err := agents.RegisterLocal(ctx, f.st, uuid.Nil, "nobody", "studio", "darwin", "arm64", domain.RegionLocal, testutil.T0); !domain.IsNotFound(err) {
		t.Errorf("an owner tenant that doesn't exist: %v; want not found", err)
	}
	if f.machine.Sharing != domain.SharingPrivate {
		t.Errorf("a registered machine is %s; machines are private by default", f.machine.Sharing)
	}

	// Once its ID is known, the machine is found by ID: a new hostname is only a new label, never
	// a new, empty machine whose agent would think its workloads were gone.
	renamed, err := agents.RegisterLocal(ctx, f.st, f.machine.ID, "internal", "studio-on-wifi", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil || renamed.ID != f.machine.ID {
		t.Errorf("after a hostname change = %+v, %v; want the same machine", renamed, err)
	}
	if _, err := agents.RegisterLocal(ctx, f.st, f.machine.ID, "acme", "studio", "darwin", "arm64", domain.RegionLocal, testutil.T0); err == nil {
		t.Error("the machine's owner changed")
	}
	if _, err := agents.RegisterLocal(ctx, f.st, f.machine.ID, "internal", "studio", "darwin", "arm64", "eu-fra-1", testutil.T0); err == nil {
		t.Error("the machine moved region")
	}
	fresh := uuid.New() // an ID from a database that was replaced
	if m, err := agents.RegisterLocal(ctx, f.st, fresh, "internal", "laptop", "darwin", "arm64", domain.RegionLocal, testutil.T0); err != nil || m.ID != fresh {
		t.Errorf("a saved ID this database doesn't have = %+v, %v; want it registered with that ID", m, err)
	}
}

// A standby that takes over late gives machines the reconnect window from when it starts leading,
// not from when its process started: it doesn't read their absence as their being lost.
func TestALateLeaderLetsMachinesReconnect(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	clock := testutil.NewClock(testutil.T0)
	hub := agents.New(f.st, testutil.Catalog(t), agents.Options{AllowSim: true}, slog.New(slog.DiscardHandler), clock.Now)
	clock.Advance(time.Hour) // standing by
	hub.Lead()
	if obs, reason, _ := hub.Observe(ctx, cluster.Ref{ID: uuid.New(), MachineID: f.machine.ID}); obs != cluster.ObservedUnknown || reason != "" {
		t.Errorf("just after taking over: %s %q; want unknown, deciding nothing", obs, reason)
	}
	if c, _ := hub.Capacity(ctx); !c.Settling {
		t.Error("just after taking over, before the machine reconnects: want settling")
	}
}

// A refused report waits for a change like any other sync, instead of being asked for again at
// once in a tight loop.
func TestRefusedReportsDontSpin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hub := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: 200 * time.Millisecond, AllowSim: true}, slog.New(slog.DiscardHandler), nil)
	bad := mac()
	bad.Accelerators[0].Count = 2
	first, err := hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: bad})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Generation: first.Generation, Inventory: bad}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("an up-to-date agent with a refused report was answered after %s; want it to wait", took)
	}
}

// A status from before the agent applied a workload's latest change isn't the answer: an old
// failure doesn't fail a restart.
func TestStaleStatusesAreNotTheAnswer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateProvisioning)
	conn := f.hub.Conn(f.machine.ID)
	failed := []protocol.Status{{ID: w.ID, Attempt: w.Attempt, State: protocol.StateFailed, Code: protocol.CodeExited}}
	resp, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: failed})
	if err != nil {
		t.Fatal(err)
	}
	ref := cluster.Ref{ID: w.ID, Kind: w.Kind, MachineID: f.machine.ID, State: w.State, Attempt: w.Attempt}
	if obs, _, _ := f.hub.Observe(ctx, ref); obs != cluster.ObservedProgressing {
		t.Errorf("before the agent applied the run: %s; want progressing", obs)
	}
	if _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Generation: resp.Generation, Applied: resp.Generation, Statuses: failed}); err != nil {
		t.Fatal(err)
	}
	if obs, reason, _ := f.hub.Observe(ctx, ref); obs != cluster.ObservedFailed || reason != "it exited unexpectedly" {
		t.Errorf("after the agent applied it: %s %q; want the failure", obs, reason)
	}
	// A status about an earlier attempt doesn't answer this one, even once applied.
	earlier := []protocol.Status{{ID: w.ID, Attempt: w.Attempt - 1, State: protocol.StateFailed, Code: protocol.CodeExited}}
	if _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Generation: resp.Generation, Applied: resp.Generation, Statuses: earlier}); err != nil {
		t.Fatal(err)
	}
	if obs, _, _ := f.hub.Observe(ctx, ref); obs != cluster.ObservedProgressing {
		t.Errorf("a failure from an earlier attempt: %s; want progressing", obs)
	}
}

// fakeRelay is a machine's relay connection: it records what it was asked to reach.
type fakeRelay struct {
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	dialed []uuid.UUID
}

func newFakeRelay() *fakeRelay { return &fakeRelay{done: make(chan struct{})} }

func (r *fakeRelay) Dial(_ context.Context, id uuid.UUID) (net.Conn, error) {
	r.mu.Lock()
	r.dialed = append(r.dialed, id)
	r.mu.Unlock()
	c, other := net.Pipe()
	_ = other.Close()
	return c, nil
}
func (r *fakeRelay) Done() <-chan struct{} { return r.done }
func (r *fakeRelay) Close() error          { r.once.Do(func() { close(r.done) }); return nil }

// The access proxy reaches a ready workload only through the machine the store placed it on, and
// only one that machine was told to run: the in-process agent's at its Unix socket (ADR-0017),
// another machine's through its relay, with the token its agent reported, never its socket
// (ADR-0035).
func TestTargets(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateRunning)
	parked := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateStopped)
	dir, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "jupyter.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	report := func(local bool, sts ...protocol.Status) {
		t.Helper()
		req := protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: sts}
		var err error
		if local {
			_, err = f.hub.Conn(f.machine.ID).Sync(ctx, req)
		} else {
			_, err = f.hub.Sync(ctx, f.machine.ID, req)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	ready := protocol.Status{ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: sock, Token: "t0ken"}}
	claimed := protocol.Status{ID: parked.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: sock, Token: "t0ken"}}
	reachable := func(machine, id uuid.UUID) bool {
		t.Helper()
		_, _, ok := f.hub.Target(machine, id)
		return ok
	}

	overSSH := func(machine, id uuid.UUID) bool {
		t.Helper()
		_, ok := f.hub.SSH(machine, id)
		return ok
	}

	report(true, ready, claimed)
	token, dial, ok := f.hub.Target(f.machine.ID, w.ID)
	if !ok || token != "t0ken" {
		t.Fatalf("the local agent's ready workload: %q %v", token, ok)
	}
	if c, err := dial(ctx); err != nil {
		t.Errorf("dialing its socket: %v", err)
	} else {
		_ = c.Close()
	}
	if overSSH(f.machine.ID, w.ID) {
		t.Error("a web server was reached as a VM's sshd")
	}
	if reachable(uuid.New(), w.ID) {
		t.Error("reached through another machine")
	}
	if reachable(f.machine.ID, parked.ID) {
		t.Error("reached a workload its machine was told to park, because its agent said it was ready")
	}
	if reachable(f.machine.ID, uuid.New()) {
		t.Error("reached a workload the agent never reported")
	}
	for name, st := range map[string]protocol.Status{
		"a relative socket": {ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: "run/jupyter.sock", Token: "t0ken"}},
		"an unclean socket": {ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: "/Users/o/../x.sock", Token: "t0ken"}},
		"a socket too long": {ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: "/" + strings.Repeat("a", 103), Token: "t0ken"}},
		"no token":          {ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: sock}},
		"not ready":         {ID: w.ID, Attempt: 1, State: protocol.StateProgressing, Access: &protocol.Access{Socket: sock, Token: "t0ken"}},
	} {
		report(true, st)
		if reachable(f.machine.ID, w.ID) {
			t.Errorf("%s: reachable", name)
		}
		if name != "no token" && overSSH(f.machine.ID, w.ID) {
			t.Errorf("%s: reachable over SSH", name)
		}
	}

	// Another machine: only through its relay, never at the socket it names.
	report(false, ready)
	if reachable(f.machine.ID, w.ID) {
		t.Error("a remote machine's workload without a relay was reachable")
	}
	first, second := newFakeRelay(), newFakeRelay()
	f.hub.Relay(f.machine.ID, first)
	token, dial, ok = f.hub.Target(f.machine.ID, w.ID)
	if !ok || token != "t0ken" {
		t.Fatalf("through the relay: %q %v", token, ok)
	}
	if c, err := dial(ctx); err != nil || len(first.dialed) != 1 || first.dialed[0] != w.ID {
		t.Errorf("dialing through the relay: %v, asked for %v", err, first.dialed)
	} else {
		_ = c.Close()
	}
	f.hub.Relay(f.machine.ID, second) // the agent connected again
	select {
	case <-first.Done():
	default:
		t.Error("a replaced relay wasn't closed")
	}
	_, dial, _ = f.hub.Target(f.machine.ID, w.ID)
	if c, err := dial(ctx); err != nil || len(second.dialed) != 1 {
		t.Errorf("dialing through the new relay: %v", err)
	} else {
		_ = c.Close()
	}
	_ = second.Close()
	if reachable(f.machine.ID, w.ID) {
		t.Error("reachable through an ended relay")
	}
}

// A VM's way in has no token, as its sshd checks the user's key itself (ADR-0046): the access proxy
// reaches it for SSH, and never for the web, on the machine the store placed it on, and only while it's
// ready there.
func TestSSHTargets(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	vm := f.place(t, f.owner, domain.KindVM, "cpu-2c-4g", domain.StateRunning)
	parked := f.place(t, f.owner, domain.KindVM, "cpu-2c-4g", domain.StateStopped)
	dir, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "ssh.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	at := func(id uuid.UUID, state protocol.State, socket string) protocol.Status {
		return protocol.Status{ID: id, Attempt: 1, State: state, Access: &protocol.Access{Socket: socket}}
	}
	report := func(conn protocol.Conn, sts ...protocol.Status) {
		t.Helper()
		if _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: sts}); err != nil {
			t.Fatal(err)
		}
	}
	unreachable := func(what string, machine, id uuid.UUID) {
		t.Helper()
		if _, ok := f.hub.SSH(machine, id); ok {
			t.Errorf("%s: reachable over SSH", what)
		}
		if _, _, ok := f.hub.Target(machine, id); ok {
			t.Errorf("%s: reachable as a web server", what)
		}
	}

	local := f.hub.Conn(f.machine.ID)
	report(local, at(vm.ID, protocol.StateReady, sock), at(parked.ID, protocol.StateReady, sock))
	dial, ok := f.hub.SSH(f.machine.ID, vm.ID)
	if !ok {
		t.Fatal("the local agent's ready VM isn't reachable")
	}
	if c, err := dial(ctx); err != nil {
		t.Errorf("dialing its socket: %v", err)
	} else {
		_ = c.Close()
	}
	if _, _, ok := f.hub.Target(f.machine.ID, vm.ID); ok {
		t.Error("a VM's sshd was reached as a web server")
	}
	unreachable("through another machine", uuid.New(), vm.ID)
	unreachable("a VM its machine was told to park", f.machine.ID, parked.ID)
	report(local, at(vm.ID, protocol.StateReady, "run/ssh.sock"))
	unreachable("at a relative socket", f.machine.ID, vm.ID)
	report(local, at(vm.ID, protocol.StateProgressing, sock))
	unreachable("while it starts", f.machine.ID, vm.ID)

	// Another machine's: through its relay, never at the socket it names.
	if _, err := f.hub.Sync(ctx, f.machine.ID, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(),
		Statuses: []protocol.Status{at(vm.ID, protocol.StateReady, sock)}}); err != nil {
		t.Fatal(err)
	}
	unreachable("on another machine without a relay", f.machine.ID, vm.ID)
	relay := newFakeRelay()
	f.hub.Relay(f.machine.ID, relay)
	if dial, ok = f.hub.SSH(f.machine.ID, vm.ID); !ok {
		t.Fatal("not reachable through its machine's relay")
	}
	if c, err := dial(ctx); err != nil || len(relay.dialed) != 1 || relay.dialed[0] != vm.ID {
		t.Errorf("dialing through the relay: %v, asked for %v", err, relay.dialed)
	} else {
		_ = c.Close()
	}
}

// A machine's relays replacing one another while the access proxy uses them (ADR-0035): each new
// one closes the one it replaced, so one stays open, and that one stays the machine's while the
// ones it replaced end.
func TestRelaysReplacedWhileInUse(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateRunning)
	ready := protocol.Status{ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Token: "t0ken"}}
	if _, err := f.hub.Sync(ctx, f.machine.ID, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: []protocol.Status{ready}}); err != nil {
		t.Fatal(err)
	}
	relays := make([]*fakeRelay, 50)
	for i := range relays {
		relays[i] = newFakeRelay()
	}
	var wg sync.WaitGroup
	for _, r := range relays {
		wg.Go(func() { f.hub.Relay(f.machine.ID, r) })
	}
	for range 4 {
		wg.Go(func() {
			for range 50 {
				if _, dial, ok := f.hub.Target(f.machine.ID, w.ID); ok {
					if c, err := dial(ctx); err == nil {
						_ = c.Close()
					}
				}
			}
		})
	}
	wg.Wait()
	var open []*fakeRelay
	for _, r := range relays {
		select {
		case <-r.Done():
		default:
			open = append(open, r)
		}
	}
	if len(open) != 1 {
		t.Fatalf("%d relays open after they replaced one another; want 1", len(open))
	}
	last := open[0]
	dialed := func() int { last.mu.Lock(); defer last.mu.Unlock(); return len(last.dialed) }
	for deadline := time.Now().Add(100 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		before := dialed()
		_, dial, ok := f.hub.Target(f.machine.ID, w.ID)
		if !ok {
			t.Fatal("the machine's relay was forgotten when the ones it replaced ended")
		}
		if c, err := dial(ctx); err != nil || dialed() != before+1 {
			t.Fatalf("dialing went elsewhere than the open relay: %v", err)
		} else {
			_ = c.Close()
		}
	}
	_ = last.Close()
	if _, _, ok := f.hub.Target(f.machine.ID, w.ID); ok {
		t.Error("reachable once the last relay ended")
	}
}

// A ready workload on another machine counts as cut off once that machine's relay has been gone for
// 20 seconds (ADR-0035), however it went or if it never connected, and as reachable again as soon as
// it's back. Nothing is said while machines reconnect after the hub starts or a new leader takes
// over, about a machine that's offline, about workloads that aren't ready or that the machine
// wasn't told to run, or about the agent in this process's workloads.
func TestReachable(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	clock := testutil.NewClock(testutil.T0)
	newHub := func() *agents.Hub {
		return agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: 50 * time.Millisecond, AllowSim: true},
			slog.New(slog.DiscardHandler), clock.Now)
	}
	hub := newHub()
	w := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateRunning)
	parked := f.place(t, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateStopped)
	ready := protocol.Status{ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Token: "t0ken"}}
	report := func(h *agents.Hub, sts ...protocol.Status) {
		t.Helper()
		if _, err := h.Sync(ctx, f.machine.ID, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: sts}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(h *agents.Hub, what string, of domain.Workload, wantReachable, wantTracked bool) {
		t.Helper()
		ref := cluster.Ref{ID: of.ID, Kind: of.Kind, MachineID: of.MachineID, State: of.State, Attempt: of.Attempt}
		if reachable, tracked := h.Reachable(ref); reachable != wantReachable || tracked != wantTracked {
			t.Errorf("%s: reachable %v, tracked %v; want %v, %v", what, reachable, tracked, wantReachable, wantTracked)
		}
	}

	report(hub, ready)
	check(hub, "while machines reconnect after the hub starts", w, false, false)
	clock.Advance(46 * time.Second)
	report(hub, ready)
	check(hub, "its relay never connected", w, false, true)
	r := newFakeRelay()
	hub.Relay(f.machine.ID, r)
	check(hub, "connected", w, true, true)
	_ = r.Close()
	check(hub, "just dropped", w, true, true)
	for deadline := time.Now().Add(5 * time.Second); !agents.RelayEnded(hub, f.machine.ID); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the hub never noted the relay ended")
		}
	}
	clock.Advance(19 * time.Second)
	report(hub, ready)
	check(hub, "gone 19 seconds", w, true, true)
	clock.Advance(2 * time.Second)
	report(hub, ready)
	check(hub, "gone 21 seconds", w, false, true)
	hub.Relay(f.machine.ID, newFakeRelay())
	check(hub, "back", w, true, true)
	hub.Lead()
	check(hub, "while machines reconnect to a new leader", w, false, false)
	clock.Advance(46 * time.Second)
	report(hub, ready)
	check(hub, "the new leader's", w, true, true)

	for what, st := range map[string]protocol.Status{
		"not ready": {ID: w.ID, Attempt: 1, State: protocol.StateProgressing, Access: &protocol.Access{Token: "t0ken"}},
		"no way in": {ID: w.ID, Attempt: 1, State: protocol.StateReady},
	} {
		report(hub, st)
		check(hub, what, w, false, false)
	}
	report(hub, protocol.Status{ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{}})
	check(hub, "a VM, whose way in has no token", w, true, true)
	report(hub, ready, protocol.Status{ID: parked.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Token: "t0ken"}})
	check(hub, "a workload its machine was told to park", parked, false, false)
	clock.Advance(46 * time.Second)
	check(hub, "its machine offline", w, false, false)
	if _, err := hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(),
		Statuses: []protocol.Status{{ID: w.ID, Attempt: 1, State: protocol.StateReady, Access: &protocol.Access{Socket: "/tmp/w.sock", Token: "t0ken"}}}}); err != nil {
		t.Fatal(err)
	}
	check(hub, "the agent in this process", w, false, false)

	// An agent that first syncs once the hub has settled has as long to connect its relay.
	late := newHub()
	clock.Advance(46 * time.Second)
	report(late, ready)
	check(late, "an agent that just started", w, true, true)
	clock.Advance(21 * time.Second)
	report(late, ready)
	check(late, "an agent whose relay never connected", w, false, true)
}
