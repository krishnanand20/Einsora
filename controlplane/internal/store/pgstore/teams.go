package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Teams, members, and invites (ADR-0029).

func (q *queries) ListTenants(ctx context.Context) ([]domain.Tenant, error) {
	rows, err := q.db.Query(ctx, `SELECT `+tenantCols+` FROM tenants ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Tenant, error) { return scanTenant(r) })
}

func (q *queries) ListUsers(ctx context.Context, tenantID uuid.UUID) ([]domain.User, error) {
	rows, err := q.db.Query(ctx, `SELECT `+userCols+` FROM users WHERE tenant_id = $1 ORDER BY email`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.User, error) { return scanUser(r) })
}

// changed reports not found when an update changed no row.
func changed(tag pgconn.CommandTag, err error, what string) error {
	if err != nil {
		return mapErr(err, what)
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound(what)
	}
	return nil
}

func (q *queries) SetUserRole(ctx context.Context, tenantID, userID uuid.UUID, role domain.Role) error {
	tag, err := q.db.Exec(ctx, `UPDATE users SET role = $1 WHERE tenant_id = $2 AND id = $3`, string(role), tenantID, userID)
	return changed(tag, err, "user")
}

func (q *queries) SetUserDisabled(ctx context.Context, tenantID, userID uuid.UUID, at time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE users SET disabled_at = $1 WHERE tenant_id = $2 AND id = $3`, nullTime(at), tenantID, userID)
	return changed(tag, err, "user")
}

func (q *queries) CountActiveOwners(ctx context.Context) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'owner' AND disabled_at IS NULL`).Scan(&n)
	return n, err
}

const inviteCols = `id, tenant_id, email, role, token_hash, created_by, created_at, expires_at, accepted_at, revoked_at`

func scanInvite(row pgx.Row) (domain.Invite, error) {
	var i domain.Invite
	var role string
	var accepted, revoked *time.Time
	err := row.Scan(&i.ID, &i.TenantID, &i.Email, &role, &i.TokenHash, &i.CreatedBy, &i.CreatedAt, &i.ExpiresAt, &accepted, &revoked)
	i.Role, i.AcceptedAt, i.RevokedAt = domain.Role(role), optionalTime(accepted), optionalTime(revoked)
	return i, err
}

func (q *queries) CreateInvite(ctx context.Context, i domain.Invite) error {
	_, err := q.db.Exec(ctx, `INSERT INTO invites (`+inviteCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		i.ID, i.TenantID, i.Email, string(i.Role), i.TokenHash, i.CreatedBy, i.CreatedAt, i.ExpiresAt, nullTime(i.AcceptedAt), nullTime(i.RevokedAt))
	return mapErr(err, "invite")
}

func (q *queries) ListInvites(ctx context.Context, tenantID uuid.UUID) ([]domain.Invite, error) {
	rows, err := q.db.Query(ctx, `SELECT `+inviteCols+` FROM invites WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Invite, error) { return scanInvite(r) })
}

func (q *queries) InviteByHash(ctx context.Context, hash string) (domain.Invite, error) {
	i, err := scanInvite(q.db.QueryRow(ctx, `SELECT `+inviteCols+` FROM invites WHERE token_hash = $1 FOR UPDATE`, hash))
	return i, mapErr(err, "invite")
}

func (q *queries) RevokeInvite(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE invites SET revoked_at = COALESCE(revoked_at, $1)
		WHERE tenant_id = $2 AND id = $3 AND accepted_at IS NULL`, at, tenantID, id)
	return changed(tag, err, "invite")
}

func (q *queries) AcceptInvite(ctx context.Context, id uuid.UUID, at time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE invites SET accepted_at = $1
		WHERE id = $2 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > $1`, at, id)
	return changed(tag, err, "invite")
}
