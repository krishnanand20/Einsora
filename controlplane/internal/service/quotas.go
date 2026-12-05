package service

import (
	"cmp"
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Per-person GPU limits (ADR-0030). Every limit counts GPUs of one class held at once. A team's
// quota is set by the instance's owner, who divides their machines between teams. A team's admins
// may cap what each person holds, and give an account its own cap instead; the team's quota still
// applies. The strictest limit wins.

// maxQuota bounds any one limit, so a typo can't make one meaningless.
const maxQuota = 10000

// personLimit is account's cap on quota's class: its own, if its team's admins set one, or else the
// team's per-person cap; nil for none.
func personLimit(ctx context.Context, q store.Queries, tenantID, account uuid.UUID, quota domain.Quota) (limit *int, own bool, err error) {
	accounts, err := q.AccountQuotas(ctx, tenantID)
	if err != nil {
		return nil, false, err
	}
	for _, a := range accounts {
		if a.UserID == account && a.GPUClass == quota.GPUClass {
			n := a.MaxGPUs
			return &n, true, nil
		}
	}
	return quota.MaxPerPerson, false, nil
}

// QuotaRow is one class's limits in a team, and what's in use, for the caller.
type QuotaRow struct {
	GPUClass  string
	TeamMax   int
	TeamInUse int
	PerPerson *int // nil: no cap per person beyond the team's
	// Yours is the caller's own cap (YoursIsOwn), or the team's per-person one; nil for none.
	Yours      *int
	YoursIsOwn bool
	YourInUse  int
}

// AccountLimit is one account's own cap on a class, for its team's admins.
type AccountLimit struct {
	UserID   uuid.UUID
	Email    string
	GPUClass string
	MaxGPUs  int
	InUse    int
}

// QuotaReport is a team's limits. Accounts is only for its admins.
type QuotaReport struct {
	Rows     []QuotaRow
	Accounts []AccountLimit
}

// Quotas is p's team's limits, in catalog order, with what's in use: the team's total (which says
// nothing of whose) and p's own.
func (s *Service) Quotas(ctx context.Context, p domain.Principal) (QuotaReport, error) {
	var out QuotaReport
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		quotas, err := q.Quotas(ctx, t.ID)
		if err != nil {
			return err
		}
		slices.SortStableFunc(quotas, func(a, b domain.Quota) int {
			return cmp.Compare(s.classOrder(a.GPUClass), s.classOrder(b.GPUClass))
		})
		for _, quota := range quotas {
			row := QuotaRow{GPUClass: quota.GPUClass, TeamMax: quota.MaxGPUs, PerPerson: quota.MaxPerPerson}
			if row.TeamInUse, err = q.GPUsHeld(ctx, t.ID, quota.GPUClass); err != nil {
				return err
			}
			if p.UserID != uuid.Nil {
				if row.Yours, row.YoursIsOwn, err = personLimit(ctx, q, t.ID, p.UserID, quota); err != nil {
					return err
				}
				if row.YourInUse, err = q.GPUsHeldBy(ctx, t.ID, p.UserID, quota.GPUClass); err != nil {
					return err
				}
			}
			out.Rows = append(out.Rows, row)
		}
		if !seesTeam(p) {
			return nil
		}
		accounts, err := q.AccountQuotas(ctx, t.ID)
		if err != nil {
			return err
		}
		emails, err := s.emails(ctx, q, t.ID)
		if err != nil {
			return err
		}
		for _, a := range accounts {
			held, err := q.GPUsHeldBy(ctx, t.ID, a.UserID, a.GPUClass)
			if err != nil {
				return err
			}
			out.Accounts = append(out.Accounts, AccountLimit{UserID: a.UserID, Email: emails[a.UserID], GPUClass: a.GPUClass, MaxGPUs: a.MaxGPUs, InUse: held})
		}
		slices.SortStableFunc(out.Accounts, func(a, b AccountLimit) int {
			return cmp.Or(cmp.Compare(a.Email, b.Email), cmp.Compare(s.classOrder(a.GPUClass), s.classOrder(b.GPUClass)))
		})
		return nil
	})
	return out, err
}

// classOrder is a class's place in the catalog; a class it no longer offers goes last.
func (s *Service) classOrder(id string) int {
	for i, g := range s.catalog.GPUClasses {
		if g.ID == id {
			return i
		}
	}
	return len(s.catalog.GPUClasses)
}

// emails maps the team's accounts to their emails.
func (s *Service) emails(ctx context.Context, q store.Queries, tenantID uuid.UUID) (map[uuid.UUID]string, error) {
	users, err := q.ListUsers(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(users))
	for _, u := range users {
		out[u.ID] = u.Email
	}
	return out, nil
}

// QuotaChange changes a team's limits on a class. MaxGPUs, if set, is the team's quota, which only
// the instance's owner changes; SetPerPerson changes the cap per person to PerPerson (nil: none).
type QuotaChange struct {
	MaxGPUs      *int
	SetPerPerson bool
	PerPerson    *int
}

// SetTeamQuota changes p's team's limits on class.
func (s *Service) SetTeamQuota(ctx context.Context, p domain.Principal, class string, ch QuotaChange) (domain.Quota, error) {
	if err := requireTeamAdmin(p); err != nil {
		return domain.Quota{}, err
	}
	if ch.MaxGPUs != nil && p.Role != domain.RoleOwner {
		return domain.Quota{}, domain.Errorf(domain.CodeForbidden, "only the instance's owner changes a team's quota: it divides the owner's machines between teams")
	}
	if _, ok := s.catalog.GPUClass(class); !ok {
		return domain.Quota{}, domain.Errorf(domain.CodeNotFound, "class %q not found", class)
	}
	for _, n := range []*int{ch.MaxGPUs, ch.PerPerson} {
		if n != nil && (*n < 0 || *n > maxQuota) {
			return domain.Quota{}, invalid("a limit is between 0 and %d GPUs", maxQuota)
		}
	}
	var out domain.Quota
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		current, err := q.LockQuota(ctx, t.ID, class)
		if err != nil {
			return err
		}
		current.TenantID, current.GPUClass = t.ID, class
		if ch.MaxGPUs != nil {
			current.MaxGPUs = *ch.MaxGPUs
		}
		if ch.SetPerPerson {
			current.MaxPerPerson = ch.PerPerson
		}
		out = current
		return q.SetQuota(ctx, current)
	})
	return out, err
}

// SetAccountLimit gives an account in p's team its own cap on class, or, with max nil, removes it
// so the team's per-person cap applies again. Admins only, and not for themselves: another admin, or
// the owner, sets an admin's own limit, so being an admin never lifts it quietly.
func (s *Service) SetAccountLimit(ctx context.Context, p domain.Principal, userID uuid.UUID, class string, max *int) error {
	if err := requireTeamAdmin(p); err != nil {
		return err
	}
	if userID == p.UserID && p.Role != domain.RoleOwner {
		return domain.Errorf(domain.CodeForbidden, "another of the team's admins, or the instance's owner, sets your own limit")
	}
	if _, ok := s.catalog.GPUClass(class); !ok {
		return domain.Errorf(domain.CodeNotFound, "class %q not found", class)
	}
	if max != nil && (*max < 0 || *max > maxQuota) {
		return invalid("a limit is between 0 and %d GPUs", maxQuota)
	}
	return s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		if max == nil {
			err := q.DeleteAccountQuota(ctx, t.ID, userID, class)
			if domain.IsNotFound(err) {
				return domain.Errorf(domain.CodeNotFound, "that account has no own limit on %s", class)
			}
			return err
		}
		err := q.SetAccountQuota(ctx, domain.AccountQuota{TenantID: t.ID, UserID: userID, GPUClass: class, MaxGPUs: *max})
		if domain.IsNotFound(err) {
			return domain.Errorf(domain.CodeNotFound, "member not found")
		}
		return err
	})
}
