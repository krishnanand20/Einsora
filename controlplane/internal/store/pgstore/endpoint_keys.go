package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Endpoint keys (ADR-0032).

const endpointKeyCols = `id, tenant_id, workload_id, created_by, name, prefix, token_hash, created_at, expires_at, last_used_at, revoked_at,
	requests_per_minute`

func scanEndpointKey(row pgx.Row) (domain.EndpointKey, error) {
	var k domain.EndpointKey
	var expires, lastUsed, revoked *time.Time
	err := row.Scan(&k.ID, &k.TenantID, &k.WorkloadID, &k.CreatedBy, &k.Name, &k.Prefix, &k.TokenHash, &k.CreatedAt, &expires, &lastUsed, &revoked,
		&k.RequestsPerMinute)
	k.ExpiresAt, k.LastUsedAt, k.RevokedAt = optionalTime(expires), optionalTime(lastUsed), optionalTime(revoked)
	return k, err
}

func (q *queries) CreateEndpointKey(ctx context.Context, k domain.EndpointKey) error {
	tag, err := q.db.Exec(ctx, `INSERT INTO endpoint_keys (`+endpointKeyCols+`)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12 WHERE EXISTS (SELECT 1 FROM workloads WHERE id = $3 AND tenant_id = $2)`,
		k.ID, k.TenantID, k.WorkloadID, k.CreatedBy, k.Name, k.Prefix, k.TokenHash, k.CreatedAt,
		nullTime(k.ExpiresAt), nullTime(k.LastUsedAt), nullTime(k.RevokedAt), k.RequestsPerMinute)
	return changed(tag, err, "workload")
}

func (q *queries) EndpointKeyByHash(ctx context.Context, hash string) (domain.EndpointKey, error) {
	k, err := scanEndpointKey(q.db.QueryRow(ctx, `SELECT `+endpointKeyCols+` FROM endpoint_keys WHERE token_hash = $1`, hash))
	return k, mapErr(err, "endpoint key")
}

func (q *queries) ListEndpointKeys(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.EndpointKey, error) {
	rows, err := q.db.Query(ctx, `SELECT `+endpointKeyCols+` FROM endpoint_keys
		WHERE tenant_id = $1 AND workload_id = $2 ORDER BY created_at, id`, tenantID, workloadID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.EndpointKey, error) { return scanEndpointKey(r) })
}

func (q *queries) RevokeEndpointKey(ctx context.Context, tenantID, workloadID, id uuid.UUID, at time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE endpoint_keys SET revoked_at = COALESCE(revoked_at, $1)
		WHERE id = $2 AND tenant_id = $3 AND workload_id = $4`, at, id, tenantID, workloadID)
	return changed(tag, err, "endpoint key")
}

func (q *queries) SetEndpointKeyLimit(ctx context.Context, tenantID, workloadID, id uuid.UUID, requestsPerMinute int) error {
	tag, err := q.db.Exec(ctx, `UPDATE endpoint_keys SET requests_per_minute = $1
		WHERE id = $2 AND tenant_id = $3 AND workload_id = $4 AND revoked_at IS NULL`, requestsPerMinute, id, tenantID, workloadID)
	return changed(tag, err, "endpoint key")
}

func (q *queries) TouchEndpointKey(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := q.db.Exec(ctx, `UPDATE endpoint_keys SET last_used_at = $1 WHERE id = $2`, at, id)
	return err
}
