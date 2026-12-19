package storetest

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Endpoint replicas (ADR-0038): workloads of their own, naming their endpoint, one per number, and
// listed only to the endpoint's own team.
func testReplicas(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	endpoint := domain.Workload{ID: uuid.New(), TenantID: a.ID, Name: "llm", Kind: domain.KindEndpoint, State: domain.StatePending,
		ImageID: "img", GPUClass: "l40s-48gb", GPUCount: 1, Params: map[string]string{}, CreatedBy: "test",
		CreatedAt: t0, UpdatedAt: t0, Region: domain.RegionLocal}
	tx(t, st, func(q store.Queries) error { return q.CreateWorkload(ctx, endpoint) })
	notebook := workload(t, st, a, domain.StatePending, 1)
	replica := func(n int) domain.Workload {
		r := endpoint
		r.ID, r.ReplicaOf, r.Replica = uuid.New(), endpoint.ID, n
		return r
	}
	three, two := replica(3), replica(2)
	tx(t, st, func(q store.Queries) error {
		for _, r := range []domain.Workload{three, two} {
			if err := q.CreateWorkload(ctx, r); err != nil {
				return err
			}
		}
		return nil
	})

	tx(t, st, func(q store.Queries) error {
		got, err := q.ListReplicas(ctx, a.ID, endpoint.ID)
		if err != nil || len(got) != 2 || got[0].ID != two.ID || got[1].ID != three.ID ||
			got[0].ReplicaOf != endpoint.ID || got[0].Replica != 2 || got[1].Replica != 3 {
			t.Errorf("ListReplicas = %+v, %v; want replicas 2 and 3, by number", got, err)
		}
		if self, err := q.GetWorkload(ctx, a.ID, endpoint.ID); err != nil || self.Replica != 1 || self.IsReplica() {
			t.Errorf("the endpoint = %+v, %v; want replica 1 of itself", self, err)
		}
		if other, err := q.ListReplicas(ctx, b.ID, endpoint.ID); err != nil || len(other) != 0 {
			t.Errorf("another team's ListReplicas = %v, %v; want none", other, err)
		}
		if none, err := q.ListReplicas(ctx, a.ID, two.ID); err != nil || len(none) != 0 {
			t.Errorf("a replica's replicas = %v, %v; want none", none, err)
		}
		// The gateway's one query: the endpoint, then its replicas by number.
		e, rs, err := q.GetWorkloadAndReplicas(ctx, a.ID, endpoint.ID)
		if err != nil || e.ID != endpoint.ID || len(rs) != 2 || rs[0].ID != two.ID || rs[1].ID != three.ID {
			t.Errorf("GetWorkloadAndReplicas = %+v, %+v, %v; want the endpoint, then replicas 2 and 3", e, rs, err)
		}
		if self, rs, err := q.GetWorkloadAndReplicas(ctx, a.ID, two.ID); err != nil || self.ID != two.ID || len(rs) != 0 {
			t.Errorf("GetWorkloadAndReplicas of a replica = %+v, %+v, %v; want it alone", self, rs, err)
		}
		for name, id := range map[string]uuid.UUID{"another team's": endpoint.ID, "an unknown": uuid.New()} {
			tenant := b.ID
			if name == "an unknown" {
				tenant = a.ID
			}
			if _, rs, err := q.GetWorkloadAndReplicas(ctx, tenant, id); !domain.IsNotFound(err) || len(rs) != 0 {
				t.Errorf("GetWorkloadAndReplicas of %s endpoint = %+v, %v; want not found", name, rs, err)
			}
		}
		return nil
	})

	for name, r := range map[string]domain.Workload{
		"a number taken":               replica(2),
		"a number past the most":       replica(domain.MaxReplicas + 1),
		"a number without an endpoint": func() domain.Workload { r := replica(2); r.ReplicaOf = uuid.Nil; return r }(),
		"number 1 of an endpoint":      replica(1),
		"an endpoint that isn't":       func() domain.Workload { r := replica(4); r.ReplicaOf = uuid.New(); return r }(),
		"another team's endpoint":      func() domain.Workload { r := replica(4); r.TenantID = b.ID; return r }(),
		"a replica's replica":          func() domain.Workload { r := replica(4); r.ReplicaOf = two.ID; return r }(),
		"a notebook's":                 func() domain.Workload { r := replica(4); r.ReplicaOf = notebook.ID; return r }(),
	} {
		if err := st.InTx(ctx, func(q store.Queries) error { return q.CreateWorkload(ctx, r) }); err == nil {
			t.Errorf("%s: created; want refused", name)
		}
	}

	// A deleted replica's number is free again, and it isn't listed.
	tx(t, st, func(q store.Queries) error {
		for _, to := range []domain.State{domain.StateDeleting, domain.StateDeleted} {
			from := domain.StatePending
			if to == domain.StateDeleted {
				from = domain.StateDeleting
			}
			if err := q.UpdateWorkloadState(ctx, two.ID, from, to, t0); err != nil {
				return err
			}
		}
		return q.CreateWorkload(ctx, replica(2))
	})
	tx(t, st, func(q store.Queries) error {
		got, err := q.ListReplicas(ctx, a.ID, endpoint.ID)
		if err != nil || len(got) != 2 || got[0].ID == two.ID {
			t.Errorf("after a deleted replica 2 was replaced: %+v, %v", got, err)
		}
		if _, rs, err := q.GetWorkloadAndReplicas(ctx, a.ID, endpoint.ID); err != nil || len(rs) != 2 || rs[0].ID == two.ID {
			t.Errorf("GetWorkloadAndReplicas after replica 2 was replaced = %+v, %v; want the deleted one left out", rs, err)
		}
		return nil
	})

	testMovingBack(t, st, a, b, endpoint, three, notebook)
}

// Moving back from a fallback (ADR-0039): a replica takes the place of another of its own endpoint's
// replicas, or of the endpoint, until that's cleared; and a workload is marked as restarting.
func testMovingBack(t *testing.T, st store.Store, a, b domain.Tenant, endpoint, three, notebook domain.Workload) {
	ctx := context.Background()
	taking := func(n int, replaces uuid.UUID) domain.Workload {
		r := endpoint
		r.ID, r.ReplicaOf, r.Replica, r.Replaces = uuid.New(), endpoint.ID, n, replaces
		return r
	}
	five, six := taking(5, three.ID), taking(6, endpoint.ID)
	tx(t, st, func(q store.Queries) error {
		for _, r := range []domain.Workload{five, six} {
			if err := q.CreateWorkload(ctx, r); err != nil {
				return err
			}
		}
		return nil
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
	if got := get(five.ID); got.Replaces != three.ID || !got.TakingPlace() {
		t.Errorf("replica 5 = %+v; want it taking replica 3's place", got)
	}
	if got := get(six.ID); got.Replaces != endpoint.ID {
		t.Errorf("replica 6 = %+v; want it taking the endpoint's place", got)
	}
	tx(t, st, func(q store.Queries) error { return q.ClearReplaces(ctx, a.ID, five.ID) })
	if got := get(five.ID); got.TakingPlace() {
		t.Errorf("replica 5 after ClearReplaces = %+v; want an ordinary replica", got)
	}

	if got := get(notebook.ID); got.Restarting {
		t.Errorf("a new workload is restarting: %+v", got)
	}
	notebook = get(notebook.ID)
	tx(t, st, func(q store.Queries) error { return q.SetRestarting(ctx, a.ID, notebook.ID, notebook.State, true) })
	if got := get(notebook.ID); !got.Restarting {
		t.Errorf("after SetRestarting(true): %+v", got)
	}
	tx(t, st, func(q store.Queries) error { return q.SetRestarting(ctx, a.ID, notebook.ID, notebook.State, false) })
	if got := get(notebook.ID); got.Restarting {
		t.Errorf("after SetRestarting(false): %+v", got)
	}
	six = get(six.ID)
	for name, update := range map[string]func(store.Queries) error{
		"ClearReplaces of an unknown workload":     func(q store.Queries) error { return q.ClearReplaces(ctx, a.ID, uuid.New()) },
		"SetRestarting of an unknown workload":     func(q store.Queries) error { return q.SetRestarting(ctx, a.ID, uuid.New(), domain.StatePending, true) },
		"ClearReplaces of another team's replica":  func(q store.Queries) error { return q.ClearReplaces(ctx, b.ID, six.ID) },
		"SetRestarting of another team's workload": func(q store.Queries) error { return q.SetRestarting(ctx, b.ID, notebook.ID, notebook.State, true) },
	} {
		if err := st.InTx(ctx, update); !domain.IsNotFound(err) {
			t.Errorf("%s = %v; want not found", name, err)
		}
	}
	if got := get(six.ID); got.Replaces != endpoint.ID {
		t.Errorf("replica 6 after another team cleared it = %+v; want it unchanged", got)
	}
	if got := get(notebook.ID); got.Restarting {
		t.Errorf("the notebook after another team marked it = %+v; want it unchanged", got)
	}
	// A compare-and-swap, as UpdateWorkloadState: one that has moved on since it was read is a conflict.
	stale := domain.StateStopping
	if notebook.State == stale {
		stale = domain.StateRunning
	}
	err := st.InTx(ctx, func(q store.Queries) error { return q.SetRestarting(ctx, a.ID, notebook.ID, stale, true) })
	if code, _ := domain.CodeOf(err); code != domain.CodeConflict {
		t.Errorf("SetRestarting of a workload no longer %s = %v; want a conflict", stale, err)
	}
	if got := get(notebook.ID); got.Restarting {
		t.Errorf("the notebook after a stale SetRestarting = %+v; want it unchanged", got)
	}

	var other domain.Workload // another endpoint in the same team
	tx(t, st, func(q store.Queries) error {
		other = endpoint
		other.ID = uuid.New()
		return q.CreateWorkload(ctx, other)
	})
	for name, r := range map[string]domain.Workload{
		"another endpoint's replica": taking(7, other.ID),
		"a notebook":                 taking(7, notebook.ID),
		"an unknown workload":        taking(7, uuid.New()),
		"another team's replica":     func() domain.Workload { r := taking(7, three.ID); r.TenantID = b.ID; return r }(),
		"not as a replica": func() domain.Workload {
			r := taking(7, three.ID)
			r.ReplicaOf, r.Replica = uuid.Nil, 1
			return r
		}(),
	} {
		if err := st.InTx(ctx, func(q store.Queries) error { return q.CreateWorkload(ctx, r) }); err == nil {
			t.Errorf("taking the place of %s: created; want refused", name)
		}
	}
}
