package loadtest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// Many machines' agents syncing with the hub at once, on SQLite: every sync is answered with the
// machine's own workloads, and only those. A real agent waits up to 20 seconds in a sync when nothing
// changes; here a sync waits at most a millisecond, so every one is a full round trip: far more syncs
// than real agents send.
func TestLoadAgents(t *testing.T) {
	loadOnly(t)
	d := phase()
	st := openSQLite(t)
	ctx := context.Background()
	hub := agents.New(st, testutil.Catalog(t), agents.Options{AllowSim: true, PollTimeout: time.Millisecond},
		slog.New(slog.DiscardHandler), nil)

	type agent struct {
		id        uuid.UUID
		mine      map[uuid.UUID]bool
		desired   []protocol.Desired
		gen       uint64
		inventory bool
	}
	const machines = 100
	all := make([]*agent, machines)
	for i := range all {
		m, err := agents.RegisterLocal(ctx, st, uuid.Nil, "internal", fmt.Sprintf("box-%d", i), "darwin", "arm64", domain.RegionLocal, testutil.T0)
		if err != nil {
			t.Fatal(err)
		}
		a := &agent{id: m.ID, mine: map[uuid.UUID]bool{}, inventory: true}
		err = st.InTx(ctx, func(q store.Queries) error {
			for j := range 2 {
				w := domain.Workload{ID: uuid.New(), TenantID: m.TenantID, Name: fmt.Sprintf("nb-%d-%d", i, j), Kind: domain.KindNotebook,
					State: domain.StateRunning, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g", PlacedClass: "cpu-2c-8g", GPUCount: 1,
					MachineID: m.ID, Driver: domain.DriverSim, Attempt: 1, Region: domain.RegionLocal, CreatedBy: "admin@example.test",
					CreatedAt: testutil.T0, UpdatedAt: testutil.T0}
				a.mine[w.ID] = true
				if err := q.CreateWorkload(ctx, w); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		all[i] = a
	}
	inventory := &protocol.Inventory{AgentVersion: "load", OS: "darwin", Arch: "arm64", CPUs: 12, MemoryMiB: 36 * 1024, UsableCPUs: 10,
		UsableMemoryMiB: 30 * 1024, Accelerators: []domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M3 Pro", Count: 1, MemoryMiB: 36 * 1024}},
		Drivers: []protocol.Driver{{Name: domain.DriverSim, Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple, domain.AcceleratorCPU}}}}
	before := runtime.NumGoroutine()

	r := hammer(fmt.Sprintf("hub: %d agents syncing", machines), machines, d, func(c int) (int, error) {
		a := all[c]
		req := protocol.SyncRequest{Version: protocol.Version, Generation: a.gen, Applied: a.gen, Statuses: []protocol.Status{}}
		if a.inventory {
			req.Inventory = inventory
		}
		for _, w := range a.desired {
			if w.Mode == protocol.ModeRun {
				req.Statuses = append(req.Statuses, protocol.Status{ID: w.ID, Attempt: w.Attempt, State: protocol.StateReady,
					Access: &protocol.Access{Token: "t0ken"}})
			}
		}
		resp, err := hub.Sync(ctx, a.id, req)
		if err != nil {
			return 0, err
		}
		a.gen, a.inventory, a.desired = resp.Generation, resp.SendInventory, resp.Workloads
		for _, w := range resp.Workloads {
			if !a.mine[w.ID] {
				return http.StatusConflict, nil // another machine's workload
			}
		}
		if len(resp.Workloads) != len(a.mine) && !resp.SendInventory {
			return http.StatusPreconditionFailed, nil // its own workloads, missing
		}
		return http.StatusOK, nil
	})
	r.log(t)
	r.only(t, http.StatusOK)
	// Each machine's ready workloads are reachable through its relay, and only through its own.
	for _, a := range all {
		r := &idleRelay{done: make(chan struct{})}
		hub.Relay(a.id, r)
		for id := range a.mine {
			if _, _, ok := hub.Target(a.id, id); !ok {
				t.Fatalf("machine %s's ready workload isn't reachable after the load", a.id)
			}
			if _, _, ok := hub.Target(all[(slices.Index(all, a)+1)%machines].id, id); ok {
				t.Fatalf("machine %s's workload is reachable through another machine", a.id)
			}
		}
		_ = r.Close()
	}
	settles(t, before)
}

// idleRelay is a machine's relay that's connected and opens nothing.
type idleRelay struct {
	done chan struct{}
	once sync.Once
}

func (r *idleRelay) Dial(context.Context, uuid.UUID) (net.Conn, error) {
	return nil, errors.New("not dialed")
}
func (r *idleRelay) Done() <-chan struct{} { return r.done }
func (r *idleRelay) Close() error          { r.once.Do(func() { close(r.done) }); return nil }
