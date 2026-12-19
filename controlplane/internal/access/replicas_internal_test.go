package access

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// The order a request tries an endpoint's replicas in (ADR-0038).
func TestReplicaOrder(t *testing.T) {
	endpoint := domain.Workload{ID: uuid.New(), GPUClass: "l40s-48gb", Fallback: []string{"a100-80gb", "cpu-16c-64g"}}
	on := func(n int, class string) domain.Workload {
		return domain.Workload{ID: uuid.New(), Replica: n, GPUClass: endpoint.GPUClass, PlacedClass: class}
	}
	cpu, gpu1, gpu2, a100, other := on(1, "cpu-16c-64g"), on(2, "l40s-48gb"), on(3, "l40s-48gb"), on(4, "a100-80gb"), on(5, "h100-80gb")
	numbers := func(ws []domain.Workload) []int {
		var out []int
		for _, w := range ws {
			out = append(out, w.Replica)
		}
		return out
	}
	var h replicaHealth
	h.start(gpu1.ID)
	got := numbers(h.order(endpoint, []domain.Workload{cpu, gpu1, gpu2, a100, other}, testNow))
	if want := []int{3, 2, 4, 1, 5}; !slices.Equal(got, want) {
		t.Errorf("order = %v; want %v: the class asked for, fewest in flight first, then fallbacks in their list's order", got, want)
	}
	h.end(gpu1.ID)
	// Replicas otherwise equal take turns, so idle ones share requests.
	firsts := map[int]bool{}
	for range 4 {
		firsts[h.order(endpoint, []domain.Workload{gpu1, gpu2, cpu}, testNow)[0].Replica] = true
	}
	if !firsts[2] || !firsts[3] || firsts[1] {
		t.Errorf("first replicas tried = %v; want both on the class asked for, in turn, and never the CPU one", firsts)
	}
	// A replica being skipped is left out, unless every one is.
	for range breakerFailures {
		h.failed(gpu1.ID, testNow)
	}
	if got := numbers(h.order(endpoint, []domain.Workload{gpu1, cpu}, testNow)); !slices.Equal(got, []int{1}) {
		t.Errorf("with replica 2 skipped: %v; want only the CPU replica", got)
	}
	if got := h.order(endpoint, []domain.Workload{gpu1}, testNow); len(got) != 1 {
		t.Errorf("with every replica skipped: %v; want them tried anyway", numbers(got))
	}
	if len(h.inFlight) != 0 {
		t.Errorf("in flight = %v; want nothing left", h.inFlight)
	}
}

// A replica is skipped after breakerFailures failures in a row, for breakerPause; then it's tried
// again, and one more failure skips it again; an answer forgets its failures.
func TestReplicaBreaker(t *testing.T) {
	var h replicaHealth
	id := uuid.New()
	skipped := func(at time.Time) bool { _, ok := h.failing[id]; return ok && at.Before(h.failing[id].until) }
	for i := range breakerFailures {
		if skipped(testNow) {
			t.Fatalf("skipped after %d failures", i)
		}
		h.failed(id, testNow)
	}
	if !skipped(testNow) || !skipped(testNow.Add(breakerPause-time.Second)) || skipped(testNow.Add(breakerPause)) {
		t.Fatalf("after %d failures: want skipped for %v, then tried again", breakerFailures, breakerPause)
	}
	later := testNow.Add(breakerPause)
	h.failed(id, later)
	if !skipped(later) {
		t.Error("a replica that fails again once it's tried again: want it skipped again")
	}
	h.answered(id)
	if skipped(later) || len(h.failing) != 0 {
		t.Error("a replica that answered: want its failures forgotten")
	}
	// What's remembered is bounded: those no longer skipped make way, and past that, new ones aren't
	// remembered (so never skipped).
	for range maxFailing {
		h.failing[uuid.New()] = failures{inARow: breakerFailures, until: later}
	}
	h.failed(id, testNow)
	if _, ok := h.failing[id]; ok || len(h.failing) != maxFailing {
		t.Errorf("full: %d remembered; want new failures not remembered", len(h.failing))
	}
	h.failed(id, later.Add(time.Second))
	if _, ok := h.failing[id]; !ok || len(h.failing) != 1 {
		t.Errorf("full of pauses that ended: %d remembered; want them made way for the new one", len(h.failing))
	}
}

var testNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// Bodies kept for failover are bounded across all requests: past maxReplayedAtOnce, nothing more is
// set aside until some is given back.
func TestReplayBudget(t *testing.T) {
	var s Server
	if !s.reserveReplay(maxReplayedAtOnce-10) || !s.reserveReplay(10) {
		t.Fatal("couldn't set aside up to the limit")
	}
	if s.reserveReplay(1) || s.replayBytes.Load() != maxReplayedAtOnce {
		t.Fatalf("past the limit: set aside, or kept %d; want refused, and nothing more kept", s.replayBytes.Load())
	}
	s.replayBytes.Add(-10)
	if !s.reserveReplay(10) {
		t.Error("after some was given back: refused")
	}
}
