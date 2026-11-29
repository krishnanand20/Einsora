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

// Teams, members, and invites (ADR-0029).

func (q *queries) ListTenants(context.Context) ([]domain.Tenant, error) {
	out := make([]domain.Tenant, 0, len(q.d.tenants))
	for _, t := range q.d.tenants {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b domain.Tenant) int { return cmp.Compare(a.Slug, b.Slug) })
	return out, nil
}

func (q *queries) ListUsers(_ context.Context, tenantID uuid.UUID) ([]domain.User, error) {
	var out []domain.User
	for _, u := range q.d.users {
		if u.TenantID == tenantID {
			out = append(out, u)
		}
	}
	slices.SortFunc(out, func(a, b domain.User) int { return cmp.Compare(a.Email, b.Email) })
	return out, nil
}

// teamUser is a team's account, or not found.
func (q *queries) teamUser(tenantID, userID uuid.UUID) (domain.User, error) {
	u, ok := q.d.users[userID]
	if !ok || u.TenantID != tenantID {
		return domain.User{}, store.NotFound("user")
	}
	return u, nil
}

func (q *queries) SetUserRole(_ context.Context, tenantID, userID uuid.UUID, role domain.Role) error {
	u, err := q.teamUser(tenantID, userID)
	if err != nil {
		return err
	}
	if !role.Valid() {
		return domain.Errorf(domain.CodeInvalid, "invalid role %q", role)
	}
	u.Role = role
	q.d.users[userID] = u
	return nil
}

func (q *queries) SetUserDisabled(_ context.Context, tenantID, userID uuid.UUID, at time.Time) error {
	u, err := q.teamUser(tenantID, userID)
	if err != nil {
		return err
	}
	u.DisabledAt = at.UTC()
	if at.IsZero() {
		u.DisabledAt = time.Time{}
	}
	q.d.users[userID] = u
	return nil
}

func (q *queries) CountActiveOwners(context.Context) (int, error) {
	n := 0
	for _, u := range q.d.users {
		if u.Role == domain.RoleOwner && u.DisabledAt.IsZero() {
			n++
		}
	}
	return n, nil
}

func (q *queries) CreateInvite(_ context.Context, i domain.Invite) error {
	if _, ok := q.d.tenants[i.TenantID]; !ok {
		return store.NotFound("invite")
	}
	if _, ok := q.d.users[i.CreatedBy]; !ok {
		return store.NotFound("invite")
	}
	if i.Role != domain.RoleAdmin && i.Role != domain.RoleMember {
		return domain.Errorf(domain.CodeInvalid, "invalid invite role %q", i.Role)
	}
	for id, existing := range q.d.invites {
		if id == i.ID || existing.TokenHash == i.TokenHash {
			return domain.Errorf(domain.CodeConflict, "invite already exists")
		}
	}
	q.d.invites[i.ID] = i
	return nil
}

func (q *queries) ListInvites(_ context.Context, tenantID uuid.UUID) ([]domain.Invite, error) {
	var out []domain.Invite
	for _, i := range q.d.invites {
		if i.TenantID == tenantID {
			out = append(out, i)
		}
	}
	slices.SortFunc(out, func(a, b domain.Invite) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID.String(), b.ID.String()))
	})
	return out, nil
}

func (q *queries) InviteByHash(_ context.Context, hash string) (domain.Invite, error) {
	for _, i := range q.d.invites {
		if i.TokenHash == hash {
			return i, nil
		}
	}
	return domain.Invite{}, store.NotFound("invite")
}

func (q *queries) RevokeInvite(_ context.Context, tenantID, id uuid.UUID, at time.Time) error {
	i, ok := q.d.invites[id]
	if !ok || i.TenantID != tenantID || !i.AcceptedAt.IsZero() {
		return store.NotFound("invite")
	}
	if i.RevokedAt.IsZero() {
		i.RevokedAt = at.UTC()
	}
	q.d.invites[id] = i
	return nil
}

func (q *queries) AcceptInvite(_ context.Context, id uuid.UUID, at time.Time) error {
	i, ok := q.d.invites[id]
	if !ok || !i.Usable(at) {
		return store.NotFound("invite")
	}
	i.AcceptedAt = at.UTC()
	q.d.invites[id] = i
	return nil
}
