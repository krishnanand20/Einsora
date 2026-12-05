package service

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Usage reports (ADR-0030): hours of what ran, from the hourly usage records metering writes, per
// account, class, and region. Never money (ADR-0011).

// maxUsagePeriod bounds one report.
const maxUsagePeriod = 366 * 24 * time.Hour

// UsagePeriod turns from and to, dates (YYYY-MM-DD, UTC, both included), into [from, to). Without
// from, it starts this month; without to, it ends today.
func (s *Service) UsagePeriod(from, to string) (time.Time, time.Time, error) {
	today := s.now().UTC().Truncate(24 * time.Hour)
	start := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := today
	var err error
	if from != "" {
		if start, err = time.Parse(time.DateOnly, from); err != nil {
			return time.Time{}, time.Time{}, invalid("from is a date: YYYY-MM-DD")
		}
	}
	if to != "" {
		if end, err = time.Parse(time.DateOnly, to); err != nil {
			return time.Time{}, time.Time{}, invalid("to is a date: YYYY-MM-DD")
		}
	}
	end = end.Add(24 * time.Hour)
	switch {
	case !start.Before(end):
		return time.Time{}, time.Time{}, invalid("from must be on or before to")
	case end.Sub(start) > maxUsagePeriod:
		return time.Time{}, time.Time{}, invalid("a report covers at most 366 days")
	}
	return start, end, nil
}

// UsageRow is what one account ran of one class in one region, over a report's period.
type UsageRow struct {
	UserID     uuid.UUID // uuid.Nil: workloads made without a local account
	Email      string
	GPUClass   string
	Region     domain.Region
	Workloads  int
	Seconds    int64
	GPUSeconds int64
}

// UsageReport is p's team's usage over [from, to): a member's own, or, for admins, everyone's.
func (s *Service) UsageReport(ctx context.Context, p domain.Principal, from, to time.Time) ([]UsageRow, error) {
	var out []UsageRow
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		totals, err := q.UsageTotals(ctx, t.ID, from, to)
		if err != nil {
			return err
		}
		emails, err := s.emails(ctx, q, t.ID)
		if err != nil {
			return err
		}
		for _, u := range totals {
			if !seesTeam(p) && (p.UserID == uuid.Nil || u.UserID != p.UserID) {
				continue
			}
			email, ok := emails[u.UserID]
			if !ok && u.UserID != uuid.Nil {
				// The owner's own workloads in another team (ADR-0029): their account is elsewhere. Only
				// the owner's email is shown from outside the team.
				if user, err := q.UserByID(ctx, u.UserID); err == nil && user.Role == domain.RoleOwner {
					email = user.Email
				} else if err != nil && !domain.IsNotFound(err) {
					return err
				}
			}
			out = append(out, UsageRow{UserID: u.UserID, Email: email, GPUClass: u.GPUClass, Region: u.Region,
				Workloads: u.Workloads, Seconds: u.Seconds, GPUSeconds: u.GPUSeconds})
		}
		slices.SortStableFunc(out, func(a, b UsageRow) int {
			return cmp.Or(cmp.Compare(a.Email, b.Email), cmp.Compare(s.classOrder(a.GPUClass), s.classOrder(b.GPUClass)), cmp.Compare(a.Region, b.Region))
		})
		return nil
	})
	return out, err
}

// TeamUsage is what one team ran of one class over a report's period.
type TeamUsage struct {
	Team       domain.Tenant
	GPUClass   string
	Workloads  int
	Seconds    int64
	GPUSeconds int64
}

// TeamsUsage is every team's usage over [from, to), per class, for the instance's owner.
func (s *Service) TeamsUsage(ctx context.Context, p domain.Principal, from, to time.Time) ([]TeamUsage, error) {
	if err := requireOwner(p); err != nil {
		return nil, err
	}
	var out []TeamUsage
	err := s.store.InTx(ctx, func(q store.Queries) error {
		teams, err := q.ListTenants(ctx)
		if err != nil {
			return err
		}
		for _, t := range teams {
			totals, err := q.UsageTotals(ctx, t.ID, from, to)
			if err != nil {
				return err
			}
			byClass := map[string]*TeamUsage{}
			var classes []string
			for _, u := range totals {
				row, ok := byClass[u.GPUClass]
				if !ok {
					row = &TeamUsage{Team: t, GPUClass: u.GPUClass}
					byClass[u.GPUClass] = row
					classes = append(classes, u.GPUClass)
				}
				row.Workloads += u.Workloads
				row.Seconds += u.Seconds
				row.GPUSeconds += u.GPUSeconds
			}
			slices.SortFunc(classes, func(a, b string) int { return cmp.Compare(s.classOrder(a), s.classOrder(b)) })
			for _, c := range classes {
				out = append(out, *byClass[c])
			}
		}
		return nil
	})
	return out, err
}
