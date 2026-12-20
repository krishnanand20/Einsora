package controller_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/controller"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// Replicas that restart on their own (ADR-0040).

func (h *harness) workload(p domain.Principal, w domain.Workload) domain.Workload {
	h.t.Helper()
	got, err := h.svc.GetWorkload(context.Background(), p, w.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return got
}

// failNext makes w fail when it's next observed. Failing removes it from the runtime, and with it
// what was forced, so each failure is forced again.
func (h *harness) failNext(w domain.Workload) {
	h.backend.SetObserved(w.ID, cluster.ObservedFailed)
}

// A replica that fails while it runs starts again on its own after a while, as a new attempt.
func TestFailedReplicaRestartsOnItsOwn(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2})
	p := testutil.Internal
	e := h.launchEndpoint(p, 2)
	h.reconcile()
	two := h.members(p, e)[2]
	h.placedOn(two, domain.StateRunning, "l40s-48gb")
	h.failNext(two)
	h.reconcile()
	got := h.workload(p, two)
	if got.State != domain.StateFailed || got.Restarts != 1 || !got.RestartAt.Equal(h.clock.Now().Add(10*time.Second)) {
		t.Fatalf("after failing: %s, restart %d at %v; want failed, restart 1 in 10s", got.State, got.Restarts, got.RestartAt)
	}
	h.reconcile()
	h.expect(p, two.ID, domain.StateFailed) // not yet
	h.clock.Advance(10 * time.Second)
	h.reconcile()
	got = h.workload(p, two)
	if got.State != domain.StateRunning || got.Attempt != two.Attempt+1 || got.Restarts != 1 || !got.RestartAt.IsZero() {
		t.Errorf("after its restart: %+v; want it running, as a new attempt", got)
	}
	r := h.reasons(p, two.ID)
	for _, want := range []string{
		"restarting on its own in 10s (restart 1 of 5 in a row)",
		"restarting on its own after it failed (restart 1 of 5 in a row)",
	} {
		if containing(r, want) != 1 {
			t.Errorf("timeline = %q; want %q", r, want)
		}
	}
}

// The note saying when a replica restarts comes after its failure in the timeline, with a clock
// that moves on between reads, as a real one does (the timeline sorts by time).
func TestARestartNoteFollowsItsFailure(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2})
	h.ctrl = controller.New(h.st, h.backend, testutil.Catalog(t), controller.Options{ProvisionTimeout: 10 * time.Minute},
		slog.New(slog.DiscardHandler), func() time.Time { h.clock.Advance(time.Microsecond); return h.clock.Now() })
	p := testutil.Internal
	e := h.launchEndpoint(p, 2)
	h.reconcile()
	two := h.members(p, e)[2]
	h.placedOn(two, domain.StateRunning, "l40s-48gb")
	h.failNext(two)
	h.reconcile()
	events, err := h.svc.WorkloadEvents(context.Background(), p, two.ID)
	if err != nil {
		t.Fatal(err)
	}
	failed, note := -1, -1
	for i, e := range events {
		switch {
		case e.To == domain.StateFailed && e.From != domain.StateFailed:
			failed = i
		case strings.HasPrefix(e.Reason, "restarting on its own in "):
			note = i
		}
	}
	if failed < 0 || note < failed || !events[note].At.Equal(events[failed].At) {
		t.Fatalf("failure at %d, its restart note at %d; timeline = %q", failed, note, h.reasons(p, two.ID))
	}
	if got := h.workload(p, two); !got.RestartAt.Equal(events[failed].At.Add(10 * time.Second)) {
		t.Errorf("restart at %v, want 10s after the failure at %v", got.RestartAt, events[failed].At)
	}
}

// Restarts in a row wait twice as long each time; after 5 it stays failed, saying so, until its user
// starts it, which counts from 0 again.
func TestRestartsBackOffThenStop(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 1})
	p := testutil.Internal
	e := h.launchEndpoint(p, 1)
	h.reconcile()
	var delays []time.Duration
	for range 5 {
		h.failNext(e)
		h.reconcile() // starts again, if it's time, and fails
		w := h.workload(p, e)
		delays = append(delays, w.RestartAt.Sub(h.clock.Now()))
		h.clock.Advance(w.RestartAt.Sub(h.clock.Now()))
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second}
	if len(delays) != len(want) {
		t.Fatalf("delays = %v; want %v", delays, want)
	}
	for i := range want {
		if delays[i] != want[i] {
			t.Fatalf("delays = %v; want %v", delays, want)
		}
	}
	h.failNext(e)
	h.reconcile() // the fifth restart fails too
	h.clock.Advance(time.Hour)
	h.reconcile()
	got := h.workload(p, e)
	if got.State != domain.StateFailed || got.Restarts != 5 || !got.RestartAt.IsZero() {
		t.Fatalf("after 5 restarts in a row: %+v; want it failed, not restarted again", got)
	}
	if r := h.reasons(p, e.ID); containing(r, "it isn't restarted on its own again: it failed after 5 restarts in a row. Start it to try again") != 1 {
		t.Errorf("timeline = %q; want why it isn't restarted again", r)
	}
	if _, err := h.svc.StartWorkload(context.Background(), p, e.ID); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.workload(p, e); got.State != domain.StateRunning || got.Restarts != 0 {
		t.Errorf("after its user started it: %+v; want it running, its restarts counted from 0", got)
	}
}

// A replica that ran for 10 minutes before it failed counts its restarts from 0 again.
func TestARunOfTenMinutesCountsRestartsAgain(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 1})
	p := testutil.Internal
	e := h.launchEndpoint(p, 1)
	h.reconcile()
	h.failNext(e)
	h.reconcile()
	h.clock.Advance(10 * time.Second)
	h.failNext(e)
	h.reconcile() // restart 1 fails at once
	if got := h.workload(p, e); got.Restarts != 2 {
		t.Fatalf("after failing again at once: restart %d; want 2", got.Restarts)
	}
	h.clock.Advance(20 * time.Second)
	h.reconcile() // restart 2 runs
	h.expect(p, e.ID, domain.StateRunning)
	h.clock.Advance(10 * time.Minute)
	h.failNext(e)
	h.reconcile()
	if got := h.workload(p, e); got.Restarts != 1 || !got.RestartAt.Equal(h.clock.Now().Add(10*time.Second)) {
		t.Errorf("after failing once it ran 10 minutes: restart %d at %v; want restart 1, in 10s", got.Restarts, got.RestartAt)
	}
}

// Stopping an endpoint calls off its replicas' restarts, the endpoint's own included.
func TestStoppingCallsOffRestarts(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2})
	p := testutil.Internal
	e := h.launchEndpoint(p, 2)
	h.reconcile()
	two := h.members(p, e)[2]
	h.failNext(two)
	h.reconcile()
	h.stop(p, e)
	if got := h.workload(p, two); got.State != domain.StateFailed || !got.RestartAt.IsZero() {
		t.Fatalf("replica 2 after stopping its endpoint: %+v; want it failed, not restarting", got)
	}
	if r := h.reasons(p, two.ID); containing(r, "it won't restart on its own") != 1 {
		t.Errorf("replica 2's timeline = %q; want the restart called off", r)
	}
	h.clock.Advance(time.Minute)
	h.reconcile()
	h.expect(p, two.ID, domain.StateFailed)

	// Started again, then the endpoint itself fails: stopping it calls its own restart off.
	if _, err := h.svc.StartWorkload(context.Background(), p, e.ID); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.failNext(e)
	h.reconcile()
	if got := h.workload(p, e); got.RestartAt.IsZero() {
		t.Fatalf("the endpoint after failing: %+v; want a restart scheduled", got)
	}
	h.stop(p, e)
	h.clock.Advance(time.Minute)
	h.reconcile()
	if got := h.workload(p, e); got.State != domain.StateFailed || !got.RestartAt.IsZero() {
		t.Errorf("the endpoint after stopping: %+v; want it failed, not restarted", got)
	}
}

// Notebooks aren't restarted on their own: what's in memory is their user's to decide about.
func TestNotebooksDontRestartOnTheirOwn(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 1})
	p := testutil.Internal
	nb := h.create(p, "nb", 1)
	h.reconcile()
	h.failNext(nb)
	h.reconcile()
	h.clock.Advance(time.Hour)
	h.reconcile()
	if got := h.workload(p, nb); got.State != domain.StateFailed || got.Restarts != 0 || !got.RestartAt.IsZero() {
		t.Errorf("notebook = %+v; want it failed, and left so", got)
	}
}

// A restart counts against its limits like a start: one that would pass them isn't made, and its
// timeline says so.
func TestRestartStaysWithinLimits(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 3})
	p := testutil.Internal
	e := h.launchEndpoint(p, 2)
	h.reconcile()
	two := h.members(p, e)[2]
	h.failNext(two)
	h.reconcile()
	h.create(p, "other", 1)
	h.reconcile()
	h.setQuota("internal", "l40s-48gb", 2) // the endpoint and the notebook hold it
	h.clock.Advance(10 * time.Second)
	h.reconcile()
	if got := h.workload(p, two); got.State != domain.StateFailed || !got.RestartAt.IsZero() {
		t.Fatalf("replica 2 = %+v; want it failed, its restart not made", got)
	}
	r := h.reasons(p, two.ID)
	if containing(r, "it isn't restarted on its own: ") != 1 || containing(r, "Start it when its limits allow") != 1 {
		t.Errorf("timeline = %q; want why it wasn't restarted", r)
	}
}

// A replica whose endpoint has stopped since it failed isn't restarted on its own.
func TestRestartWaitsOnItsEndpoint(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2})
	p := testutil.Internal
	e := h.launchEndpoint(p, 2)
	h.reconcile()
	two := h.members(p, e)[2]
	h.failNext(two)
	h.reconcile()
	// As if the endpoint stopped without its replicas' restarts called off.
	if err := h.st.InTx(context.Background(), func(q store.Queries) error {
		return q.UpdateWorkloadState(context.Background(), e.ID, domain.StateRunning, domain.StateStopping, h.clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(10 * time.Second)
	h.reconcile()
	if got := h.workload(p, two); got.State != domain.StateFailed || !got.RestartAt.IsZero() {
		t.Errorf("replica 2 = %+v; want it failed, not restarted", got)
	}
	if r := h.reasons(p, two.ID); containing(r, "it isn't restarted on its own: its endpoint is stopping") != 1 {
		t.Errorf("timeline = %q; want why it wasn't restarted", r)
	}
}

// A restart checks the launch rules again, as a start does: one whose class has left the catalog, or
// is no longer offered to its team, since it failed stays failed, saying why, rather than being
// restarted only to be refused.
func TestRestartChecksTheLaunchRulesAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		p      domain.Principal
		change func([]catalog.GPUClass) []catalog.GPUClass
	}{
		{"its class left the catalog", testutil.Internal, func(cs []catalog.GPUClass) []catalog.GPUClass {
			return slices.DeleteFunc(cs, func(g catalog.GPUClass) bool { return g.ID == "l40s-48gb" })
		}},
		{"its class is no longer offered to its team", testutil.Acme, func(cs []catalog.GPUClass) []catalog.GPUClass {
			for i := range cs {
				if cs[i].ID == "l40s-48gb" {
					cs[i].InternalOnly = true
				}
			}
			return cs
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]int{"l40s-48gb": 1})
			e := h.launchEndpoint(tc.p, 1)
			h.reconcile()
			h.failNext(e)
			h.reconcile()
			cat := testutil.Catalog(t)
			changed := *cat
			changed.GPUClasses = tc.change(slices.Clone(cat.GPUClasses))
			ctrl := controller.New(h.st, h.backend, &changed, controller.Options{ProvisionTimeout: 10 * time.Minute},
				slog.New(slog.DiscardHandler), h.clock.Now)
			h.clock.Advance(10 * time.Second)
			if err := ctrl.ReconcileOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := h.workload(tc.p, e); got.State != domain.StateFailed || !got.RestartAt.IsZero() {
				t.Fatalf("after %s: %+v; want it failed, not restarted", tc.name, got)
			}
			r := h.reasons(tc.p, e.ID)
			if containing(r, "it isn't restarted on its own: ") != 1 || containing(r, "restarting on its own after it failed") != 0 {
				t.Errorf("timeline = %q; want why it wasn't restarted, and no restart", r)
			}
		})
	}
}
