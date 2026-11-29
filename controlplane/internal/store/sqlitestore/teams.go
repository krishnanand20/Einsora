package sqlitestore

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Teams, members, and invites (ADR-0029).

func (q *queries) ListTenants(ctx context.Context) ([]domain.Tenant, error) {
	return collect(ctx, q, scanTenant, `SELECT `+tenantCols+` FROM tenants ORDER BY slug`)
}

func (q *queries) ListUsers(ctx context.Context, tenantID uuid.UUID) ([]domain.User, error) {
	return collect(ctx, q, scanUser, `SELECT `+userSelect+` FROM users WHERE tenant_id = ? ORDER BY email`, tenantID)
}

// changed reports not found when an update changed no row.
func changed(res interface{ RowsAffected() (int64, error) }, err error, what string) error {
	if err != nil {
		return mapErr(err, what)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.NotFound(what)
	}
	return nil
}

func (q *queries) SetUserRole(ctx context.Context, tenantID, userID uuid.UUID, role domain.Role) error {
	res, err := q.db.ExecContext(ctx, `UPDATE users SET role = ? WHERE tenant_id = ? AND id = ?`, string(role), tenantID, userID)
	return changed(res, err, "user")
}

func (q *queries) SetUserDisabled(ctx context.Context, tenantID, userID uuid.UUID, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE users SET disabled_at = ? WHERE tenant_id = ? AND id = ?`, nullTS(at), tenantID, userID)
	return changed(res, err, "user")
}

func (q *queries) CountActiveOwners(ctx context.Context) (int, error) {
	var n int
	err := q.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE role = 'owner' AND disabled_at IS NULL`).Scan(&n)
	return n, err
}

const inviteCols = `id, tenant_id, email, role, token_hash, created_by, created_at, expires_at, accepted_at, revoked_at`

const inviteSelect = `id, tenant_id, email, role, token_hash, created_by, created_at, expires_at,
	COALESCE(accepted_at, ''), COALESCE(revoked_at, '')`

func scanInvite(row scanner) (domain.Invite, error) {
	var i domain.Invite
	var role string
	err := row.Scan(&i.ID, &i.TenantID, &i.Email, &role, &i.TokenHash, &i.CreatedBy, timeCol{&i.CreatedAt}, timeCol{&i.ExpiresAt},
		optionalTimeCol{&i.AcceptedAt}, optionalTimeCol{&i.RevokedAt})
	i.Role = domain.Role(role)
	return i, err
}

func (q *queries) CreateInvite(ctx context.Context, i domain.Invite) error {
	_, err := q.db.ExecContext(ctx, `INSERT INTO invites (`+inviteCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ID, i.TenantID, i.Email, string(i.Role), i.TokenHash, i.CreatedBy, ts(i.CreatedAt), ts(i.ExpiresAt), nullTS(i.AcceptedAt), nullTS(i.RevokedAt))
	return mapErr(err, "invite")
}

func (q *queries) ListInvites(ctx context.Context, tenantID uuid.UUID) ([]domain.Invite, error) {
	return collect(ctx, q, scanInvite, `SELECT `+inviteSelect+` FROM invites WHERE tenant_id = ? ORDER BY created_at, id`, tenantID)
}

func (q *queries) InviteByHash(ctx context.Context, hash string) (domain.Invite, error) {
	i, err := scanInvite(q.db.QueryRowContext(ctx, `SELECT `+inviteSelect+` FROM invites WHERE token_hash = ?`, hash))
	return i, mapErr(err, "invite")
}

func (q *queries) RevokeInvite(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE invites SET revoked_at = COALESCE(revoked_at, ?)
		WHERE tenant_id = ? AND id = ? AND accepted_at IS NULL`, ts(at), tenantID, id)
	return changed(res, err, "invite")
}

func (q *queries) AcceptInvite(ctx context.Context, id uuid.UUID, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE invites SET accepted_at = ?
		WHERE id = ? AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?`, ts(at), id, ts(at))
	return changed(res, err, "invite")
}
