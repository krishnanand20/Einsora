package service

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Endpoint replicas (ADR-0038): an endpoint runs 1 to domain.MaxReplicas copies, each a workload of
// its own, placed, accounted, and limited like any other. The endpoint is replica 1; the others are
// stopped, started, scaled, and deleted with it, never on their own.

// addReplica creates replica n of endpoint e: the same workload, waiting to be placed on its own.
// It belongs to e's creator, who it counts against, whoever added it.
func addReplica(ctx context.Context, q store.Queries, e domain.Workload, n int, reason string, now time.Time) error {
	r := domain.Workload{
		ID: uuid.Must(uuid.NewV7()), TenantID: e.TenantID, Name: e.Name, Kind: e.Kind, State: domain.StatePending,
		ImageID: e.ImageID, GPUClass: e.GPUClass, GPUCount: e.GPUCount, Params: maps.Clone(e.Params),
		CreatedBy: e.CreatedBy, UserID: e.UserID, CreatedAt: now, UpdatedAt: now, Region: e.Region,
		Fallback: slices.Clone(e.Fallback), FallbackAfter: e.FallbackAfter, ReplicaOf: e.ID, Replica: n,
	}
	if err := q.CreateWorkload(ctx, r); err != nil {
		return err
	}
	created := r
	created.State = "" // the first event comes from nowhere
	return q.AppendEvent(ctx, event(created, domain.StatePending, reason, now))
}

// replicasOf returns endpoint w's other replicas, or none for any other workload.
func replicasOf(ctx context.Context, q store.Queries, w domain.Workload) ([]domain.Workload, error) {
	if w.Kind != domain.KindEndpoint || w.IsReplica() {
		return nil, nil
	}
	return q.ListReplicas(ctx, w.TenantID, w.ID)
}

// countReplicas fills in how many replicas endpoint w has, itself included: those being deleted
// aren't counted.
func countReplicas(ctx context.Context, q store.Queries, w *domain.Workload) error {
	if w.Kind != domain.KindEndpoint || w.IsReplica() {
		return nil
	}
	rs, err := q.ListReplicas(ctx, w.TenantID, w.ID)
	if err != nil {
		return err
	}
	w.Replicas = 1 + live(rs)
	return nil
}

// countListedReplicas fills in each listed endpoint's replicas from the list itself.
func countListedReplicas(ws []domain.Workload) {
	others := map[uuid.UUID]int{}
	for _, w := range ws {
		if w.IsReplica() && w.State != domain.StateDeleting && w.State != domain.StateDeleted {
			others[w.ReplicaOf]++
		}
	}
	for i, w := range ws {
		if w.Kind == domain.KindEndpoint && !w.IsReplica() {
			ws[i].Replicas = 1 + others[w.ID]
		}
	}
}

func live(rs []domain.Workload) int {
	n := 0
	for _, r := range rs {
		if r.State != domain.StateDeleting {
			n++
		}
	}
	return n
}

// managedByEndpoint refuses action on one of an endpoint's other replicas: it's done to the
// endpoint, so an endpoint can't be left half-stopped by mistake.
func managedByEndpoint(w domain.Workload, action string) error {
	if !w.IsReplica() {
		return nil
	}
	return invalid("this is replica %d of endpoint %s (%s): %s the endpoint instead", w.Replica, w.Name, w.ReplicaOf, action)
}

// stillOffered checks w against today's catalog and the tenant's tier, which may have changed
// since it was launched.
func (s *Service) stillOffered(t domain.Tenant, w domain.Workload) error {
	img, okImage := s.catalog.Image(w.ImageID)
	gpu, okClass := s.catalog.GPUClass(w.GPUClass)
	if !okImage || !okClass {
		return invalid("its image or gpu_class is no longer offered by this installation")
	}
	_, err := catalog.CheckLaunch(t.Tier, gpu, img, w.Kind, w.Region)
	return err
}

// ScaleEndpoint sets how many replicas endpoint id runs, itself included (ADR-0038), as
// Kubernetes' scale subresource does. Added replicas must fit the limits of the endpoint's
// creator, and are added only while the endpoint waits or runs. Removing deletes those that
// aren't running first, then those on a fallback, then the highest-numbered; never the endpoint.
func (s *Service) ScaleEndpoint(ctx context.Context, p domain.Principal, id uuid.UUID, replicas int) (domain.Workload, error) {
	if replicas < 1 || replicas > domain.MaxReplicas {
		return domain.Workload{}, invalid("replicas must be between 1 and %d", domain.MaxReplicas)
	}
	return s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		if err := managedByEndpoint(*w, "scale"); err != nil {
			return err
		}
		if w.Kind != domain.KindEndpoint {
			return invalid("only model endpoints have replicas")
		}
		if w.State == domain.StateDeleting {
			return domain.Errorf(domain.CodeInvalidTransition, "this endpoint is being deleted")
		}
		rs, err := q.ListReplicas(ctx, t.ID, w.ID)
		if err != nil {
			return err
		}
		taken := map[int]bool{}
		var kept []domain.Workload
		for _, r := range rs {
			taken[r.Replica] = true // until deleted, even while being deleted
			if r.State != domain.StateDeleting {
				kept = append(kept, r)
			}
		}
		now := s.now().UTC()
		why := fmt.Sprintf("%s scaled the endpoint to %d replica(s)", p.Actor(), replicas)
		switch have := 1 + len(kept); {
		case replicas > have:
			if w.State != domain.StatePending && w.State != domain.StateQueued &&
				w.State != domain.StateProvisioning && w.State != domain.StateRunning {
				return domain.Errorf(domain.CodeInvalidTransition, "start the endpoint before adding replicas (it's %s)", w.State)
			}
			if err := s.stillOffered(t, *w); err != nil {
				return err
			}
			// They count against the account that made the endpoint, whoever adds them (ADR-0030).
			if err := checkQuota(ctx, q, t.ID, w.GPUClass, w.GPUCount*(replicas-have), w.UserID, w.UserID == p.UserID); err != nil {
				return err
			}
			for n := 2; have < replicas; n++ {
				if taken[n] {
					continue
				}
				if err := addReplica(ctx, q, *w, n, fmt.Sprintf("added as replica %d: %s", n, why), now); err != nil {
					return err
				}
				have++
			}
		case replicas < have:
			slices.SortStableFunc(kept, func(a, b domain.Workload) int {
				return cmp.Or(
					cmp.Compare(rank(a.State == domain.StateRunning), rank(b.State == domain.StateRunning)),
					cmp.Compare(rank(!onFallback(a)), rank(!onFallback(b))),
					cmp.Compare(b.Replica, a.Replica))
			})
			for _, r := range kept[:have-replicas] {
				if err := Transition(ctx, q, &r, domain.StateDeleting, "removed: "+why, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func rank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// onFallback reports whether w was placed on a class other than the one it asked for.
func onFallback(w domain.Workload) bool { return w.PlacedClass != "" && w.PlacedClass != w.GPUClass }
