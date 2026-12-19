package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Moving back from a fallback (ADR-0039). The controller moves an endpoint back on its own when it
// can do so without a pause. Anything else on a fallback is moved back when its user asks: it stops,
// then starts again, on the class it asked for if that has room.

// MoveBack restarts workload id, which runs on a fallback, so it can run on the class it asked for.
// A notebook or VM loses what's in memory; an endpoint is unavailable while it starts unless another
// of its replicas serves. On an endpoint it applies to every one of its replicas on a fallback.
func (s *Service) MoveBack(ctx context.Context, p domain.Principal, id uuid.UUID) (domain.Workload, error) {
	return s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		if err := managedByEndpoint(*w, "move back"); err != nil {
			return err
		}
		rs, err := replicasOf(ctx, q, *w)
		if err != nil {
			return err
		}
		var moving []*domain.Workload
		for _, r := range append([]*domain.Workload{w}, ptrs(rs)...) {
			if (r.State == domain.StateProvisioning || r.State == domain.StateRunning) && r.OnFallback() && !r.Restarting {
				moving = append(moving, r)
			}
		}
		switch {
		case len(moving) > 0:
		case len(rs) > 0:
			return domain.Errorf(domain.CodeInvalidTransition, "none of this endpoint's replicas is provisioning or running on a fallback")
		case w.Restarting:
			return domain.Errorf(domain.CodeInvalidTransition, "it's already moving back to %s", w.GPUClass)
		case w.State != domain.StateProvisioning && w.State != domain.StateRunning:
			return domain.Errorf(domain.CodeInvalidTransition, "only a workload provisioning or running on a fallback can be moved back (this one is %s)", w.State)
		default:
			return domain.Errorf(domain.CodeInvalidTransition, "it already runs on the class it asked for, %s", w.GPUClass)
		}
		if err := s.stillOffered(t, *w); err != nil {
			return err
		}
		// They'll count against the class they asked for, and the account that made them, whoever asks.
		if err := checkQuota(ctx, q, t.ID, w.GPUClass, w.GPUCount*len(moving), w.UserID, w.UserID == p.UserID); err != nil {
			return err
		}
		reason := fmt.Sprintf("move back to %s requested by %s: it stops on %%s, then starts again, on %s if it has room", w.GPUClass, p.Actor(), w.GPUClass)
		for _, r := range moving {
			if err := q.SetRestarting(ctx, r.TenantID, r.ID, r.State, true); err != nil {
				return err
			}
			r.Restarting = true
			if err := Transition(ctx, q, r, domain.StateStopping, fmt.Sprintf(reason, r.PlacedClass), s.now()); err != nil {
				return err
			}
		}
		return nil
	})
}
