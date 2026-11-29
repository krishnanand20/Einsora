package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// testTeams (ADR-0029): accounts keep their role; a team's members, and its invites, are its own;
// an invite is accepted once, while it's usable; and a workload keeps the account that made it.
func testTeams(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	user := func(tn domain.Tenant, email string, role domain.Role) domain.User {
		t.Helper()
		u := domain.User{ID: uuid.New(), TenantID: tn.ID, Email: email, PasswordHash: "hash", Role: role, CreatedAt: t0}
		tx(t, st, func(q store.Queries) error { return q.CreateUser(ctx, u) })
		return u
	}
	owner := user(a, "owner@example.com", domain.RoleOwner)
	admin := user(a, "admin@example.com", domain.RoleAdmin)
	member := user(a, "member@example.com", "") // unset: the least role
	other := user(b, "other@example.com", domain.RoleMember)
	notFound := func(what string, fn func(store.Queries) error) {
		t.Helper()
		if err := st.InTx(ctx, fn); !domain.IsNotFound(err) {
			t.Errorf("%s = %v, want not found", what, err)
		}
	}

	tx(t, st, func(q store.Queries) error {
		teams, err := q.ListTenants(ctx)
		if err != nil || len(teams) != 2 || teams[0].Slug != "alpha" || teams[1].Slug != "bravo" {
			t.Errorf("ListTenants = %+v, %v", teams, err)
		}
		got, err := q.UserByID(ctx, member.ID)
		if err != nil || got.Role != domain.RoleMember {
			t.Errorf("a user stored without a role = %+v, %v; want member", got, err)
		}
		users, err := q.ListUsers(ctx, a.ID)
		if err != nil || len(users) != 3 || users[0].Email != "admin@example.com" || users[1].Role != domain.RoleMember || users[2].Role != domain.RoleOwner {
			t.Errorf("ListUsers(alpha) = %+v, %v", users, err)
		}
		if n, err := q.CountActiveOwners(ctx); err != nil || n != 1 {
			t.Errorf("CountActiveOwners = %d, %v", n, err)
		}
		return nil
	})

	// Changing an account: only within its own team.
	notFound("SetUserRole for another team's account", func(q store.Queries) error { return q.SetUserRole(ctx, b.ID, member.ID, domain.RoleAdmin) })
	notFound("SetUserDisabled for another team's account", func(q store.Queries) error { return q.SetUserDisabled(ctx, b.ID, member.ID, t0) })
	if err := st.InTx(ctx, func(q store.Queries) error { return q.SetUserRole(ctx, a.ID, member.ID, "boss") }); err == nil {
		t.Error("an unknown role was stored")
	}
	tx(t, st, func(q store.Queries) error {
		if err := q.SetUserRole(ctx, a.ID, admin.ID, domain.RoleMember); err != nil {
			return err
		}
		if err := q.SetUserDisabled(ctx, a.ID, owner.ID, t0.Add(time.Hour)); err != nil {
			return err
		}
		got, err := q.UserByID(ctx, owner.ID)
		if err != nil || !got.DisabledAt.Equal(t0.Add(time.Hour)) {
			t.Errorf("disabled owner = %+v, %v", got, err)
		}
		if n, err := q.CountActiveOwners(ctx); err != nil || n != 0 {
			t.Errorf("CountActiveOwners with the owner disabled = %d, %v", n, err)
		}
		if err := q.SetUserDisabled(ctx, a.ID, owner.ID, time.Time{}); err != nil {
			return err
		}
		got, err = q.UserByID(ctx, owner.ID)
		if err != nil || !got.DisabledAt.IsZero() {
			t.Errorf("re-enabled owner = %+v, %v", got, err)
		}
		got, err = q.UserByID(ctx, admin.ID)
		if err != nil || got.Role != domain.RoleMember {
			t.Errorf("demoted admin = %+v, %v", got, err)
		}
		return nil
	})

	// Invites.
	inv := domain.Invite{ID: uuid.New(), TenantID: a.ID, Email: "new@example.com", Role: domain.RoleMember, TokenHash: "invite-hash",
		CreatedBy: owner.ID, CreatedAt: t0, ExpiresAt: t0.Add(7 * 24 * time.Hour)}
	tx(t, st, func(q store.Queries) error { return q.CreateInvite(ctx, inv) })
	for name, bad := range map[string]domain.Invite{
		"an owner invite": {ID: uuid.New(), TenantID: a.ID, Email: "x@example.com", Role: domain.RoleOwner, TokenHash: "h1", CreatedBy: owner.ID, CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)},
		"a reused token":  {ID: uuid.New(), TenantID: a.ID, Email: "y@example.com", Role: domain.RoleMember, TokenHash: "invite-hash", CreatedBy: owner.ID, CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)},
	} {
		if err := st.InTx(ctx, func(q store.Queries) error { return q.CreateInvite(ctx, bad) }); err == nil {
			t.Errorf("stored %s", name)
		}
	}
	tx(t, st, func(q store.Queries) error {
		got, err := q.InviteByHash(ctx, "invite-hash")
		if err != nil || got.ID != inv.ID || got.Role != domain.RoleMember || got.Email != inv.Email || !got.ExpiresAt.Equal(inv.ExpiresAt) || !got.Usable(t0) {
			t.Errorf("InviteByHash = %+v, %v", got, err)
		}
		if list, err := q.ListInvites(ctx, b.ID); err != nil || len(list) != 0 {
			t.Errorf("another team's invites = %+v, %v", list, err)
		}
		if list, err := q.ListInvites(ctx, a.ID); err != nil || len(list) != 1 {
			t.Errorf("ListInvites(alpha) = %+v, %v", list, err)
		}
		return nil
	})
	notFound("InviteByHash for an unknown token", func(q store.Queries) error { _, err := q.InviteByHash(ctx, "unknown"); return err })
	notFound("RevokeInvite from another team", func(q store.Queries) error { return q.RevokeInvite(ctx, b.ID, inv.ID, t0) })
	notFound("AcceptInvite once it's expired", func(q store.Queries) error { return q.AcceptInvite(ctx, inv.ID, inv.ExpiresAt) })
	tx(t, st, func(q store.Queries) error { return q.AcceptInvite(ctx, inv.ID, t0.Add(time.Minute)) })
	notFound("AcceptInvite twice", func(q store.Queries) error { return q.AcceptInvite(ctx, inv.ID, t0.Add(2*time.Minute)) })
	notFound("RevokeInvite once accepted", func(q store.Queries) error { return q.RevokeInvite(ctx, a.ID, inv.ID, t0) })

	revoked := inv
	revoked.ID, revoked.TokenHash, revoked.Email = uuid.New(), "revoked-hash", "later@example.com"
	tx(t, st, func(q store.Queries) error { return q.CreateInvite(ctx, revoked) })
	tx(t, st, func(q store.Queries) error { return q.RevokeInvite(ctx, a.ID, revoked.ID, t0) })
	notFound("AcceptInvite once revoked", func(q store.Queries) error { return q.AcceptInvite(ctx, revoked.ID, t0.Add(time.Minute)) })
	tx(t, st, func(q store.Queries) error {
		got, err := q.InviteByHash(ctx, "revoked-hash")
		if err != nil || got.RevokedAt.IsZero() || got.Usable(t0) {
			t.Errorf("revoked invite = %+v, %v", got, err)
		}
		return nil
	})

	// A workload keeps the account that made it; none is kept as none.
	w := workload(t, st, a, domain.StatePending, 1)
	mine := domain.Workload{ID: uuid.New(), TenantID: a.ID, Name: "mine", Kind: domain.KindNotebook, State: domain.StatePending,
		ImageID: "img", GPUClass: "l40s-48gb", GPUCount: 1, Params: map[string]string{}, CreatedBy: member.Email, UserID: member.ID,
		CreatedAt: t0, UpdatedAt: t0, Region: domain.RegionLocal}
	tx(t, st, func(q store.Queries) error { return q.CreateWorkload(ctx, mine) })
	stranger := mine
	stranger.ID, stranger.UserID = uuid.New(), uuid.New()
	if err := st.InTx(ctx, func(q store.Queries) error { return q.CreateWorkload(ctx, stranger) }); err == nil {
		t.Error("stored a workload made by an account that doesn't exist")
	}
	tx(t, st, func(q store.Queries) error {
		got, err := q.GetWorkload(ctx, a.ID, mine.ID)
		if err != nil || got.UserID != member.ID {
			t.Errorf("workload's account = %v, %v; want %v", got.UserID, err, member.ID)
		}
		got, err = q.GetWorkload(ctx, a.ID, w.ID)
		if err != nil || got.UserID != uuid.Nil {
			t.Errorf("workload without an account = %v, %v", got.UserID, err)
		}
		if users, err := q.ListUsers(ctx, b.ID); err != nil || len(users) != 1 || users[0].ID != other.ID {
			t.Errorf("ListUsers(bravo) = %+v, %v; want only its own account", users, err)
		}
		return nil
	})
}
