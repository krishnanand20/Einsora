package sqlitestore

import (
	"context"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// The activity log (ADR-0031).

func (q *queries) AppendActivity(ctx context.Context, a domain.Activity) error {
	_, err := q.db.ExecContext(ctx, `INSERT INTO activity
		(tenant_id, at, request_id, actor, user_id, credential, action, target, detail, status, error_code)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.TenantID, ts(a.At), a.RequestID, a.Actor, nullID(a.UserID), a.Credential, a.Action, a.Target, a.Detail, a.Status, a.ErrorCode)
	return mapErr(err, "tenant")
}

func (q *queries) ListActivity(ctx context.Context, tenantID uuid.UUID, f domain.ActivityFilter) ([]domain.Activity, error) {
	opt := func(set bool, v string) string { // '' leaves a filter out
		if !set {
			return ""
		}
		return v
	}
	limit := f.Limit
	if limit <= 0 {
		limit = -1 // SQLite: no limit
	}
	user := opt(f.UserID != uuid.Nil, f.UserID.String())
	return collect(ctx, q, func(r scanner) (domain.Activity, error) {
		var a domain.Activity
		err := r.Scan(&a.ID, &a.TenantID, timeCol{&a.At}, &a.RequestID, &a.Actor, &a.UserID, &a.Credential, &a.Action,
			&a.Target, &a.Detail, &a.Status, &a.ErrorCode)
		return a, err
	}, `SELECT id, tenant_id, at, request_id, actor, COALESCE(user_id, ''), credential, action, target, detail, status, error_code
		FROM activity
		WHERE tenant_id = ?
			AND (? = '' OR at >= ?) AND (? = '' OR at < ?)
			AND (? = '' OR user_id = ?)
			AND (? = 0 OR id < ?)
		ORDER BY id DESC LIMIT ?`,
		tenantID,
		opt(!f.From.IsZero(), ts(f.From)), opt(!f.From.IsZero(), ts(f.From)),
		opt(!f.To.IsZero(), ts(f.To)), opt(!f.To.IsZero(), ts(f.To)),
		user, user,
		f.Before, f.Before,
		limit)
}
