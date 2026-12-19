package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Replicas that restart on their own (ADR-0040): a failed endpoint replica's restarts in a row and
// when it starts again, set only while it's failed, found by region once due, and taken by the
// controller only while still scheduled.
func testRestarts(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	failedEndpoint := func(region domain.Region) domain.Workload {
		w := domain.Workload{ID: uuid.New(), TenantID: a.ID, Name: "llm", Kind: domain.KindEndpoint, State: domain.StateFailed,
			ImageID: "img", GPUClass: "l40s-48gb", GPUCount: 1, Params: map[string]string{}, CreatedBy: "test",
			CreatedAt: t0, UpdatedAt: t0, Region: region}
		tx(t, st, func(q store.Queries) error { return q.CreateWorkload(ctx, w) })
		return w
	}
	e, sooner, abroad := failedEndpoint(domain.RegionLocal), failedEndpoint(domain.RegionLocal), failedEndpoint("eu-fra-1")
	notebook := workload(t, st, a, domain.StatePending, 1)
	tx(t, st, func(q store.Queries) error {
		return q.UpdateWorkloadState(ctx, notebook.ID, domain.StatePending, domain.StateFailed, t0)
	})
	get := func(id uuid.UUID) domain.Workload {
		var w domain.Workload
		tx(t, st, func(q store.Queries) error {
			var err error
			w, err = q.GetWorkload(ctx, a.ID, id)
			return err
		})
		return w
	}
	at := t0.Add(20 * time.Second)
	tx(t, st, func(q store.Queries) error {
		for _, s := range []struct {
			w  domain.Workload
			at time.Time
		}{{e, at}, {sooner, t0.Add(10 * time.Second)}, {abroad, t0}} {
			if err := q.SetRestart(ctx, a.ID, s.w.ID, domain.StateFailed, 2, s.at); err != nil {
				return err
			}
		}
		return nil
	})
	if got := get(e.ID); got.Restarts != 2 || !got.RestartAt.Equal(at) {
		t.Errorf("after SetRestart: restarts %d at %v; want 2 at %v", got.Restarts, got.RestartAt, at)
	}
	due := func(now time.Time) []uuid.UUID {
		var ids []uuid.UUID
		tx(t, st, func(q store.Queries) error {
			ws, err := q.WorkloadsToRestart(ctx, domain.RegionLocal, now)
			for _, w := range ws {
				ids = append(ids, w.ID)
			}
			return err
		})
		return ids
	}
	if got := due(t0.Add(5 * time.Second)); len(got) != 0 {
		t.Errorf("due before any restart = %v; want none (another region's isn't this one's)", got)
	}
	if got := due(at); len(got) != 2 || got[0] != sooner.ID || got[1] != e.ID {
		t.Errorf("due at %v = %v; want the sooner one, then the other", at, got)
	}

	for name, update := range map[string]func(store.Queries) error{
		"a restart for a workload that isn't failed": func(q store.Queries) error {
			return q.SetRestart(ctx, a.ID, e.ID, domain.StateRunning, 1, at)
		},
		"a restart for a notebook": func(q store.Queries) error {
			return q.SetRestart(ctx, a.ID, notebook.ID, domain.StateFailed, 1, at)
		},
	} {
		if err := st.InTx(ctx, update); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	if err := st.InTx(ctx, func(q store.Queries) error {
		return q.SetRestart(ctx, a.ID, e.ID, domain.StatePending, 0, time.Time{})
	}); !isConflict(err) {
		t.Errorf("SetRestart of a workload no longer pending = %v; want a conflict", err)
	}
	for name, update := range map[string]func(store.Queries) error{
		"SetRestart of another team's workload": func(q store.Queries) error {
			return q.SetRestart(ctx, b.ID, e.ID, domain.StateFailed, 0, time.Time{})
		},
		"ClaimRestart of another team's workload": func(q store.Queries) error { return q.ClaimRestart(ctx, b.ID, e.ID) },
		"SetRestart of an unknown workload": func(q store.Queries) error {
			return q.SetRestart(ctx, a.ID, uuid.New(), domain.StateFailed, 0, time.Time{})
		},
		"ClaimRestart of an unknown workload": func(q store.Queries) error { return q.ClaimRestart(ctx, a.ID, uuid.New()) },
	} {
		if err := st.InTx(ctx, update); !domain.IsNotFound(err) {
			t.Errorf("%s = %v; want not found", name, err)
		}
	}
	if got := get(e.ID); got.Restarts != 2 || !got.RestartAt.Equal(at) {
		t.Errorf("after refused updates: restarts %d at %v; want them unchanged", got.Restarts, got.RestartAt)
	}

	tx(t, st, func(q store.Queries) error { return q.ClaimRestart(ctx, a.ID, e.ID) })
	if got := get(e.ID); got.Restarts != 2 || !got.RestartAt.IsZero() {
		t.Errorf("after ClaimRestart: restarts %d at %v; want 2, and none scheduled", got.Restarts, got.RestartAt)
	}
	if err := st.InTx(ctx, func(q store.Queries) error { return q.ClaimRestart(ctx, a.ID, e.ID) }); !isConflict(err) {
		t.Errorf("claiming a restart twice = %v; want a conflict", err)
	}
	tx(t, st, func(q store.Queries) error {
		return q.UpdateWorkloadState(ctx, e.ID, domain.StateFailed, domain.StatePending, t0)
	})
	if err := st.InTx(ctx, func(q store.Queries) error { return q.ClaimRestart(ctx, a.ID, e.ID) }); !isConflict(err) {
		t.Errorf("claiming a restart of a workload no longer failed = %v; want a conflict", err)
	}
	tx(t, st, func(q store.Queries) error { return q.SetRestart(ctx, a.ID, e.ID, domain.StatePending, 0, time.Time{}) })
	if got := get(e.ID); got.Restarts != 0 {
		t.Errorf("after its count was reset: %d restarts", got.Restarts)
	}
	// Leaving failed, however it does, clears a scheduled restart in the same update.
	tx(t, st, func(q store.Queries) error {
		return q.UpdateWorkloadState(ctx, sooner.ID, domain.StateFailed, domain.StateDeleting, t0)
	})
	if got := get(sooner.ID); got.State != domain.StateDeleting || got.Restarts != 2 || !got.RestartAt.IsZero() {
		t.Errorf("after leaving failed: %s, restarts %d at %v; want its restart cleared, its count kept", got.State, got.Restarts, got.RestartAt)
	}
}

func isConflict(err error) bool {
	code, _ := domain.CodeOf(err)
	return code == domain.CodeConflict
}
