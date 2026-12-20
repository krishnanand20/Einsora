package controller_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/fake"
	"github.com/krishnanand20/einsora/controlplane/internal/controller"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// machineBackend is the fake backend reporting machines, as the agent backend does; a test changes
// what they offer between passes.
type machineBackend struct {
	*fake.Backend
	mu       sync.Mutex
	capacity cluster.Capacity
}

func (b *machineBackend) Capacity(context.Context) (cluster.Capacity, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.capacity, nil
}

func (b *machineBackend) offer(machine uuid.UUID, vcpus int, memMiB int64, drivers ...cluster.Driver) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.capacity = cluster.Capacity{Machines: []cluster.MachineCapacity{{ID: machine, VCPUs: vcpus, MemoryMiB: memMiB, Drivers: drivers}}}
}

// newMachineHarness is a harness whose backend reports one machine of the internal team's, and makes
// a new controller, as after a restart, on the same store.
func newMachineHarness(t *testing.T) (h *harness, b *machineBackend, machine uuid.UUID, newController func() *controller.Controller) {
	ctx := context.Background()
	st := testutil.SeededStore(t)
	cat := testutil.Catalog(t)
	clock := testutil.NewClock(testutil.T0)
	b = &machineBackend{Backend: fake.New(nil)}
	newController = func() *controller.Controller {
		return controller.New(st, b, cat, controller.Options{ProvisionTimeout: 10 * time.Minute}, slog.New(slog.DiscardHandler), clock.Now)
	}
	h = &harness{t: t, st: st, svc: service.New(st, cat, clock.Now), ctrl: newController(), backend: b.Backend, clock: clock, logs: &bytes.Buffer{}}
	machine = uuid.New()
	if err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, testutil.Internal.TenantSlug)
		if err != nil {
			return err
		}
		return q.CreateMachine(ctx, domain.Machine{ID: machine, TenantID: tn.ID, Name: "pc", Region: domain.RegionLocal, OS: "linux",
			Arch: "arm64", CPUs: 8, MemoryMiB: 16 * 1024, Sharing: domain.SharingPrivate, LastSeenAt: testutil.T0, CreatedAt: testutil.T0})
	}); err != nil {
		t.Fatal(err)
	}
	return h, b, machine, newController
}

var docker = cluster.Driver{Name: domain.DriverDocker, Accelerators: []domain.AcceleratorKind{domain.AcceleratorCPU}}

// A queued workload's timeline says when what it waits for changes (rule 14), once per change and
// after a restart too, but not for new numbers about the same thing.
func TestAChangeInWhatAWorkloadWaitsForIsNotedOnce(t *testing.T) {
	ctx := context.Background()
	h, b, machine, newController := newMachineHarness(t)
	w, err := h.svc.CreateWorkload(ctx, testutil.Internal, service.CreateWorkloadInput{
		Name: "nb", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-4g", GPUCount: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	waiting := func(want ...string) {
		t.Helper()
		var got []string
		for _, r := range h.reasons(testutil.Internal, w.ID) {
			if strings.HasPrefix(r, "waiting for ") {
				got = append(got, r)
			}
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("waiting reasons:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	noDriver := "waiting for a machine with a driver that runs notebooks on cpu-2c-4g: none here has one yet"

	// Online, with no driver for it yet.
	b.offer(machine, 6, 12*1024)
	h.reconcile()
	h.reconcile()
	waiting(noDriver)

	// Docker arrives while this controller is down, with room for one unit of the two. The next
	// controller reads the timeline and says what changed, once.
	b.offer(machine, 2, 6*1024, docker)
	h.ctrl = newController()
	h.reconcile()
	h.reconcile()
	waiting(noDriver, "waiting for cpu-2c-4g capacity: requested 2 unit(s), 1 free")

	// Less room, the same thing to wait for: new numbers aren't noted.
	b.offer(machine, 1, 2*1024, docker)
	h.reconcile()
	waiting(noDriver, "waiting for cpu-2c-4g capacity: requested 2 unit(s), 1 free")

	// Its driver goes away again: noted.
	b.offer(machine, 6, 12*1024)
	h.reconcile()
	waiting(noDriver, "waiting for cpu-2c-4g capacity: requested 2 unit(s), 1 free", noDriver)

	// Room for both units: admitted.
	b.offer(machine, 6, 12*1024, docker)
	h.reconcile()
	if got := h.state(testutil.Internal, w.ID); got == domain.StateQueued || got == domain.StatePending {
		t.Fatalf("state = %s; want it admitted", got)
	}
}

// A fallback that can't be used is said once while it waits, even as what it waits for changes in
// between; a different reason is said again.
func TestAFallbackThatCantBeUsedIsNotedOncePerReason(t *testing.T) {
	h, b, machine, _ := newMachineHarness(t)
	w := h.createWithFallback(testutil.Internal, "nb", "cpu-2c-8g", []string{"cpu-2c-4g"}, "")
	b.offer(machine, 6, 12*1024)
	h.reconcile()
	b.offer(machine, 1, 2*1024, docker)
	h.reconcile()
	h.reconcile()
	b.offer(machine, 6, 12*1024)
	h.reconcile()
	noDriver := "waiting for a machine with a driver that runs notebooks on cpu-2c-8g: none here has one yet"
	want := []string{"created by ops@einsora.test", noDriver,
		"none of its fallbacks can be used yet: cpu-2c-4g has no room; still waiting for cpu-2c-8g or one of them",
		"waiting for cpu-2c-8g capacity: requested 1 unit(s), 0 free", noDriver}
	if got := h.reasons(testutil.Internal, w.ID); !slices.Equal(got, want) {
		t.Fatalf("timeline:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
