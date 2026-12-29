package agents_test

import (
	"context"
	"log/slog"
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

// A start gets further when it's at a step it hadn't been at, or has more of one than it last said.
// Going back and forth isn't progress, nor is starting a download over, but going on from there is (ADR-0049).
func TestProgressIsOnlyWhatGetsFurther(t *testing.T) {
	f := newFixture(t)
	w := f.place(t, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateProvisioning)
	ref := cluster.Ref{ID: w.ID, Kind: w.Kind, MachineID: f.machine.ID, State: w.State, Attempt: w.Attempt}
	clock := testutil.NewClock(testutil.T0)
	newHub := func() *agents.Hub {
		return agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: time.Millisecond, AllowSim: true}, slog.New(slog.DiscardHandler), clock.Now)
	}
	hub := newHub()
	sync := func(statuses ...protocol.Status) {
		t.Helper()
		clock.Advance(time.Minute)
		if _, err := hub.Conn(f.machine.ID).Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: statuses}); err != nil {
			t.Fatal(err)
		}
	}
	at := func(attempt int64, code protocol.Code, n int64) protocol.Status {
		return protocol.Status{ID: w.ID, Attempt: attempt, State: protocol.StateProgressing, Code: code, Progress: n}
	}
	var last time.Time
	check := func(what string, further bool) {
		t.Helper()
		if further {
			last = clock.Now()
		}
		if got := hub.LastProgress(ref); !got.Equal(last) {
			t.Errorf("%s: last progress is %v before now, want %v", what, clock.Now().Sub(got), clock.Now().Sub(last))
		}
	}

	check("before any report, the hub's start", true)
	sync()
	check("a report without it", false)
	sync(at(1, protocol.CodePullingImage, 0))
	check("the first report", true)
	sync(at(1, protocol.CodePullingImage, 0))
	check("nothing new", false)
	sync(at(1, protocol.CodePullingImage, 5))
	check("more of the image", true)
	sync(at(1, protocol.CodeFetchingModel, 0))
	check("the next step", true)
	sync(at(1, protocol.CodePullingImage, 5))
	check("back to a step it had been at", false)
	sync(at(1, protocol.CodeFetchingModel, 100))
	check("more of the model", true)
	sync(at(1, protocol.CodeFetchingModel, 40))
	check("less of it", false)
	sync(at(1, protocol.CodeFetchingModel, 40))
	check("as much as before", false)
	sync(at(1, protocol.CodeFetchingModel, 41))
	check("more again, having started over", true)
	sync(protocol.Status{ID: uuid.New(), Attempt: 1, State: protocol.StateProgressing, Code: protocol.CodePreparing}, at(1, protocol.CodeFetchingModel, 41))
	check("another it wasn't told to run", false)
	sync()
	check("its agent restarted, and hasn't found it yet", false)
	sync(at(1, protocol.CodeFetchingModel, 20))
	check("its agent found it again, further back", false)

	hub = newHub()
	check("a new control plane, before any report", true)
	sync(at(1, protocol.CodeFetchingModel, 50)) // it's told what to run only in the answer to this
	check("its first report to it, before it's told what to run", false)
	sync(at(1, protocol.CodeFetchingModel, 50))
	check("its first report since", true)

	ref.Attempt = 2
	last = clock.Now().Add(-2 * time.Minute) // when this hub started
	check("another attempt, before any report", false)
	sync(at(2, protocol.CodeFetchingModel, 10))
	check("one it wasn't told to run", false)
	ref.Attempt, ref.MachineID = 1, uuid.New()
	check("a machine that hasn't reported", false)
}

// Codes an agent makes up can't keep a start going, and aren't kept.
func TestMadeUpStepsArentProgress(t *testing.T) {
	f := newFixture(t)
	w := f.place(t, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateProvisioning)
	clock := testutil.NewClock(testutil.T0)
	hub := agents.New(f.st, testutil.Catalog(t), agents.Options{PollTimeout: time.Millisecond, AllowSim: true}, slog.New(slog.DiscardHandler), clock.Now)
	for range 20 {
		clock.Advance(time.Minute)
		if _, err := hub.Conn(f.machine.ID).Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version, Inventory: mac(),
			Statuses: []protocol.Status{{ID: w.ID, Attempt: 1, State: protocol.StateProgressing, Code: protocol.Code(uuid.NewString())}}}); err != nil {
			t.Fatal(err)
		}
	}
	last := hub.LastProgress(cluster.Ref{ID: w.ID, Kind: w.Kind, MachineID: f.machine.ID, State: w.State, Attempt: 1})
	if got := clock.Now().Sub(last); got != 18*time.Minute {
		t.Errorf("after 20 made-up steps, the last progress is %v ago; want only the first, once it was told to run, to count", got)
	}
}

// An endpoint that failed and restarts on its own keeps its download meanwhile, and one that doesn't
// keeps nothing (ADR-0049).
func TestADownloadIsKeptOnlyForARestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	restarting := f.place(t, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateProvisioning)
	failed := f.place(t, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateProvisioning)
	update := func(fn func(q store.Queries) error) {
		t.Helper()
		if err := f.st.InTx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	mode := func(id uuid.UUID) protocol.Mode {
		t.Helper()
		resp, err := f.hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac()})
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range resp.Workloads {
			if d.ID == id {
				return d.Mode
			}
		}
		return ""
	}
	for _, w := range []domain.Workload{restarting, failed} {
		update(func(q store.Queries) error {
			return q.UpdateWorkloadState(ctx, w.ID, domain.StateProvisioning, domain.StateFailed, testutil.T0)
		})
	}
	update(func(q store.Queries) error {
		return q.SetRestart(ctx, f.owner.ID, restarting.ID, domain.StateFailed, 1, testutil.T0.Add(time.Minute))
	})
	if got := mode(restarting.ID); got != protocol.ModePark {
		t.Errorf("waiting to restart: %q, want parked, which keeps its data", got)
	}
	if got := mode(failed.ID); got != protocol.ModeRemove {
		t.Errorf("failed for good: %q, want removed", got)
	}
	update(func(q store.Queries) error {
		return q.UpdateWorkloadState(ctx, restarting.ID, domain.StateFailed, domain.StatePending, testutil.T0)
	})
	if got := mode(restarting.ID); got != protocol.ModePark {
		t.Errorf("about to restart: %q, want parked", got)
	}
	update(func(q store.Queries) error {
		return q.UpdateWorkloadState(ctx, restarting.ID, domain.StatePending, domain.StateQueued, testutil.T0)
	})
	if got := mode(restarting.ID); got != protocol.ModePark {
		t.Errorf("waiting for a GPU to restart on: %q, want parked", got)
	}
}

// An endpoint that kept its download and then restarted on another machine is removed from the one it
// left. Nothing else a machine has and the store doesn't list there is touched.
func TestAnEndpointThatMovedIsRemovedWhereItWas(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	other := domain.Machine{ID: uuid.New(), TenantID: f.owner.ID, Name: "mini", Region: domain.RegionLocal, OS: "darwin", Arch: "arm64",
		CPUs: 11, MemoryMiB: 36 * 1024, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}
	theirs := domain.Machine{ID: uuid.New(), TenantID: f.guest.ID, Name: "theirs", Region: domain.RegionLocal, OS: "darwin", Arch: "arm64",
		CPUs: 11, MemoryMiB: 36 * 1024, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}
	if err := f.st.InTx(ctx, func(q store.Queries) error {
		if err := q.CreateMachine(ctx, other); err != nil {
			return err
		}
		return q.CreateMachine(ctx, theirs)
	}); err != nil {
		t.Fatal(err)
	}
	here := f.place(t, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateRunning)
	moved := f.placeOn(t, other, f.owner, domain.KindEndpoint, "apple-silicon-32gb", domain.StateRunning)
	notebook := f.placeOn(t, other, f.owner, domain.KindNotebook, "cpu-2c-8g", domain.StateRunning)
	foreign := f.placeOn(t, theirs, f.guest, domain.KindEndpoint, "apple-silicon-32gb", domain.StateRunning)
	unknown := uuid.New()
	var has []protocol.Status
	for _, id := range []uuid.UUID{here.ID, moved.ID, notebook.ID, foreign.ID, unknown} {
		has = append(has, protocol.Status{ID: id, Attempt: 1, State: protocol.StateStopped})
	}
	resp, err := f.hub.Conn(f.machine.ID).Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: mac(), Statuses: has})
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]protocol.Mode{}
	for _, d := range resp.Workloads {
		got[d.ID] = d.Mode
		if d.ID == moved.ID && (d.Runtime.Ref != "" || d.ModelURI != "") {
			t.Errorf("the endpoint to remove was described: %+v", d)
		}
	}
	if len(got) != 2 || got[here.ID] != protocol.ModeRun || got[moved.ID] != protocol.ModeRemove {
		t.Errorf("told %v; want %s to run, %s removed, and nothing about the others", got, here.ID, moved.ID)
	}
}
