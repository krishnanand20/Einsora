package controller_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/controller"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// Fallback placement (ADR-0010, ADR-0037): only classes the user listed, in order, after the wait
// they chose, within their limits, and always said.

func (h *harness) createWithFallback(p domain.Principal, name, class string, fallback []string, after string) domain.Workload {
	h.t.Helper()
	w, err := h.svc.CreateWorkload(context.Background(), p, service.CreateWorkloadInput{
		Name: name, Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: class, GPUCount: 1,
		Fallback: fallback, FallbackAfter: after,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return w
}

func (h *harness) placedClass(p domain.Principal, w domain.Workload) string {
	h.t.Helper()
	got, err := h.svc.GetWorkload(context.Background(), p, w.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return got.PlacedClass
}

func containing(reasons []string, part string) int {
	n := 0
	for _, r := range reasons {
		if strings.Contains(r, part) {
			n++
		}
	}
	return n
}

func TestFallbackIsUsedAtOnceWhenAskedTo(t *testing.T) {
	h := newHarness(t, map[string]int{"a100-80gb": 1})
	w := h.createWithFallback(testutil.Acme, "nb", "l40s-48gb", []string{"a100-80gb"}, "")
	h.reconcile()
	h.expect(testutil.Acme, w.ID, domain.StateRunning)
	if got := h.placedClass(testutil.Acme, w); got != "a100-80gb" {
		t.Fatalf("placed on %q, want the fallback", got)
	}
	reasons := h.reasons(testutil.Acme, w.ID)
	if containing(reasons, "admitted: 1 × a100-80gb; on a fallback it accepted, as l40s-48gb had no room") != 1 {
		t.Errorf("timeline = %q; want the admission to say it's a fallback, and why", reasons)
	}
	if containing(reasons, "waiting for") != 0 {
		t.Errorf("timeline = %q; it never waited", reasons)
	}
	// Usage accounting reads what ran from the events (ADR-0037).
	_ = h.st.InTx(context.Background(), func(q store.Queries) error {
		evs, err := q.Events(context.Background(), w.ID)
		if err != nil {
			return err
		}
		for _, e := range evs {
			if e.To.HoldsCapacity() && (e.Attempt != 1 || e.PlacedClass != "a100-80gb") {
				t.Errorf("event %+v; want attempt 1 on a100-80gb", e)
			}
		}
		return nil
	})
}

func TestFallbackWaitsAsLongAsAsked(t *testing.T) {
	h := newHarness(t, map[string]int{"a100-80gb": 1})
	w := h.createWithFallback(testutil.Acme, "nb", "l40s-48gb", []string{"a100-80gb"}, "10m")
	h.reconcile()
	h.expect(testutil.Acme, w.ID, domain.StateQueued)
	if reasons := h.reasons(testutil.Acme, w.ID); containing(reasons, "; it accepts a100-80gb after waiting 10m0s") != 1 {
		t.Errorf("timeline = %q; want the queue reason to say when it accepts its fallback", reasons)
	}
	h.clock.Advance(9 * time.Minute)
	h.reconcile()
	h.expect(testutil.Acme, w.ID, domain.StateQueued)
	h.clock.Advance(time.Minute)
	h.reconcile()
	h.expect(testutil.Acme, w.ID, domain.StateRunning)
	if reasons := h.reasons(testutil.Acme, w.ID); containing(reasons, "as l40s-48gb had no room for 10m0s") != 1 {
		t.Errorf("timeline = %q; want how long it waited", reasons)
	}
}

// Its own class first: a fallback is used only when that has no room, and never with a hidden
// substitute (rule 10).
func TestOwnClassComesFirst(t *testing.T) {
	h := newHarness(t, map[string]int{"l40s-48gb": 1, "a100-80gb": 1})
	w := h.createWithFallback(testutil.Acme, "nb", "l40s-48gb", []string{"a100-80gb"}, "")
	h.reconcile()
	if got := h.placedClass(testutil.Acme, w); got != "l40s-48gb" {
		t.Fatalf("placed on %q, want the class it asked for", got)
	}
	if reasons := h.reasons(testutil.Acme, w.ID); containing(reasons, "fallback") != 0 {
		t.Errorf("timeline = %q; no fallback was used", reasons)
	}
}

// A workload that asked for a class goes before one falling back to it, even if it came later:
// fallbacks get what's left.
func TestFallbacksGetWhatsLeft(t *testing.T) {
	h := newHarness(t, map[string]int{"a100-80gb": 1})
	first := h.createWithFallback(testutil.Internal, "first", "l40s-48gb", []string{"a100-80gb"}, "")
	second := h.createWithFallback(testutil.Internal, "second", "a100-80gb", nil, "")
	h.reconcile()
	h.expect(testutil.Internal, second.ID, domain.StateRunning)
	h.expect(testutil.Internal, first.ID, domain.StateQueued)
	if reasons := h.reasons(testutil.Internal, first.ID); containing(reasons,
		"none of its fallbacks can be used yet: a100-80gb has no room; still waiting for l40s-48gb or one of them") != 1 {
		t.Errorf("timeline = %q; want why its fallback wasn't used", reasons)
	}
}

// A fallback counts against the limits for the class it runs on, so fallbacks can't get around a
// limit. Skipping one says so without the counts, and is noted once, not every pass.
func TestFallbacksStayWithinLimits(t *testing.T) {
	h := newHarness(t, map[string]int{"a100-80gb": 2})
	held := h.createWithFallback(testutil.Acme, "held", "a100-80gb", nil, "") // acme may use 1 a100
	h.reconcile()
	h.expect(testutil.Acme, held.ID, domain.StateRunning)

	w := h.createWithFallback(testutil.Acme, "nb", "l40s-48gb", []string{"a100-80gb", "cpu-4c-16g"}, "")
	h.reconcile()
	h.reconcile()
	h.expect(testutil.Acme, w.ID, domain.StateQueued)
	want := "none of its fallbacks can be used yet: " +
		"a100-80gb would take the team or its creator past their a100-80gb limit; " +
		"cpu-4c-16g would take the team or its creator past their cpu-4c-16g limit; " +
		"still waiting for l40s-48gb or one of them"
	reasons := h.reasons(testutil.Acme, w.ID)
	if !slices.Contains(reasons, want) || containing(reasons, "none of its fallbacks") != 1 {
		t.Fatalf("timeline = %q; want, once: %q", reasons, want)
	}

	if _, err := h.svc.DeleteWorkload(context.Background(), testutil.Acme, held.ID); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.reconcile()
	h.expect(testutil.Acme, w.ID, domain.StateRunning)
	if got := h.placedClass(testutil.Acme, w); got != "a100-80gb" {
		t.Fatalf("placed on %q, want the fallback once its limit allows", got)
	}
}

// An endpoint has one model, so a fallback whose server loads another format can't serve it, even
// when the catalog changed after the launch was accepted (ADR-0037).
func TestEndpointFallbackMustLoadTheSameFormat(t *testing.T) {
	h := newHarness(t, map[string]int{"a100-80gb": 1})
	w, err := h.svc.CreateWorkload(context.Background(), testutil.Acme, service.CreateWorkloadInput{
		Name: "llm", Kind: domain.KindEndpoint, ImageID: "openai-endpoint", GPUClass: "l40s-48gb", GPUCount: 1,
		ModelURI: "hf://Qwen/Qwen2.5-0.5B-Instruct", Fallback: []string{"a100-80gb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Since the launch, a100-80gb has come to run this image's endpoints with a GGUF server.
	cat := testutil.Catalog(t)
	changed := *cat
	changed.GPUClasses = slices.Clone(cat.GPUClasses)
	changed.Images = slices.Clone(cat.Images)
	for i, g := range changed.GPUClasses {
		if g.ID == "a100-80gb" {
			changed.GPUClasses[i].Accelerator = domain.AcceleratorCPU
		}
	}
	for i, img := range changed.Images {
		if img.ID == "openai-endpoint" {
			changed.Images[i].Runtimes = append(slices.Clone(img.Runtimes), catalog.Runtime{
				Accelerators: []domain.AcceleratorKind{domain.AcceleratorCPU}, Server: "llama.cpp", ModelFormat: "gguf", Ref: "llama-server",
			})
		}
	}
	ctrl := controller.New(h.st, h.backend, &changed, controller.Options{ProvisionTimeout: 10 * time.Minute},
		slog.New(slog.DiscardHandler), h.clock.Now)
	if err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.expect(testutil.Acme, w.ID, domain.StateQueued)
	if r := h.reasons(testutil.Acme, w.ID); containing(r, "a100-80gb can't be used: it loads gguf models, and this endpoint's are safetensors") != 1 {
		t.Errorf("timeline = %q; want the fallback refused for its model format", r)
	}
}
