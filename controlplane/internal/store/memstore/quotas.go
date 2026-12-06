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

// Per-person quotas and usage totals (ADR-0030).

type accountQuotaKey struct {
	user  uuid.UUID
	class string
}

func (q *queries) GPUsHeldBy(_ context.Context, tenantID, userID uuid.UUID, gpuClass string) (int, error) {
	n := 0
	for _, w := range q.d.workloads {
		if w.TenantID == tenantID && w.UserID == userID && w.QuotaClass() == gpuClass && w.State.HoldsQuota() {
			n += w.GPUCount
		}
	}
	return n, nil
}

func (q *queries) AccountQuotas(_ context.Context, tenantID uuid.UUID) ([]domain.AccountQuota, error) {
	var out []domain.AccountQuota
	for _, a := range q.d.accountQuota {
		if a.TenantID == tenantID {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b domain.AccountQuota) int {
		return cmp.Or(cmp.Compare(a.UserID.String(), b.UserID.String()), cmp.Compare(a.GPUClass, b.GPUClass))
	})
	return out, nil
}

func (q *queries) SetAccountQuota(_ context.Context, a domain.AccountQuota) error {
	if u, ok := q.d.users[a.UserID]; !ok || u.TenantID != a.TenantID {
		return store.NotFound("user")
	}
	if a.MaxGPUs < 0 {
		return domain.Errorf(domain.CodeInvalid, "a quota can't be negative")
	}
	q.d.accountQuota[accountQuotaKey{a.UserID, a.GPUClass}] = a
	return nil
}

func (q *queries) DeleteAccountQuota(_ context.Context, tenantID, userID uuid.UUID, gpuClass string) error {
	k := accountQuotaKey{userID, gpuClass}
	if a, ok := q.d.accountQuota[k]; !ok || a.TenantID != tenantID {
		return store.NotFound("account quota")
	}
	delete(q.d.accountQuota, k)
	return nil
}

func (q *queries) UsageTotals(_ context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.UsageTotal, error) {
	type key struct {
		user   uuid.UUID
		class  string
		region domain.Region
	}
	totals := map[key]*domain.UsageTotal{}
	workloads := map[key]map[uuid.UUID]bool{}
	for _, r := range q.d.usage {
		if r.TenantID != tenantID || r.PeriodStart.Before(from) || !r.PeriodStart.Before(to) {
			continue
		}
		k := key{q.d.workloads[r.WorkloadID].UserID, r.GPUClass, r.Region}
		t, ok := totals[k]
		if !ok {
			t = &domain.UsageTotal{UserID: k.user, GPUClass: k.class, Region: k.region}
			totals[k], workloads[k] = t, map[uuid.UUID]bool{}
		}
		t.Seconds += r.Seconds
		t.GPUSeconds += r.GPUSeconds()
		workloads[k][r.WorkloadID] = true
	}
	out := make([]domain.UsageTotal, 0, len(totals))
	for k, t := range totals {
		t.Workloads = len(workloads[k])
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b domain.UsageTotal) int {
		return cmp.Or(cmp.Compare(a.UserID.String(), b.UserID.String()), cmp.Compare(a.GPUClass, b.GPUClass), cmp.Compare(a.Region, b.Region))
	})
	return out, nil
}
