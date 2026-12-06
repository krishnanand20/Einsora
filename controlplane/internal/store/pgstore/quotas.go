package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Per-person quotas and usage totals (ADR-0030).

func (q *queries) GPUsHeldBy(ctx context.Context, tenantID, userID uuid.UUID, gpuClass string) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(gpu_count), 0) FROM workloads
		WHERE tenant_id = $1 AND user_id = $2 AND state = ANY($4)
		  AND (CASE WHEN state = ANY($5) THEN COALESCE(placed_class, gpu_class) ELSE gpu_class END) = $3`,
		tenantID, userID, gpuClass, store.StatesAsStrings(domain.StatesWhere(domain.State.HoldsQuota)),
		store.StatesAsStrings(domain.StatesWhere(domain.State.HoldsCapacity))).Scan(&n)
	return n, err
}

func (q *queries) AccountQuotas(ctx context.Context, tenantID uuid.UUID) ([]domain.AccountQuota, error) {
	rows, err := q.db.Query(ctx,
		`SELECT tenant_id, user_id, gpu_class, max_gpus FROM account_quotas WHERE tenant_id = $1 ORDER BY user_id, gpu_class`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.AccountQuota, error) {
		var a domain.AccountQuota
		err := r.Scan(&a.TenantID, &a.UserID, &a.GPUClass, &a.MaxGPUs)
		return a, err
	})
}

func (q *queries) SetAccountQuota(ctx context.Context, a domain.AccountQuota) error {
	tag, err := q.db.Exec(ctx, `
		INSERT INTO account_quotas (tenant_id, user_id, gpu_class, max_gpus)
		SELECT $1, $2, $3, $4 WHERE EXISTS (SELECT 1 FROM users WHERE id = $2 AND tenant_id = $1)
		ON CONFLICT (user_id, gpu_class) DO UPDATE SET max_gpus = EXCLUDED.max_gpus`,
		a.TenantID, a.UserID, a.GPUClass, a.MaxGPUs)
	return changed(tag, err, "user")
}

func (q *queries) DeleteAccountQuota(ctx context.Context, tenantID, userID uuid.UUID, gpuClass string) error {
	tag, err := q.db.Exec(ctx, `DELETE FROM account_quotas WHERE tenant_id = $1 AND user_id = $2 AND gpu_class = $3`,
		tenantID, userID, gpuClass)
	return changed(tag, err, "account quota")
}

func (q *queries) UsageTotals(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.UsageTotal, error) {
	rows, err := q.db.Query(ctx, `
		SELECT COALESCE(w.user_id, `+nilUUID+`) AS account, r.gpu_class, r.region, count(DISTINCT r.workload_id),
			SUM(r.seconds)::bigint, SUM(r.seconds::bigint * r.gpu_count)::bigint
		FROM usage_records r JOIN workloads w ON w.id = r.workload_id
		WHERE r.tenant_id = $1 AND r.period_start >= $2 AND r.period_start < $3
		GROUP BY account, r.gpu_class, r.region
		ORDER BY account, r.gpu_class, r.region`, tenantID, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.UsageTotal, error) {
		var u domain.UsageTotal
		err := r.Scan(&u.UserID, &u.GPUClass, &u.Region, &u.Workloads, &u.Seconds, &u.GPUSeconds)
		return u, err
	})
}
