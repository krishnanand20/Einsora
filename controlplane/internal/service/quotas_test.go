package service_test

import (
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

func ptr(n int) *int { return &n }

// classFixture is a class: the team cs101 with 4 GPUs of each class, a TA (admin), and two students.
type classFixture struct {
	*teamFixture
	inClass, ta, s1, s2 domain.Principal
}

func newClass(t *testing.T) classFixture {
	t.Helper()
	f := newTeamFixture(t)
	if _, err := f.svc.CreateTeam(f.ctx, f.owner, service.CreateTeamInput{Slug: "cs101", Name: "CS 101", GPUs: 4}); err != nil {
		t.Fatal(err)
	}
	inClass, err := f.svc.InTeam(f.ctx, f.owner, "cs101")
	if err != nil {
		t.Fatal(err)
	}
	c := classFixture{teamFixture: f, inClass: inClass}
	c.ta = f.join(inClass, "ta@example.com", domain.RoleAdmin)
	c.s1 = f.join(inClass, "s1@example.com", "")
	c.s2 = f.join(inClass, "s2@example.com", "")
	return c
}

func quotaErr(t *testing.T, err error, want string) {
	t.Helper()
	if code(err) != domain.CodeQuotaExceeded || !strings.Contains(err.Error(), want) {
		t.Errorf("got %v; want quota exceeded, saying %q", err, want)
	}
}

// Who sets which limit (ADR-0030): the owner a team's quota; its admins the cap per person and each
// account's own.
func TestSettingLimits(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	if _, err := svc.SetTeamQuota(ctx, c.ta, "l40s-48gb", service.QuotaChange{MaxGPUs: ptr(8)}); code(err) != domain.CodeForbidden {
		t.Errorf("the TA raising the team's quota = %v, want forbidden", err)
	}
	for who, p := range map[string]domain.Principal{"a student": c.s1} {
		if _, err := svc.SetTeamQuota(ctx, p, "l40s-48gb", service.QuotaChange{SetPerPerson: true, PerPerson: ptr(9)}); code(err) != domain.CodeForbidden {
			t.Errorf("%s setting the cap per person = %v, want forbidden", who, err)
		}
		if err := svc.SetAccountLimit(ctx, p, p.UserID, "l40s-48gb", ptr(9)); code(err) != domain.CodeForbidden {
			t.Errorf("%s setting their own limit = %v, want forbidden", who, err)
		}
	}
	for name, ch := range map[string]service.QuotaChange{
		"a negative cap":  {SetPerPerson: true, PerPerson: ptr(-1)},
		"a too-large cap": {SetPerPerson: true, PerPerson: ptr(10001)},
	} {
		if _, err := svc.SetTeamQuota(ctx, c.ta, "l40s-48gb", ch); code(err) != domain.CodeInvalid {
			t.Errorf("%s = %v, want invalid", name, err)
		}
	}
	if _, err := svc.SetTeamQuota(ctx, c.ta, "no-such-class", service.QuotaChange{SetPerPerson: true, PerPerson: ptr(1)}); code(err) != domain.CodeNotFound {
		t.Errorf("an unknown class = %v, want not found", err)
	}
	got, err := svc.SetTeamQuota(ctx, c.ta, "l40s-48gb", service.QuotaChange{SetPerPerson: true, PerPerson: ptr(1)})
	if err != nil || got.MaxGPUs != 4 || got.MaxPerPerson == nil || *got.MaxPerPerson != 1 {
		t.Fatalf("the TA capping each person at 1 = %+v, %v; want the team's quota kept", got, err)
	}
	if got, err := svc.SetTeamQuota(ctx, c.inClass, "l40s-48gb", service.QuotaChange{MaxGPUs: ptr(6)}); err != nil || got.MaxGPUs != 6 || *got.MaxPerPerson != 1 {
		t.Errorf("the owner raising the team's quota = %+v, %v; want the cap per person kept", got, err)
	}
	if err := svc.SetAccountLimit(ctx, c.ta, c.ta.UserID, "l40s-48gb", ptr(9)); code(err) != domain.CodeForbidden {
		t.Errorf("the TA raising their own limit = %v, want forbidden: another admin sets it", err)
	}
	if err := svc.SetAccountLimit(ctx, c.owner, c.owner.UserID, "l40s-48gb", ptr(9)); err != nil {
		t.Errorf("the owner setting their own limit in their own team = %v", err)
	}
	if err := svc.SetAccountLimit(ctx, c.ta, c.owner.UserID, "l40s-48gb", ptr(2)); code(err) != domain.CodeNotFound {
		t.Errorf("a limit for another team's account = %v, want not found", err)
	}
	if err := svc.SetAccountLimit(ctx, c.ta, c.s1.UserID, "l40s-48gb", nil); code(err) != domain.CodeNotFound {
		t.Errorf("removing a limit that isn't there = %v, want not found", err)
	}
	if _, err := svc.SetTeamQuota(ctx, c.ta, "l40s-48gb", service.QuotaChange{SetPerPerson: true}); err != nil {
		t.Fatal(err)
	}
	report, err := svc.Quotas(ctx, c.ta)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range report.Rows {
		if r.GPUClass == "l40s-48gb" && (r.TeamMax != 6 || r.PerPerson != nil) {
			t.Errorf("after removing the cap per person: %+v", r)
		}
	}
}

// The strictest limit wins: the team's, the cap per person, or an account's own; and starting a
// workload counts against whoever made it.
func TestLimitsPerPerson(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	if _, err := svc.SetTeamQuota(ctx, c.ta, "l40s-48gb", service.QuotaChange{SetPerPerson: true, PerPerson: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	first := c.launch(c.s1, "first")
	_, err := svc.CreateWorkload(ctx, c.s1, service.CreateWorkloadInput{Name: "second", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1})
	quotaErr(t, err, "the team's l40s-48gb limit per person: 1 of 1 GPUs in use by your workloads, 1 requested")

	if err := svc.SetAccountLimit(ctx, c.ta, c.s1.UserID, "l40s-48gb", ptr(2)); err != nil {
		t.Fatal(err)
	}
	c.launch(c.s1, "second")
	_, err = svc.CreateWorkload(ctx, c.s1, service.CreateWorkloadInput{Name: "third", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1})
	quotaErr(t, err, "your own l40s-48gb limit: 2 of 2 GPUs in use by your workloads, 1 requested")

	c.launch(c.s2, "theirs")
	c.launch(c.ta, "demo") // 4 of 4 now
	_, err = svc.CreateWorkload(ctx, c.s2, service.CreateWorkloadInput{Name: "more", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1})
	quotaErr(t, err, "the team's l40s-48gb quota: 4 of 4 GPUs in use by its people, 1 requested")

	// What a student and the TA see.
	mine, err := svc.Quotas(ctx, c.s1)
	if err != nil {
		t.Fatal(err)
	}
	if len(mine.Accounts) != 0 {
		t.Errorf("a student sees others' limits: %+v", mine.Accounts)
	}
	for _, r := range mine.Rows {
		if r.GPUClass != "l40s-48gb" {
			continue
		}
		if r.TeamMax != 4 || r.TeamInUse != 4 || r.PerPerson == nil || *r.PerPerson != 1 || r.Yours == nil || *r.Yours != 2 || !r.YoursIsOwn || r.YourInUse != 2 {
			t.Errorf("a student's l40s row = %+v", r)
		}
	}
	if mine.Rows[0].GPUClass != "l40s-48gb" {
		t.Errorf("rows aren't in catalog order: first is %s", mine.Rows[0].GPUClass)
	}
	theirs, err := svc.Quotas(ctx, c.ta)
	if err != nil || len(theirs.Accounts) != 1 || theirs.Accounts[0].Email != "s1@example.com" || theirs.Accounts[0].InUse != 2 {
		t.Errorf("the TA's view of account limits = %+v, %v", theirs.Accounts, err)
	}

	// The TA restarts s1's workload: it counts against s1, who is at their own limit.
	if _, err := svc.SetTeamQuota(ctx, c.inClass, "l40s-48gb", service.QuotaChange{MaxGPUs: ptr(8)}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetAccountLimit(ctx, c.ta, c.s1.UserID, "l40s-48gb", ptr(1)); err != nil {
		t.Fatal(err)
	}
	// It fails, as the controller would record, and stops holding quota.
	settle(t, c.teamFixture, first, domain.StateFailed)
	_, err = svc.StartWorkload(ctx, c.ta, first.ID)
	quotaErr(t, err, "its creator's own l40s-48gb limit: 1 of 1 GPUs in use by its creator's workloads, 1 requested")
	if err := svc.SetAccountLimit(ctx, c.ta, c.s1.UserID, "l40s-48gb", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetTeamQuota(ctx, c.ta, "l40s-48gb", service.QuotaChange{SetPerPerson: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartWorkload(ctx, c.ta, first.ID); err != nil {
		t.Errorf("starting it with no cap per person = %v", err)
	}
}

// settle moves a workload to state as the controller does, through Transition.
func settle(t *testing.T, f *teamFixture, workload domain.Workload, to domain.State) {
	t.Helper()
	err := f.st.InTx(f.ctx, func(q store.Queries) error {
		w, err := q.GetWorkload(f.ctx, workload.TenantID, workload.ID)
		if err != nil {
			return err
		}
		return service.Transition(f.ctx, q, &w, to, "settled by the test", f.clock.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Usage reports are hours of what ran: a member sees their own; an admin, the team's, by person;
// the owner, every team's totals.
func TestUsageReports(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	w1, w2, wt := c.launch(c.s1, "a"), c.launch(c.s2, "b"), c.launch(c.ta, "c")
	record := func(w domain.Workload, hour int, seconds int64) {
		t.Helper()
		err := c.st.InTx(ctx, func(q store.Queries) error {
			_, err := q.InsertUsageIfAbsent(ctx, domain.UsageRecord{WorkloadID: w.ID, TenantID: w.TenantID, GPUClass: w.GPUClass,
				GPUCount: w.GPUCount, Seconds: seconds, Region: w.Region, PeriodStart: c.clock.Now().Truncate(time.Hour).Add(time.Duration(hour) * time.Hour)})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	record(w1, 0, 3600)
	record(w1, 1, 1800)
	record(w2, 0, 600)
	record(wt, 0, 60)
	from, to, err := svc.UsagePeriod("", "")
	if err != nil {
		t.Fatal(err)
	}

	mine, err := svc.UsageReport(ctx, c.s1, from, to)
	if err != nil || len(mine) != 1 || mine[0].Email != "s1@example.com" || mine[0].Seconds != 5400 || mine[0].Workloads != 1 {
		t.Errorf("a student's report = %+v, %v; want only their own", mine, err)
	}
	team, err := svc.UsageReport(ctx, c.ta, from, to)
	if err != nil || len(team) != 3 || team[0].Email != "s1@example.com" || team[1].Email != "s2@example.com" || team[2].Email != "ta@example.com" {
		t.Errorf("the TA's report = %+v, %v; want everyone, by email", team, err)
	}
	if _, err := svc.TeamsUsage(ctx, c.ta, from, to); code(err) != domain.CodeForbidden {
		t.Errorf("the TA's report on every team = %v, want forbidden", err)
	}
	teams, err := svc.TeamsUsage(ctx, c.owner, from, to)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range teams {
		if r.Team.Slug == "cs101" {
			found = true
			if r.GPUClass != "l40s-48gb" || r.Workloads != 3 || r.Seconds != 3600+1800+600+60 {
				t.Errorf("cs101's total = %+v", r)
			}
		}
	}
	if !found {
		t.Errorf("the owner's report has no cs101: %+v", teams)
	}
	if rows, err := svc.UsageReport(ctx, c.owner, from, to); err != nil || len(rows) != 0 {
		t.Errorf("the owner's own team shows the class's usage: %+v, %v", rows, err)
	}
	// A period that ends before the hours ran shows nothing.
	if rows, err := svc.UsageReport(ctx, c.ta, from.AddDate(0, -1, 0), from.Add(-time.Hour)); err != nil || len(rows) != 0 {
		t.Errorf("an earlier period = %+v, %v", rows, err)
	}
}

func TestUsagePeriod(t *testing.T) {
	c := newTeamFixture(t) // the clock is 2026-03-01T10:00Z
	from, to, err := c.svc.UsagePeriod("", "")
	if err != nil || !from.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) || !to.Equal(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the default period = %v to %v, %v; want this month so far, today included", from, to, err)
	}
	from, to, err = c.svc.UsagePeriod("2026-01-01", "2026-01-31")
	if err != nil || !from.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) || !to.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("January = %v to %v, %v", from, to, err)
	}
	for name, p := range map[string][2]string{
		"a bad from":     {"jan", ""},
		"a bad to":       {"", "2026-13-01"},
		"to before from": {"2026-02-02", "2026-02-01"},
		"over a year":    {"2024-01-01", "2026-01-01"},
	} {
		if _, _, err := c.svc.UsagePeriod(p[0], p[1]); code(err) != domain.CodeInvalid {
			t.Errorf("%s = %v, want invalid", name, err)
		}
	}
}
