package memstore

import (
	"context"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// The activity log (ADR-0031).

func (q *queries) AppendActivity(_ context.Context, a domain.Activity) error {
	if _, ok := q.d.tenants[a.TenantID]; !ok {
		return store.NotFound("tenant")
	}
	q.d.nextActivityID++
	a.ID = q.d.nextActivityID
	q.d.activity = append(q.d.activity, a)
	return nil
}

func (q *queries) ListActivity(_ context.Context, tenantID uuid.UUID, f domain.ActivityFilter) ([]domain.Activity, error) {
	var out []domain.Activity
	for i := len(q.d.activity) - 1; i >= 0; i-- { // newest first
		a := q.d.activity[i]
		switch {
		case a.TenantID != tenantID,
			!f.From.IsZero() && a.At.Before(f.From),
			!f.To.IsZero() && !a.At.Before(f.To),
			f.UserID != uuid.Nil && a.UserID != f.UserID,
			f.Before != 0 && a.ID >= f.Before:
			continue
		}
		out = append(out, a)
		if f.Limit > 0 && len(out) == f.Limit {
			break
		}
	}
	return out, nil
}
