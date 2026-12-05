package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// The activity log (ADR-0031).

func (q *queries) AppendActivity(ctx context.Context, a domain.Activity) error {
	_, err := q.db.Exec(ctx, `INSERT INTO activity
		(tenant_id, at, request_id, actor, user_id, credential, action, target, detail, status, error_code)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		a.TenantID, a.At, a.RequestID, a.Actor, nullID(a.UserID), a.Credential, a.Action, a.Target, a.Detail, a.Status, a.ErrorCode)
	return mapErr(err, "tenant")
}

func (q *queries) ListActivity(ctx context.Context, tenantID uuid.UUID, f domain.ActivityFilter) ([]domain.Activity, error) {
	optTime := func(t time.Time) *time.Time { // nil leaves a filter out
		if t.IsZero() {
			return nil
		}
		return &t
	}
	var limit *int // nil: no limit
	if f.Limit > 0 {
		limit = &f.Limit
	}
	rows, err := q.db.Query(ctx, `
		SELECT id, tenant_id, at, request_id, actor, COALESCE(user_id, `+nilUUID+`), credential, action, target, detail, status, error_code
		FROM activity
		WHERE tenant_id = $1
			AND ($2::timestamptz IS NULL OR at >= $2) AND ($3::timestamptz IS NULL OR at < $3)
			AND ($4::uuid IS NULL OR user_id = $4)
			AND ($5::bigint = 0 OR id < $5)
		ORDER BY id DESC LIMIT $6`,
		tenantID, optTime(f.From), optTime(f.To), nullID(f.UserID), f.Before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Activity, error) {
		var a domain.Activity
		err := r.Scan(&a.ID, &a.TenantID, &a.At, &a.RequestID, &a.Actor, &a.UserID, &a.Credential, &a.Action,
			&a.Target, &a.Detail, &a.Status, &a.ErrorCode)
		return a, err
	})
}
