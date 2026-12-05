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

// Inference usage (ADR-0033).

type inferenceKey struct {
	workload   uuid.UUID
	period     time.Time
	via        domain.AuthMethod
	credential uuid.UUID
}

func (q *queries) AddInferenceUsage(_ context.Context, u domain.InferenceUsage) error {
	if w, ok := q.d.workloads[u.WorkloadID]; !ok || w.TenantID != u.TenantID {
		return store.NotFound("workload")
	}
	if u.Via != domain.AuthEndpointKey && u.Via != domain.AuthToken {
		return domain.Errorf(domain.CodeInvalid, "inference usage is by endpoint key or API token")
	}
	k := inferenceKey{u.WorkloadID, u.PeriodStart.UTC(), u.Via, u.CredentialID}
	sum := q.d.inference[k]
	if sum.WorkloadID == uuid.Nil {
		sum = u
		sum.PeriodStart = k.period
	} else {
		sum.Requests += u.Requests
		sum.Errors += u.Errors
		sum.PromptTokens += u.PromptTokens
		sum.CompletionTokens += u.CompletionTokens
		sum.Unreported += u.Unreported
		sum.Limited += u.Limited
	}
	q.d.inference[k] = sum
	return nil
}

func (q *queries) InferenceUsage(_ context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.InferenceUsage, error) {
	type key struct {
		workload   uuid.UUID
		via        domain.AuthMethod
		credential uuid.UUID
		user       uuid.UUID
	}
	sums := map[key]*domain.InferenceUsage{}
	for k, u := range q.d.inference {
		if u.TenantID != tenantID || k.period.Before(from) || !k.period.Before(to) {
			continue
		}
		g := key{k.workload, k.via, k.credential, u.UserID}
		s, ok := sums[g]
		if !ok {
			s = &domain.InferenceUsage{TenantID: tenantID, WorkloadID: k.workload, Via: k.via, CredentialID: k.credential, UserID: u.UserID}
			sums[g] = s
		}
		s.Requests += u.Requests
		s.Errors += u.Errors
		s.PromptTokens += u.PromptTokens
		s.CompletionTokens += u.CompletionTokens
		s.Unreported += u.Unreported
		s.Limited += u.Limited
	}
	out := make([]domain.InferenceUsage, 0, len(sums))
	for _, s := range sums {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b domain.InferenceUsage) int {
		return cmp.Or(cmp.Compare(a.WorkloadID.String(), b.WorkloadID.String()), cmp.Compare(a.Via, b.Via),
			cmp.Compare(a.CredentialID.String(), b.CredentialID.String()))
	})
	return out, nil
}
