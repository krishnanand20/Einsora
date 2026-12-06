package sqlitestore

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Per-person quotas and usage totals (ADR-0030).

// quotaClassIs matches workloads whose domain.Workload.QuotaClass is the last argument, given the
// states that hold capacity before it: the class held once admitted, the class asked for before.
const quotaClassIs = `(CASE WHEN state IN (SELECT value FROM json_each(?)) THEN COALESCE(placed_class, gpu_class) ELSE gpu_class END) = ?`

func (q *queries) GPUsHeldBy(ctx context.Context, tenantID, userID uuid.UUID, gpuClass string) (int, error) {
	var n int
	err := q.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(gpu_count), 0) FROM workloads
		WHERE tenant_id = ? AND user_id = ? AND state IN (SELECT value FROM json_each(?)) AND `+quotaClassIs+``,
		tenantID, userID, statesJSON(domain.StatesWhere(domain.State.HoldsQuota)), statesJSON(domain.StatesWhere(domain.State.HoldsCapacity)), gpuClass).Scan(&n)
	return n, err
}

func (q *queries) AccountQuotas(ctx context.Context, tenantID uuid.UUID) ([]domain.AccountQuota, error) {
	return collect(ctx, q, func(r scanner) (domain.AccountQuota, error) {
		var a domain.AccountQuota
		err := r.Scan(&a.TenantID, &a.UserID, &a.GPUClass, &a.MaxGPUs)
		return a, err
	}, `SELECT tenant_id, user_id, gpu_class, max_gpus FROM account_quotas WHERE tenant_id = ? ORDER BY user_id, gpu_class`, tenantID)
}

func (q *queries) SetAccountQuota(ctx context.Context, a domain.AccountQuota) error {
	res, err := q.db.ExecContext(ctx, `
		INSERT INTO account_quotas (tenant_id, user_id, gpu_class, max_gpus)
		SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM users WHERE id = ? AND tenant_id = ?)
		ON CONFLICT (user_id, gpu_class) DO UPDATE SET max_gpus = excluded.max_gpus`,
		a.TenantID, a.UserID, a.GPUClass, a.MaxGPUs, a.UserID, a.TenantID)
	return changed(res, err, "user")
}

func (q *queries) DeleteAccountQuota(ctx context.Context, tenantID, userID uuid.UUID, gpuClass string) error {
	res, err := q.db.ExecContext(ctx, `DELETE FROM account_quotas WHERE tenant_id = ? AND user_id = ? AND gpu_class = ?`,
		tenantID, userID, gpuClass)
	return changed(res, err, "account quota")
}

func (q *queries) UsageTotals(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.UsageTotal, error) {
	return collect(ctx, q, func(r scanner) (domain.UsageTotal, error) {
		var u domain.UsageTotal
		err := r.Scan(&u.UserID, &u.GPUClass, &u.Region, &u.Workloads, &u.Seconds, &u.GPUSeconds)
		return u, err
	}, `SELECT COALESCE(w.user_id, ''), r.gpu_class, r.region, COUNT(DISTINCT r.workload_id), SUM(r.seconds), SUM(r.seconds * r.gpu_count)
		FROM usage_records r JOIN workloads w ON w.id = r.workload_id
		WHERE r.tenant_id = ? AND r.period_start >= ? AND r.period_start < ?
		GROUP BY COALESCE(w.user_id, ''), r.gpu_class, r.region
		ORDER BY COALESCE(w.user_id, ''), r.gpu_class, r.region`, tenantID, ts(from), ts(to))
}
