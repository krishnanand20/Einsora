package memstore

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Endpoint keys (ADR-0032).

func (q *queries) CreateEndpointKey(_ context.Context, k domain.EndpointKey) error {
	if w, ok := q.d.workloads[k.WorkloadID]; !ok || w.TenantID != k.TenantID {
		return store.NotFound("workload")
	}
	if _, ok := q.d.users[k.CreatedBy]; !ok {
		return store.NotFound("user")
	}
	if k.Name == "" || len(k.Name) > 64 {
		return domain.Errorf(domain.CodeInvalid, "a key's name is 1-64 characters")
	}
	if k.RequestsPerMinute < 0 {
		return domain.Errorf(domain.CodeInvalid, "a key's rate limit can't be negative")
	}
	for _, other := range q.d.endpointKeys {
		if other.ID == k.ID || other.TokenHash == k.TokenHash {
			return domain.Errorf(domain.CodeConflict, "endpoint key already exists")
		}
	}
	q.d.endpointKeys[k.ID] = k
	return nil
}

func (q *queries) EndpointKeyByHash(_ context.Context, hash string) (domain.EndpointKey, error) {
	for _, k := range q.d.endpointKeys {
		if k.TokenHash == hash {
			return k, nil
		}
	}
	return domain.EndpointKey{}, store.NotFound("endpoint key")
}

func (q *queries) ListEndpointKeys(_ context.Context, tenantID, workloadID uuid.UUID) ([]domain.EndpointKey, error) {
	var out []domain.EndpointKey
	for _, k := range q.d.endpointKeys {
		if k.TenantID == tenantID && k.WorkloadID == workloadID {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, func(a, b domain.EndpointKey) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID.String(), b.ID.String()))
	})
	return out, nil
}

func (q *queries) RevokeEndpointKey(_ context.Context, tenantID, workloadID, id uuid.UUID, at time.Time) error {
	k, ok := q.d.endpointKeys[id]
	if !ok || k.TenantID != tenantID || k.WorkloadID != workloadID {
		return store.NotFound("endpoint key")
	}
	if k.RevokedAt.IsZero() {
		k.RevokedAt = at
		q.d.endpointKeys[id] = k
	}
	return nil
}

func (q *queries) SetEndpointKeyLimit(_ context.Context, tenantID, workloadID, id uuid.UUID, requestsPerMinute int) error {
	k, ok := q.d.endpointKeys[id]
	if !ok || k.TenantID != tenantID || k.WorkloadID != workloadID || !k.RevokedAt.IsZero() {
		return store.NotFound("endpoint key")
	}
	if requestsPerMinute < 0 {
		return domain.Errorf(domain.CodeInvalid, "a key's rate limit can't be negative")
	}
	k.RequestsPerMinute = requestsPerMinute
	q.d.endpointKeys[id] = k
	return nil
}

func (q *queries) TouchEndpointKey(_ context.Context, id uuid.UUID, at time.Time) error {
	if k, ok := q.d.endpointKeys[id]; ok {
		k.LastUsedAt = at
		q.d.endpointKeys[id] = k
	}
	return nil
}
