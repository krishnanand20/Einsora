package service

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Teams, roles, and invites (ADR-0029). A team is a tenant. The owner runs the instance and acts in
// every team; an admin organizes their team; a member sees their own workloads.

const (
	// InviteTTL is how long an invite link works.
	InviteTTL = 7 * 24 * time.Hour
	// InvitePrefix marks invite tokens, so they're recognizable (and findable by secret scanners).
	InvitePrefix = "tsi_"
	// defaultTeamQuota is how many of each class a new team may hold at once, until its quotas are
	// set one by one.
	defaultTeamQuota = 2
)

var errInvite = domain.Errorf(domain.CodeUnauthenticated, "this invite can't be used: it may have been used, revoked, or have expired; ask for a new one")

// seesTeam and sees are domain.Principal's rules (SeesTeam, Sees), which the access proxy uses too.
func seesTeam(p domain.Principal) bool { return p.SeesTeam() }

func sees(p domain.Principal, w domain.Workload) bool { return p.Sees(w) }

// visible keeps the workloads p may see.
func visible(p domain.Principal, ws []domain.Workload) []domain.Workload {
	if seesTeam(p) {
		return ws
	}
	out := ws[:0:0]
	for _, w := range ws {
		if sees(p, w) {
			out = append(out, w)
		}
	}
	return out
}

// hiddenWorkload is what p gets for a workload it mayn't see: not found, like another team's, so
// its existence doesn't leak (rule 8).
func hiddenWorkload() error { return store.NotFound("workload") }

func requireTeamAdmin(p domain.Principal) error {
	if !seesTeam(p) {
		return domain.Errorf(domain.CodeForbidden, "only the team's admins can do that")
	}
	return nil
}

func requireOwner(p domain.Principal) error {
	if p.Role != domain.RoleOwner {
		return domain.Errorf(domain.CodeForbidden, "only the instance's owner can do that")
	}
	return nil
}

// InTeam is p acting in team (a slug). The owner may act in any team; anyone else only in their
// own, and another team is not found (rule 8). An empty team is p's own.
func (s *Service) InTeam(ctx context.Context, p domain.Principal, team string) (domain.Principal, error) {
	if team == "" || team == p.TenantSlug {
		return p, nil
	}
	notFound := domain.Errorf(domain.CodeNotFound, "team %q not found", team)
	if p.Role != domain.RoleOwner || !domain.ValidSlug(team) {
		return p, notFound
	}
	err := s.store.InTx(ctx, func(q store.Queries) error {
		_, err := q.TenantBySlug(ctx, team)
		if domain.IsNotFound(err) {
			return notFound
		}
		return err
	})
	if err != nil {
		return p, err
	}
	p.TenantSlug = team
	return p, nil
}

// CreateTeamInput is a new team. Trusted teams are the owner's own people, who may run native
// workloads on the owner's machines (the trust matrix); everyone else is invited.
type CreateTeamInput struct {
	Slug    string
	Name    string
	Trusted bool
	// GPUs is how many of each class the team may hold at once; 0 means the default.
	GPUs int
}

// CreateTeam creates a team, with a quota on every class. Only the owner creates teams.
func (s *Service) CreateTeam(ctx context.Context, p domain.Principal, in CreateTeamInput) (domain.Tenant, error) {
	if err := requireOwner(p); err != nil {
		return domain.Tenant{}, err
	}
	if !domain.ValidSlug(in.Slug) {
		return domain.Tenant{}, invalid("a team's name for URLs must be 1-40 lowercase letters, digits, or '-'")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = in.Slug
	}
	if len(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
		return domain.Tenant{}, invalid("a team's display name must be at most 80 printable characters")
	}
	gpus := in.GPUs
	if gpus == 0 {
		gpus = defaultTeamQuota
	}
	if gpus < 1 || gpus > ownerQuota {
		return domain.Tenant{}, invalid("a team's GPUs per class must be between 1 and %d", ownerQuota)
	}
	tier := domain.TierUntrusted
	if in.Trusted {
		tier = domain.TierTrusted
	}
	t := domain.Tenant{ID: uuid.Must(uuid.NewV7()), Slug: in.Slug, Name: name, Tier: tier, CreatedAt: s.now().UTC()}
	err := s.store.InTx(ctx, func(q store.Queries) error {
		if err := q.CreateTenant(ctx, t); err != nil {
			if code, _ := domain.CodeOf(err); code == domain.CodeConflict {
				return domain.Errorf(domain.CodeConflict, "a team named %q already exists", in.Slug)
			}
			return err
		}
		for _, g := range s.catalog.GPUClasses {
			if err := q.SetQuota(ctx, domain.Quota{TenantID: t.ID, GPUClass: g.ID, MaxGPUs: gpus}); err != nil {
				return err
			}
		}
		return nil
	})
	return t, err
}

// ListTeams lists every team for the owner, and the caller's own for anyone else.
func (s *Service) ListTeams(ctx context.Context, p domain.Principal) ([]domain.Tenant, error) {
	if p.Role == domain.RoleOwner {
		var out []domain.Tenant
		err := s.store.InTx(ctx, func(q store.Queries) error {
			var err error
			out, err = q.ListTenants(ctx)
			return err
		})
		return out, err
	}
	var out []domain.Tenant
	err := s.withTenant(ctx, p, func(_ store.Queries, t domain.Tenant) error {
		out = []domain.Tenant{t}
		return nil
	})
	return out, err
}

// CreatedInvite is a new invite, with its token, which is shown only now.
type CreatedInvite struct {
	Invite domain.Invite
	Token  string
}

// CreateInvite invites email into p's team with role (member, or admin). The link it makes is the
// only way in: Einsora sends no email (ADR-0029). Into a trusted team, whose people run code natively
// on its machines, only the instance's owner invites.
func (s *Service) CreateInvite(ctx context.Context, p domain.Principal, email string, role domain.Role) (CreatedInvite, error) {
	if err := requireAccount(p); err != nil {
		return CreatedInvite{}, err
	}
	if err := requireTeamAdmin(p); err != nil {
		return CreatedInvite{}, err
	}
	email, ok := domain.NormalizeEmail(email)
	if !ok {
		return CreatedInvite{}, invalid("that doesn't look like an email address")
	}
	if role == "" {
		role = domain.RoleMember
	}
	if role != domain.RoleMember && role != domain.RoleAdmin {
		return CreatedInvite{}, invalid("an invite's role is member or admin")
	}
	token, hash, err := credential.NewToken(InvitePrefix)
	if err != nil {
		return CreatedInvite{}, err
	}
	now := s.now().UTC()
	out := CreatedInvite{Token: token, Invite: domain.Invite{ID: uuid.Must(uuid.NewV7()), Email: email, Role: role, TokenHash: hash,
		CreatedBy: p.UserID, CreatedAt: now, ExpiresAt: now.Add(InviteTTL)}}
	err = s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		if t.Tier == domain.TierTrusted && p.Role != domain.RoleOwner {
			return domain.Errorf(domain.CodeForbidden, "only the instance's owner invites people into a trusted team: they run code natively on its machines")
		}
		if _, err := q.UserByEmail(ctx, email); err == nil {
			return domain.Errorf(domain.CodeConflict, "%s already has an account", email)
		} else if !domain.IsNotFound(err) {
			return err
		}
		open, err := q.ListInvites(ctx, t.ID)
		if err != nil {
			return err
		}
		for _, i := range open {
			if i.Email == email && i.Usable(now) {
				return domain.Errorf(domain.CodeConflict, "%s already has an open invite to this team; revoke it to make a new one", email)
			}
		}
		out.Invite.TenantID = t.ID
		return q.CreateInvite(ctx, out.Invite)
	})
	if err != nil {
		return CreatedInvite{}, err
	}
	return out, nil
}

// ListInvites lists p's team's invites, used and unused, for its admins.
func (s *Service) ListInvites(ctx context.Context, p domain.Principal) ([]domain.Invite, error) {
	if err := requireTeamAdmin(p); err != nil {
		return nil, err
	}
	var out []domain.Invite
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		out, err = q.ListInvites(ctx, t.ID)
		return err
	})
	return out, err
}

// RevokeInvite stops an unused invite from working.
func (s *Service) RevokeInvite(ctx context.Context, p domain.Principal, id uuid.UUID) error {
	if err := requireTeamAdmin(p); err != nil {
		return err
	}
	return s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		return q.RevokeInvite(ctx, t.ID, id, s.now().UTC())
	})
}

// InvitePreview is what an invite link offers, shown before the invited person picks a password.
type InvitePreview struct {
	Team      domain.Tenant
	Email     string
	Role      domain.Role
	ExpiresAt time.Time
}

// PreviewInvite says which team, address, and role a usable invite is for. Guessing is limited like
// sign-in; an unusable invite is the same error as an unknown one.
func (s *Service) PreviewInvite(ctx context.Context, token, client string) (InvitePreview, error) {
	now := s.now().UTC()
	end, err := s.beginAttempt(now, "invite", client)
	if err != nil {
		return InvitePreview{}, err
	}
	inv, team, err := s.findInvite(ctx, now, token)
	end(errors.Is(err, errInvite))
	if err != nil {
		return InvitePreview{}, err
	}
	return InvitePreview{Team: team, Email: inv.Email, Role: inv.Role, ExpiresAt: inv.ExpiresAt}, nil
}

// findInvite is the usable invite token names, and its team; errInvite if there's none.
func (s *Service) findInvite(ctx context.Context, now time.Time, token string) (domain.Invite, domain.Tenant, error) {
	if !strings.HasPrefix(token, InvitePrefix) || len(token) > 128 {
		return domain.Invite{}, domain.Tenant{}, errInvite
	}
	var inv domain.Invite
	var team domain.Tenant
	err := s.store.InTx(ctx, func(q store.Queries) error {
		var err error
		if inv, err = q.InviteByHash(ctx, credential.HashToken(token)); err != nil {
			return err
		}
		team, err = q.TenantByID(ctx, inv.TenantID)
		return err
	})
	switch {
	case domain.IsNotFound(err):
		return domain.Invite{}, domain.Tenant{}, errInvite
	case err != nil:
		return domain.Invite{}, domain.Tenant{}, err
	case !inv.Usable(now):
		return domain.Invite{}, domain.Tenant{}, errInvite
	}
	return inv, team, nil
}

// AcceptInvite creates the invited account with password, in the invite's team and role, and signs
// it in: it returns the new session's token. Guessing is limited like sign-in.
func (s *Service) AcceptInvite(ctx context.Context, token, password, client string) (string, domain.User, error) {
	now := s.now().UTC()
	end, err := s.beginAttempt(now, "invite", client)
	if err != nil {
		return "", domain.User{}, err
	}
	failed := true // until the invite checks out
	defer func() { end(failed) }()
	inv, _, err := s.findInvite(ctx, now, token)
	if err != nil {
		failed = errors.Is(err, errInvite)
		return "", domain.User{}, err
	}
	failed = false // a real invite: from here on, mistakes aren't guesses
	if err := credential.CheckNewPassword(password, inv.Email); err != nil {
		return "", domain.User{}, domain.Errorf(domain.CodeInvalid, "%v", err)
	}
	var passwordHash string
	var hashErr error
	if err := s.withHashSlot(ctx, func() { passwordHash, hashErr = credential.HashPassword(password) }); err != nil {
		return "", domain.User{}, err // slow on purpose, so outside any transaction
	}
	if hashErr != nil {
		return "", domain.User{}, hashErr
	}
	session, sessionHash, err := credential.NewToken("")
	if err != nil {
		return "", domain.User{}, err
	}
	u := domain.User{ID: uuid.Must(uuid.NewV7()), TenantID: inv.TenantID, Email: inv.Email, PasswordHash: passwordHash, Role: inv.Role, CreatedAt: now}
	err = s.store.InTx(ctx, func(q store.Queries) error {
		if err := q.LockUsers(ctx); err != nil {
			return err
		}
		// Checked again: it may have been used or revoked while the password was hashed.
		if err := q.AcceptInvite(ctx, inv.ID, now); domain.IsNotFound(err) {
			return errInvite
		} else if err != nil {
			return err
		}
		if _, err := q.UserByEmail(ctx, inv.Email); err == nil {
			return domain.Errorf(domain.CodeConflict, "%s already has an account; sign in instead", inv.Email)
		} else if !domain.IsNotFound(err) {
			return err
		}
		if err := q.CreateUser(ctx, u); err != nil {
			return err
		}
		return q.CreateSession(ctx, domain.Session{TokenHash: sessionHash, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(SessionTTL)})
	})
	if err != nil {
		return "", domain.User{}, err
	}
	return session, u, nil
}

// ListMembers lists the accounts in p's team, for its admins.
func (s *Service) ListMembers(ctx context.Context, p domain.Principal) ([]domain.User, error) {
	if err := requireTeamAdmin(p); err != nil {
		return nil, err
	}
	var out []domain.User
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		out, err = q.ListUsers(ctx, t.ID)
		return err
	})
	return out, err
}

// MemberChange changes an account: its role (empty: unchanged), and whether it's disabled (nil:
// unchanged).
type MemberChange struct {
	Role     domain.Role
	Disabled *bool
}

// ChangeMember changes an account in p's team. Admins move accounts between member and admin, and
// disable or re-enable them; only an owner changes an owner, or makes one, in a trusted team. Nobody
// changes their own account this way, and the last owner can't be disabled or demoted. A disabled
// account's sessions and API tokens stop working at once; its workloads keep running.
func (s *Service) ChangeMember(ctx context.Context, p domain.Principal, id uuid.UUID, ch MemberChange) (domain.User, error) {
	if err := requireTeamAdmin(p); err != nil {
		return domain.User{}, err
	}
	if ch.Role != "" && !ch.Role.Valid() {
		return domain.User{}, invalid("a role is owner, admin, or member")
	}
	var u domain.User
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		if err := q.LockUsers(ctx); err != nil {
			return err
		}
		var err error
		if u, err = q.UserByID(ctx, id); domain.IsNotFound(err) || err == nil && u.TenantID != t.ID {
			return domain.Errorf(domain.CodeNotFound, "member not found")
		} else if err != nil {
			return err
		}
		if u.ID == p.UserID {
			return domain.Errorf(domain.CodeForbidden, "you can't change your own role or disable yourself")
		}
		owner := p.Role == domain.RoleOwner
		if (u.Role == domain.RoleOwner || ch.Role == domain.RoleOwner) && !owner {
			return domain.Errorf(domain.CodeForbidden, "only an owner can change an owner, or make one")
		}
		if ch.Role == domain.RoleOwner && t.Tier != domain.TierTrusted {
			return domain.Errorf(domain.CodeForbidden, "owners are only in trusted teams: an owner acts in every team")
		}
		losesOwner := u.Role == domain.RoleOwner && u.DisabledAt.IsZero() &&
			(ch.Role != "" && ch.Role != domain.RoleOwner || ch.Disabled != nil && *ch.Disabled)
		if losesOwner {
			if n, err := q.CountActiveOwners(ctx); err != nil {
				return err
			} else if n <= 1 {
				return domain.Errorf(domain.CodeConflict, "that's the last owner: make another owner first")
			}
		}
		if ch.Role != "" && ch.Role != u.Role {
			if err := q.SetUserRole(ctx, t.ID, u.ID, ch.Role); err != nil {
				return err
			}
			u.Role = ch.Role
		}
		if ch.Disabled != nil {
			at := time.Time{}
			if *ch.Disabled {
				at = s.now().UTC()
				if err := q.DeleteOtherSessions(ctx, u.ID, ""); err != nil {
					return err
				}
			}
			if err := q.SetUserDisabled(ctx, t.ID, u.ID, at); err != nil {
				return err
			}
			u.DisabledAt = at
		}
		return nil
	})
	return u, err
}
