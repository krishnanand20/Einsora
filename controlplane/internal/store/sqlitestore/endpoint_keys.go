package sqlitestore

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Endpoint keys (ADR-0032).

const endpointKeySelect = `id, tenant_id, workload_id, created_by, name, prefix, token_hash, created_at,
	COALESCE(expires_at, ''), COALESCE(last_used_at, ''), COALESCE(revoked_at, ''), requests_per_minute`

func scanEndpointKey(row scanner) (domain.EndpointKey, error) {
	var k domain.EndpointKey
	err := row.Scan(&k.ID, &k.TenantID, &k.WorkloadID, &k.CreatedBy, &k.Name, &k.Prefix, &k.TokenHash, timeCol{&k.CreatedAt},
		optionalTimeCol{&k.ExpiresAt}, optionalTimeCol{&k.LastUsedAt}, optionalTimeCol{&k.RevokedAt}, &k.RequestsPerMinute)
	return k, err
}

func (q *queries) CreateEndpointKey(ctx context.Context, k domain.EndpointKey) error {
	res, err := q.db.ExecContext(ctx, `INSERT INTO endpoint_keys
		(id, tenant_id, workload_id, created_by, name, prefix, token_hash, created_at, expires_at, last_used_at, revoked_at,
			requests_per_minute)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM workloads WHERE id = ? AND tenant_id = ?)`,
		k.ID, k.TenantID, k.WorkloadID, k.CreatedBy, k.Name, k.Prefix, k.TokenHash, ts(k.CreatedAt),
		nullTS(k.ExpiresAt), nullTS(k.LastUsedAt), nullTS(k.RevokedAt), k.RequestsPerMinute, k.WorkloadID, k.TenantID)
	return changed(res, err, "workload")
}

func (q *queries) EndpointKeyByHash(ctx context.Context, hash string) (domain.EndpointKey, error) {
	k, err := scanEndpointKey(q.db.QueryRowContext(ctx, `SELECT `+endpointKeySelect+` FROM endpoint_keys WHERE token_hash = ?`, hash))
	return k, mapErr(err, "endpoint key")
}

func (q *queries) ListEndpointKeys(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.EndpointKey, error) {
	return collect(ctx, q, scanEndpointKey, `SELECT `+endpointKeySelect+` FROM endpoint_keys
		WHERE tenant_id = ? AND workload_id = ? ORDER BY created_at, id`, tenantID, workloadID)
}

func (q *queries) RevokeEndpointKey(ctx context.Context, tenantID, workloadID, id uuid.UUID, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE endpoint_keys SET revoked_at = COALESCE(revoked_at, ?)
		WHERE id = ? AND tenant_id = ? AND workload_id = ?`, ts(at), id, tenantID, workloadID)
	return changed(res, err, "endpoint key")
}

func (q *queries) SetEndpointKeyLimit(ctx context.Context, tenantID, workloadID, id uuid.UUID, requestsPerMinute int) error {
	res, err := q.db.ExecContext(ctx, `UPDATE endpoint_keys SET requests_per_minute = ?
		WHERE id = ? AND tenant_id = ? AND workload_id = ? AND revoked_at IS NULL`, requestsPerMinute, id, tenantID, workloadID)
	return changed(res, err, "endpoint key")
}

func (q *queries) TouchEndpointKey(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := q.db.ExecContext(ctx, `UPDATE endpoint_keys SET last_used_at = ? WHERE id = ?`, ts(at), id)
	return err
}
