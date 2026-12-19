package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// Moving back from a fallback (ADR-0039): an endpoint moves back on its own without a pause, one
// replica at a time; anything else is offered the move, once, and moves when its user asks.

func (h *harness) launchEndpoint(p domain.Principal, replicas int, fallback ...string) domain.Workload {
	h.t.Helper()
	w, err := h.svc.CreateWorkload(context.Background(), p, service.CreateWorkloadInput{
		Name: "llm", Kind: domain.KindEndpoint, ImageID: "openai-endpoint", GPUClass: "l40s-48gb", GPUCount: 1,
		ModelURI: "hf://Qwen/Qwen2.5-0.5B-Instruct", Fallback: fallback, Replicas: replicas,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return w
}

// members returns endpoint e and its replicas, deleted ones too, by number.
func (h *harness) members(p domain.Principal, e domain.Workload) map[int]domain.Workload {
	h.t.Helper()
	ws, err := h.svc.ListWorkloads(context.Background(), p, true)
	if err != nil {
		h.t.Fatal(err)
	}
	out := map[int]domain.Workload{}
	for _, w := range ws {
		if w.EndpointID() != e.ID {
			continue
		}
		// The live one wins over a deleted one with the same number.
		if prev, ok := out[w.Replica]; !ok || prev.State == domain.StateDeleted {
			out[w.Replica] = w
		}
	}
	return out
}

func (h *harness) replicas(p domain.Principal, e domain.Workload) int {
	h.t.Helper()
	got, err := h.svc.GetWorkload(context.Background(), p, e.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return got.Replicas
}

func (h *harness) stop(p domain.Principal, w domain.Workload) {
	h.t.Helper()
	if _, err := h.svc.StopWorkload(context.Background(), p, w.ID); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) placedOn(w domain.Workload, state domain.State, class string) {
	h.t.Helper()
	if w.State != state || w.PlacedClass != class {
		h.t.Fatalf("replica %d is %s on %q; want %s on %q", w.Replica, w.State, w.PlacedClass, state, class)
	}
}

func (h *harness) setQuota(slug, class string, n int) {
	h.t.Helper()
	ctx := context.Background()
	if err := h.st.InTx(ctx, func(q store.Queries) error {
		t, err := q.TenantBySlug(ctx, slug)
		if err != nil {
			return err
		}
		return q.SetQuota(ctx, domain.Quota{TenantID: t.ID, GPUClass: class, MaxGPUs: n})
	}); err != nil {
		h.t.Fatal(err)
	}
}

// Another replica on a fallback gets one on the class asked for to take its place, and is removed
// once that one runs. The endpoint counts the same replicas throughout.
func TestReplicaMovesBackWhenItsClassHasRoom(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	busy := h.createWithFallback(p, "busy", "l40s-48gb", nil, "")
	h.reconcile()
	e := h.launchEndpoint(p, 2, "a100-80gb")
	h.reconcile()
	ms := h.members(p, e)
	h.placedOn(ms[1], domain.StateRunning, "l40s-48gb")
	h.placedOn(ms[2], domain.StateRunning, "a100-80gb")

	h.reconcile() // nothing has room: nothing moves
	if got := len(h.members(p, e)); got != 2 {
		t.Fatalf("%d replicas with no room to move; want 2", got)
	}

	h.stop(p, busy)
	h.reconcile() // busy stops
	h.reconcile() // replica 3 takes replica 2's place
	ms = h.members(p, e)
	h.placedOn(ms[2], domain.StateRunning, "a100-80gb")
	h.placedOn(ms[3], domain.StateRunning, "l40s-48gb")
	if ms[3].Replaces != ms[2].ID {
		t.Errorf("replica 3 replaces %s; want replica 2", ms[3].Replaces)
	}
	if got := h.replicas(p, e); got != 2 {
		t.Errorf("the endpoint counts %d replicas during the move; want 2", got)
	}

	h.reconcile() // replica 3 runs, so replica 2 goes
	ms = h.members(p, e)
	if ms[2].State != domain.StateDeleted {
		t.Errorf("replica 2 is %s; want deleted", ms[2].State)
	}
	h.placedOn(ms[3], domain.StateRunning, "l40s-48gb")
	if ms[3].TakingPlace() {
		t.Error("replica 3 still takes another's place once the move is done")
	}
	if got := h.replicas(p, e); got != 2 {
		t.Errorf("the endpoint counts %d replicas after the move; want 2", got)
	}
	r2, r3 := h.reasons(p, ms[2].ID), h.reasons(p, ms[3].ID)
	for _, want := range []string{
		"moving it back to l40s-48gb, which has room again: replica 3 is starting there, and this one is removed once it runs",
		"removed: replica 3 took its place on l40s-48gb, moving it back from its fallback, a100-80gb",
	} {
		if containing(r2, want) != 1 {
			t.Errorf("replica 2's timeline = %q; want %q", r2, want)
		}
	}
	if containing(r3, "added as replica 3, to take the place of replica 2, which runs on its fallback, a100-80gb: l40s-48gb has room again") != 1 {
		t.Errorf("replica 3's timeline = %q; want why it was added", r3)
	}

	h.reconcile()
	if got := len(h.members(p, e)); got != 3 { // 1, the deleted 2, and 3
		t.Errorf("%d members after the move settled; want no more moves", got)
	}
}

// The endpoint alone on a fallback: with room for itself only, moving it would mean a pause, so
// it's left where it is and its user is told, once. With room for two, a replica serves on the
// class it asked for while it stops and starts again there, and goes once it runs there.
func TestEndpointMovesBackWithAReplicaServingMeanwhile(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	b1 := h.createWithFallback(p, "b1", "l40s-48gb", nil, "")
	b2 := h.createWithFallback(p, "b2", "l40s-48gb", nil, "")
	h.reconcile()
	e := h.launchEndpoint(p, 1, "a100-80gb")
	h.reconcile()
	h.placedOn(h.members(p, e)[1], domain.StateRunning, "a100-80gb")

	h.stop(p, b1)
	for range 3 {
		h.reconcile()
	}
	const pause = "l40s-48gb has room again, but the endpoint can't move back on its own without a pause: " +
		"with no other replica to serve while it moves, that takes room for two there. " +
		"Move it back to restart it on l40s-48gb now; it's unavailable while it starts"
	if r := h.reasons(p, e.ID); containing(r, pause) != 1 {
		t.Errorf("timeline = %q; want, once, why it isn't moved", r)
	}
	if got := len(h.members(p, e)); got != 1 {
		t.Fatalf("%d replicas with room for one; want it left alone", got)
	}

	h.stop(p, b2)
	h.reconcile() // b2 stops
	h.reconcile() // replica 2 serves on l40s-48gb
	ms := h.members(p, e)
	h.placedOn(ms[1], domain.StateRunning, "a100-80gb")
	h.placedOn(ms[2], domain.StateRunning, "l40s-48gb")
	if ms[2].Replaces != e.ID || h.replicas(p, e) != 1 {
		t.Fatalf("replica 2 = %+v, counted in %d; want it serving in the endpoint's place, not counted", ms[2], h.replicas(p, e))
	}
	h.reconcile() // the endpoint stops on its fallback and starts again
	h.expect(p, e.ID, domain.StatePending)
	h.reconcile() // on l40s-48gb
	h.placedOn(h.members(p, e)[1], domain.StateRunning, "l40s-48gb")
	h.reconcile() // replica 2 isn't needed
	ms = h.members(p, e)
	if ms[2].State != domain.StateDeleted || h.replicas(p, e) != 1 {
		t.Errorf("replica 2 is %s, and the endpoint counts %d; want it removed, and 1", ms[2].State, h.replicas(p, e))
	}
	r := h.reasons(p, e.ID)
	for _, want := range []string{
		"moving it back to l40s-48gb, which has room again: replica 2 is starting there to serve meanwhile; then it stops on a100-80gb and starts again on l40s-48gb",
		"moving it back to l40s-48gb, which has room again: it stops on a100-80gb, then starts again on l40s-48gb, while replica 2 serves",
		"starting again, to run on l40s-48gb",
	} {
		if containing(r, want) != 1 {
			t.Errorf("the endpoint's timeline = %q; want %q", r, want)
		}
	}
	if r2 := h.reasons(p, ms[2].ID); containing(r2, "removed: the endpoint runs on l40s-48gb again") != 1 {
		t.Errorf("replica 2's timeline = %q; want why it went", r2)
	}
}

// Stopping an endpoint ends its moves: the replica taking a place goes, and nothing restarts.
func TestStoppingEndsAMove(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	b1 := h.createWithFallback(p, "b1", "l40s-48gb", nil, "")
	b2 := h.createWithFallback(p, "b2", "l40s-48gb", nil, "")
	h.reconcile()
	e := h.launchEndpoint(p, 1, "a100-80gb")
	h.reconcile()
	h.stop(p, b1)
	h.stop(p, b2)
	h.reconcile()
	h.reconcile()
	if !h.members(p, e)[2].TakingPlace() {
		t.Fatal("no replica took the endpoint's place")
	}
	h.stop(p, e)
	h.reconcile()
	ms := h.members(p, e)
	if ms[1].State != domain.StateStopped || ms[2].State != domain.StateDeleted {
		t.Errorf("after stopping: the endpoint is %s and replica 2 %s; want stopped, and removed", ms[1].State, ms[2].State)
	}
	if _, err := h.svc.StartWorkload(context.Background(), p, e.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.replicas(p, e); got != 1 {
		t.Errorf("started again with %d replicas; want 1", got)
	}
}

// A notebook isn't moved on its own: its timeline says, once, that its class has room, and it
// moves when its user asks, restarting on the class it asked for.
func TestNotebookMovesBackWhenAsked(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 1, "a100-80gb": 1})
	p := testutil.Internal
	busy := h.createWithFallback(p, "busy", "l40s-48gb", nil, "")
	h.reconcile()
	nb := h.createWithFallback(p, "nb", "l40s-48gb", []string{"a100-80gb"}, "")
	h.reconcile()
	if got := h.placedClass(p, nb); got != "a100-80gb" {
		t.Fatalf("placed on %q; want its fallback", got)
	}
	h.stop(p, busy)
	for range 3 {
		h.reconcile()
	}
	const offer = "l40s-48gb has room again: move it back to run there. It isn't moved on its own: it would restart, losing what's in memory"
	if r := h.reasons(p, nb.ID); containing(r, offer) != 1 {
		t.Errorf("timeline = %q; want the offer, once", r)
	}
	h.expect(p, nb.ID, domain.StateRunning)

	moved, err := h.svc.MoveBack(context.Background(), p, nb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.State != domain.StateStopping || !moved.Restarting {
		t.Fatalf("after move back: %s, restarting %v; want stopping to start again", moved.State, moved.Restarting)
	}
	h.reconcile() // stops, then starts again
	waiting, err := h.svc.GetWorkload(context.Background(), p, nb.ID)
	if err != nil || waiting.State != domain.StatePending || !waiting.Restarting {
		t.Fatalf("after stopping: %+v, %v; want it pending, still moving back", waiting, err)
	}
	if _, err := h.svc.MoveBack(context.Background(), p, nb.ID); err == nil || !strings.Contains(err.Error(), "it's already moving back to l40s-48gb") {
		t.Errorf("moving back twice: %v", err)
	}
	// Already starting again, it's a waiting notebook like any other: there's no restart to call off.
	if _, err := h.svc.StopWorkload(context.Background(), p, nb.ID); err == nil {
		t.Error("stopped a waiting notebook")
	}
	if r := h.reasons(p, nb.ID); containing(r, "it won't start again to move back") != 0 {
		t.Errorf("timeline = %q; it does start again", r)
	}
	h.reconcile() // on l40s-48gb
	h.expect(p, nb.ID, domain.StateRunning)
	if got := h.placedClass(p, nb); got != "l40s-48gb" {
		t.Errorf("placed on %q; want the class it asked for", got)
	}
	if got, _ := h.svc.GetWorkload(context.Background(), p, nb.ID); got.Restarting {
		t.Error("it runs, and is still marked as moving back")
	}
	if r := h.reasons(p, nb.ID); containing(r, "move back to l40s-48gb requested by") != 1 || containing(r, "starting again, to run on l40s-48gb") != 1 {
		t.Errorf("timeline = %q; want who asked, and the restart", r)
	}
}

// A replica that fails while taking another's place is removed, the one on a fallback keeps
// serving, and the endpoint's moves wait a while before they're tried again.
func TestFailedReplacementPausesMoves(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	busy := h.createWithFallback(p, "busy", "l40s-48gb", nil, "")
	h.reconcile()
	e := h.launchEndpoint(p, 2, "a100-80gb")
	h.reconcile()
	h.stop(p, busy)
	h.reconcile()
	h.backend.FailRun(errors.New("the runtime refuses"))
	h.reconcile() // replica 3 is placed, and doesn't start
	if !h.members(p, e)[3].TakingPlace() {
		t.Fatal("no replica took replica 2's place")
	}
	h.clock.Advance(11 * time.Minute)
	h.reconcile() // it times out, fails, and is removed
	ms := h.members(p, e)
	if ms[3].State != domain.StateDeleted {
		t.Fatalf("replica 3 is %s; want removed after failing", ms[3].State)
	}
	h.placedOn(ms[2], domain.StateRunning, "a100-80gb")
	if r := h.reasons(p, ms[3].ID); containing(r, "removed: it failed while taking another's place on l40s-48gb") != 1 {
		t.Errorf("replica 3's timeline = %q; want why it went", r)
	}

	h.backend.FailRun(nil)
	h.reconcile()
	if ms := h.members(p, e); ms[3].State != domain.StateDeleted {
		t.Errorf("a move was tried again at once: replica 3 is %s", ms[3].State)
	}
	h.clock.Advance(10 * time.Minute)
	h.reconcile()
	if ms := h.members(p, e); !ms[3].TakingPlace() || ms[3].State != domain.StateRunning {
		t.Errorf("after the pause: replica 3 = %+v; want a new one taking replica 2's place", ms[3])
	}
}

// Moving back counts against the limits of the class asked for, and a move that would pass one
// isn't made: the timeline says so, once, without the counts.
func TestMoveBackStaysWithinLimits(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	busy := h.createWithFallback(testutil.Acme, "busy", "l40s-48gb", nil, "")
	h.reconcile()
	e := h.launchEndpoint(p, 2, "a100-80gb")
	h.reconcile()
	h.setQuota("internal", "l40s-48gb", 1) // the endpoint holds it
	h.stop(testutil.Acme, busy)
	for range 3 {
		h.reconcile()
	}
	ms := h.members(p, e)
	if len(ms) != 2 {
		t.Fatalf("%d members; want no replica added past the limit", len(ms))
	}
	const over = "l40s-48gb has room again, but moving it back would take the team or its creator past their l40s-48gb limit"
	if r := h.reasons(p, ms[2].ID); containing(r, over) != 1 {
		t.Errorf("replica 2's timeline = %q; want, once, why it stays", r)
	}
}

// coverMove launches endpoint e on its fallback, frees room for two on the class it asked for, and
// runs passes until replica 2 serves there and the endpoint has stopped to start again.
func (h *harness) coverMove(p domain.Principal) (e, serving domain.Workload) {
	h.t.Helper()
	b1 := h.createWithFallback(p, "b1", "l40s-48gb", nil, "")
	b2 := h.createWithFallback(p, "b2", "l40s-48gb", nil, "")
	h.reconcile()
	e = h.launchEndpoint(p, 1, "a100-80gb")
	h.reconcile()
	h.stop(p, b1)
	h.stop(p, b2)
	h.reconcile() // they stop
	h.reconcile() // replica 2 serves on l40s-48gb
	h.reconcile() // the endpoint stops on its fallback and starts again
	ms := h.members(p, e)
	if ms[1].State != domain.StatePending || !ms[1].Restarting || ms[2].Replaces != e.ID {
		h.t.Fatalf("the endpoint = %+v, replica 2 = %+v; want it starting again while replica 2 serves", ms[1], ms[2])
	}
	return e, ms[2]
}

// An endpoint that starts again to move back, but finds its class full by then, lands on its
// fallback again. The replica that served meanwhile goes in the same transaction, so nothing runs
// uncounted, and its moves pause, so it isn't restarted over and over.
func TestEndpointLandingOnAFallbackEndsItsMove(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	e, serving := h.coverMove(p)
	// Meanwhile, the room it was moving to is taken.
	h.insertWorkload(p, domain.Workload{Name: "taker", State: domain.StateRunning, PlacedClass: "l40s-48gb", Region: domain.RegionLocal, Attempt: 1})
	h.reconcile() // on a100-80gb again; and the taker, unknown to the runtime, fails
	ms := h.members(p, e)
	h.placedOn(ms[1], domain.StateRunning, "a100-80gb")
	if ms[1].Restarting || ms[2].ID != serving.ID || ms[2].State != domain.StateDeleted {
		t.Fatalf("the endpoint = %+v, replica 2 = %+v; want its move over, and replica 2 removed", ms[1], ms[2])
	}
	const why = "removed: the endpoint started again on its fallback, a100-80gb, so its move back is over for now; it's tried again in 10m0s"
	if r := h.reasons(p, serving.ID); containing(r, why) != 1 {
		t.Errorf("replica 2's timeline = %q; want why it went", r)
	}
	for range 3 {
		h.reconcile()
	}
	if ms := h.members(p, e); len(ms) != 2 || ms[2].State != domain.StateDeleted {
		t.Errorf("moved again at once: %+v", ms)
	}
	h.clock.Advance(11 * time.Minute)
	h.reconcile()
	if ms := h.members(p, e); ms[2].State != domain.StateRunning || ms[2].Replaces != e.ID {
		t.Errorf("after the pause: replica 2 = %+v; want a new one serving while the endpoint moves", ms[2])
	}
}

// An endpoint that fails while moving back restarts on its own (ADR-0040), and the replica that
// served meanwhile goes on serving until it's back. If it fails until it isn't restarted again, that
// replica goes on serving, counted among its replicas, as any other replica of a failed endpoint does.
func TestEndpointFailingWhileMovingLeavesItsReplicaServing(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	e, serving := h.coverMove(p)
	h.backend.SetObserved(e.ID, cluster.ObservedFailed)
	h.reconcile() // placed on l40s-48gb, and fails
	h.expect(p, e.ID, domain.StateFailed)
	h.reconcile()
	if ms := h.members(p, e); ms[2].ID != serving.ID || ms[2].State != domain.StateRunning || !ms[2].TakingPlace() {
		t.Fatalf("replica 2 = %+v; want it serving in the endpoint's place while that restarts", ms[2])
	}
	for range 5 { // each restart on its own fails too (failing removes it from the runtime, and what was forced)
		h.backend.SetObserved(e.ID, cluster.ObservedFailed)
		h.clock.Advance(5 * time.Minute)
		h.reconcile()
	}
	h.reconcile() // replica 2 stays, counted
	ms := h.members(p, e)
	if ms[1].State != domain.StateFailed || ms[1].Restarts != 5 || !ms[1].RestartAt.IsZero() || ms[1].Restarting {
		t.Fatalf("the endpoint = %+v; want it failed, not restarted again", ms[1])
	}
	if ms[2].ID != serving.ID || ms[2].State != domain.StateRunning || ms[2].TakingPlace() {
		t.Fatalf("replica 2 = %+v; want an ordinary replica, serving", ms[2])
	}
	if got := h.replicas(p, e); got != 2 {
		t.Errorf("the endpoint counts %d replicas; want 2", got)
	}
	if r := h.reasons(p, serving.ID); containing(r, "counted among its endpoint's replicas now: the endpoint failed while moving back, so this replica goes on serving") != 1 {
		t.Errorf("replica 2's timeline = %q; want why it stayed", r)
	}
}

// Stopping an endpoint that's starting again to move back stops it, rather than calling off a
// restart that's already happened, and the replica serving meanwhile goes.
func TestStoppingAnEndpointStartingAgain(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 2, "a100-80gb": 1})
	p := testutil.Internal
	e, serving := h.coverMove(p)
	h.stop(p, e)
	h.reconcile()
	ms := h.members(p, e)
	if ms[1].State != domain.StateStopped || ms[1].Restarting || ms[2].ID != serving.ID || ms[2].State != domain.StateDeleted {
		t.Errorf("the endpoint = %+v, replica 2 = %+v; want it stopped, and replica 2 removed", ms[1], ms[2])
	}
	if r := h.reasons(p, e.ID); containing(r, "it won't start again to move back") != 1 {
		t.Errorf("the endpoint's timeline = %q; want the move called off", r)
	}
}

// Invited and community users aren't told how much room there is (rule 14): a lone endpoint's note
// gives the same advice without it.
func TestMoveBackNotesHideRoomFromOtherTeams(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 1, "a100-80gb": 1})
	busy := h.createWithFallback(testutil.Internal, "busy", "l40s-48gb", nil, "")
	h.reconcile()
	e := h.launchEndpoint(testutil.Acme, 1, "a100-80gb")
	h.reconcile()
	h.placedOn(h.members(testutil.Acme, e)[1], domain.StateRunning, "a100-80gb")
	h.stop(testutil.Internal, busy)
	for range 3 {
		h.reconcile()
	}
	const want = "l40s-48gb has room again, but the endpoint can't move back on its own without a pause: " +
		"no other replica of it serves while it moves. Move it back to restart it on l40s-48gb now; it's unavailable while it starts"
	r := h.reasons(testutil.Acme, e.ID)
	if containing(r, want) != 1 || containing(r, "room for two") != 0 {
		t.Errorf("timeline = %q; want the note, once, without how much room there is", r)
	}
}
