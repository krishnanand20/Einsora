package controller_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/controller"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// troubledBackend reports why a running workload isn't running normally, as the agent backend does.
type troubledBackend struct {
	*machineBackend
	reason string
}

func (b *troubledBackend) Observe(ctx context.Context, ref cluster.Ref) (cluster.Observed, string, error) {
	if b.reason != "" {
		return cluster.ObservedProgressing, b.reason, nil
	}
	return b.machineBackend.Observe(ctx, ref)
}

// A running workload's timeline says why it isn't running normally, once while that lasts and not
// for a moment's trouble, and when it's over (rule 14); under a new controller too. It stays running,
// so its usage is accounted: it holds its machine's memory.
func TestTroubleWhileRunningIsNotedOnce(t *testing.T) {
	h, machines, machine, _ := newMachineHarness(t)
	b := &troubledBackend{machineBackend: machines}
	newController := func() *controller.Controller {
		return controller.New(h.st, b, testutil.Catalog(t), controller.Options{ProvisionTimeout: 10 * time.Minute}, slog.New(slog.DiscardHandler), h.clock.Now)
	}
	h.ctrl = newController()
	b.offer(machine, 6, 12*1024, cluster.Driver{Name: domain.DriverLibvirt, Accelerators: []domain.AcceleratorKind{domain.AcceleratorCPU}})
	w, err := h.svc.CreateWorkload(context.Background(), testutil.Internal, service.CreateWorkloadInput{
		Name: "dev", Kind: domain.KindVM, ImageID: "ubuntu-24.04", GPUClass: "cpu-2c-4g", GPUCount: 1, SSHPublicKey: testutil.SSHKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.expect(testutil.Internal, w.ID, domain.StateRunning)
	expect := func(when string, want ...string) {
		t.Helper()
		var got []string
		for _, r := range h.reasons(testutil.Internal, w.ID) {
			if strings.HasPrefix(r, cluster.TroublePrefix) || r == cluster.ReasonTroubleOver {
				got = append(got, r)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: notes are\n%q, want\n%q", when, got, want)
		}
		h.expect(testutil.Internal, w.ID, domain.StateRunning)
	}
	pass := func(reason string, after time.Duration) {
		t.Helper()
		h.clock.Advance(after)
		b.reason = reason
		h.reconcile()
	}
	const full, paused = "its machine's disk is full; it needs space freed there", "it's paused on its machine"
	pass("", time.Second)
	pass(full, time.Second)
	pass(full, 10*time.Second)
	pass("", time.Second)
	expect("a moment's trouble")

	pass(full, time.Second)
	pass(full, 20*time.Second)
	pass(full, time.Minute)
	expect("a full disk", cluster.TroublePrefix+full)
	h.ctrl = newController()
	pass(full, time.Minute)
	pass(full, time.Minute)
	expect("under a new controller", cluster.TroublePrefix+full)
	pass(paused, time.Minute)
	expect("then paused", cluster.TroublePrefix+full, cluster.TroublePrefix+paused)
	h.ctrl = newController()
	pass("", time.Second)
	pass("", time.Second)
	expect("over, under a new controller", cluster.TroublePrefix+full, cluster.TroublePrefix+paused, cluster.ReasonTroubleOver)
	h.ctrl = newController()
	pass("", time.Second)
	expect("still over", cluster.TroublePrefix+full, cluster.TroublePrefix+paused, cluster.ReasonTroubleOver)
}
