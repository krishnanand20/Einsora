package controller_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/controller"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// slowBackend is a machine whose workloads take their time to start, as the agent backend reports them.
type slowBackend struct {
	*machineBackend
	reason string
	err    error
	last   time.Time // when the start last got further
}

func (b *slowBackend) Observe(context.Context, cluster.Ref) (cluster.Observed, string, error) {
	return cluster.ObservedProgressing, b.reason, b.err
}

func (b *slowBackend) LastProgress(cluster.Ref) time.Time { return b.last }

func slowStart(t *testing.T) (h *harness, b *slowBackend, w domain.Workload, newController func() *controller.Controller) {
	t.Helper()
	h, machines, machine, _ := newMachineHarness(t)
	b = &slowBackend{machineBackend: machines}
	newController = func() *controller.Controller {
		return controller.New(h.st, b, testutil.Catalog(t), controller.Options{ProvisionTimeout: 10 * time.Minute}, slog.New(slog.DiscardHandler), h.clock.Now)
	}
	h.ctrl = newController()
	b.offer(machine, 6, 12*1024, docker)
	w, err := h.svc.CreateWorkload(context.Background(), testutil.Internal, service.CreateWorkloadInput{
		Name: "nb", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-4g", GPUCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.expect(testutil.Internal, w.ID, domain.StateProvisioning)
	return h, b, w, newController
}

func (h *harness) lastReason(p domain.Principal, id uuid.UUID) string {
	h.t.Helper()
	r := h.reasons(p, id)
	return r[len(r)-1]
}

// A start that's getting further goes on however long it takes, up to a day; one that's stuck fails
// after the provisioning timeout, saying what it was doing (ADR-0049).
func TestAStartFailsWhenItsStuckNotWhenItsSlow(t *testing.T) {
	const fetching = "downloading its model"
	t.Run("slow, then stuck", func(t *testing.T) {
		h, b, w, _ := slowStart(t)
		b.reason = fetching
		for range 30 { // 4.5 hours of a slow download
			h.clock.Advance(9 * time.Minute)
			b.last = h.clock.Now()
			h.reconcile()
		}
		h.expect(testutil.Internal, w.ID, domain.StateProvisioning)
		h.clock.Advance(10 * time.Minute)
		h.reconcile()
		h.expect(testutil.Internal, w.ID, domain.StateProvisioning)
		h.clock.Advance(time.Second)
		h.reconcile()
		h.expect(testutil.Internal, w.ID, domain.StateFailed)
		if got, want := h.lastReason(testutil.Internal, w.ID), "it got no further for 10m0s: "+fetching; got != want {
			t.Errorf("reason = %q, want %q", got, want)
		}
	})
	t.Run("a day", func(t *testing.T) {
		h, b, w, _ := slowStart(t)
		b.reason = fetching
		for range 24 * 6 {
			h.clock.Advance(10 * time.Minute)
			b.last = h.clock.Now()
			h.reconcile()
		}
		h.expect(testutil.Internal, w.ID, domain.StateProvisioning)
		h.clock.Advance(time.Second)
		b.last = h.clock.Now()
		h.reconcile()
		h.expect(testutil.Internal, w.ID, domain.StateFailed)
		if got, want := h.lastReason(testutil.Internal, w.ID), "not ready after 24h0m0s: "+fetching; got != want {
			t.Errorf("reason = %q, want %q", got, want)
		}
	})
	t.Run("no progress reported at all", func(t *testing.T) {
		h, b, w, _ := slowStart(t)
		b.last = testutil.T0.Add(-time.Hour) // the hub started long before
		h.clock.Advance(10*time.Minute + time.Second)
		h.reconcile()
		h.expect(testutil.Internal, w.ID, domain.StateFailed)
		if got := h.lastReason(testutil.Internal, w.ID); got != "not ready after 10m0s" {
			t.Errorf("reason = %q", got)
		}
	})
	t.Run("a status that can't be read", func(t *testing.T) {
		h, b, w, _ := slowStart(t)
		h.clock.Advance(time.Hour)
		b.last, b.err = h.clock.Now(), errors.New("dial unix /secret/path: refused")
		h.reconcile()
		h.expect(testutil.Internal, w.ID, domain.StateProvisioning)
		h.clock.Advance(10*time.Minute + time.Second)
		h.reconcile()
		h.expect(testutil.Internal, w.ID, domain.StateFailed)
		if got := h.lastReason(testutil.Internal, w.ID); got != "it got no further for 10m0s: couldn't read its status from the runtime" {
			t.Errorf("reason = %q", got)
		}
	})
}

// A starting workload's timeline says what it's doing, once for each step that lasts, under a new
// controller too (rule 14).
func TestStepsThatLastAreNotedOnce(t *testing.T) {
	h, b, w, newController := slowStart(t)
	const image, model, loading = "downloading its container image", "downloading its model", "loading its model"
	placed := len(h.reasons(testutil.Internal, w.ID))
	expect := func(when string, want ...string) {
		t.Helper()
		if got := h.reasons(testutil.Internal, w.ID)[placed:]; !slices.Equal(got, want) {
			t.Errorf("%s: notes are %q, want %q", when, got, want)
		}
		h.expect(testutil.Internal, w.ID, domain.StateProvisioning)
	}
	pass := func(reason string, after time.Duration) {
		t.Helper()
		h.clock.Advance(after)
		b.reason, b.last = reason, h.clock.Now()
		h.reconcile()
	}
	pass("", time.Minute)
	pass("starting", time.Second)
	pass(image, 5*time.Second)
	pass(image, 5*time.Second)
	expect("a moment")
	pass(image, 5*time.Second)
	pass(image, time.Minute)
	expect("an image that takes a while", image)
	h.ctrl = newController()
	pass(image, time.Minute)
	pass(image, time.Minute)
	expect("under a new controller", image)
	pass(model, time.Second)
	pass(model, time.Minute)
	expect("the next step", image, model)
	pass(image, time.Second)
	pass(image, time.Minute)
	pass(model, time.Second)
	pass(model, time.Minute)
	expect("back and forth", image, model)
	pass(loading, time.Second)
	pass(loading, 10*time.Second)
	expect("the last step", image, model, loading)
	if r := strings.Join(h.reasons(testutil.Internal, w.ID), "\n"); strings.Contains(r, "starting\n") {
		t.Errorf("a step of a second was noted: %q", r)
	}
}

// A restart that goes back to the machine with its download says so in the timeline (rule 14), also when it
// had to wait for room there first; a user's start, which finds nothing kept, doesn't.
func TestARestartSaysItGoesBackToItsDownload(t *testing.T) {
	ctx := context.Background()
	h, b, machine, _ := newMachineHarness(t)
	p := testutil.Internal
	b.offer(machine, 6, 12*1024, docker)
	w, err := h.svc.CreateWorkload(ctx, p, service.CreateWorkloadInput{
		Name: "llm", Kind: domain.KindEndpoint, ImageID: "gguf-endpoint", GPUClass: "cpu-2c-4g", GPUCount: 1,
		ModelURI: "hf://Qwen/Qwen3-0.6B-GGUF:Q8_0",
	})
	if err != nil {
		t.Fatal(err)
	}
	const says = "; it ran there before, so it goes on with what it downloaded"
	told := func(when string, want int) {
		t.Helper()
		if got := containing(h.reasons(p, w.ID), says); got != want {
			t.Errorf("%s: said %d times, want %d: %q", when, got, want, h.reasons(p, w.ID))
		}
	}
	h.reconcile()
	h.expect(p, w.ID, domain.StateRunning)
	told("its first start", 0)

	h.failNext(w)
	h.reconcile()
	h.expect(p, w.ID, domain.StateFailed)
	b.offer(machine, 0, 0, docker) // something else took its room
	h.clock.Advance(10 * time.Second)
	h.reconcile()
	h.expect(p, w.ID, domain.StateQueued)
	if got := h.workload(p, w); !got.KeepsDownload() {
		t.Errorf("waiting for room to restart, it keeps nothing: %+v", got)
	}
	b.offer(machine, 6, 12*1024, docker)
	h.reconcile()
	h.expect(p, w.ID, domain.StateRunning)
	told("its restart", 1)

	h.stop(p, w)
	h.reconcile()
	h.expect(p, w.ID, domain.StateStopped)
	if _, err := h.svc.StartWorkload(ctx, p, w.ID); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.expect(p, w.ID, domain.StateRunning)
	told("its user's start", 1)
}
