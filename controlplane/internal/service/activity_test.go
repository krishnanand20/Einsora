package service_test

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// The activity log (ADR-0031): a member reads their own actions; an admin, everyone's in the team;
// fields are cleaned; and an export is complete, oldest first.
func TestActivityLog(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	record := func(p domain.Principal, action, target string) {
		t.Helper()
		if ok, err := svc.RecordActivity(ctx, p, service.ActivityEntry{RequestID: "r-" + action, Action: action, Target: target, Status: 200}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		c.clock.Advance(time.Second)
	}
	record(c.s1, "workload.create", "a")
	record(c.s2, "workload.create", "b")
	record(c.ta, "member.change", "s2@example.com")
	record(c.s1, "workload.stop", "a\x1b[31mred") // control characters never reach the log
	record(c.owner, "team.create", "elsewhere")   // the owner's own team

	mine, err := svc.Activity(ctx, c.s1, domain.ActivityFilter{})
	if err != nil || len(mine) != 2 || mine[0].Action != "workload.stop" || mine[1].Action != "workload.create" {
		t.Fatalf("a student's activity = %+v, %v; want their own, newest first", mine, err)
	}
	if mine[0].Target != "a [31mred" || mine[0].Actor != "s1@example.com" || mine[0].Credential != "browser session" {
		t.Errorf("a recorded entry = %+v", mine[0])
	}
	// A member can't widen it to someone else.
	if got, err := svc.Activity(ctx, c.s1, domain.ActivityFilter{UserID: c.s2.UserID}); err != nil || len(got) != 2 || got[0].UserID != c.s1.UserID {
		t.Errorf("a student asking for another's activity = %+v, %v; want still their own", got, err)
	}
	team, err := svc.Activity(ctx, c.ta, domain.ActivityFilter{})
	if err != nil || len(team) != 4 {
		t.Errorf("the TA's view = %d entries, %v; want the team's 4, not the owner's own team's", len(team), err)
	}
	if got, err := svc.Activity(ctx, c.ta, domain.ActivityFilter{UserID: c.s2.UserID}); err != nil || len(got) != 1 {
		t.Errorf("the TA filtering by s2 = %+v, %v", got, err)
	}
	if got, err := svc.Activity(ctx, c.inClass, domain.ActivityFilter{Limit: 1}); err != nil || len(got) != 1 || got[0].Action != "workload.stop" {
		t.Errorf("the owner in the class, one entry = %+v, %v", got, err)
	}
	if _, err := svc.Activity(ctx, c.ta, domain.ActivityFilter{Limit: 501}); code(err) != domain.CodeInvalid {
		t.Errorf("a page of 501 = %v, want invalid", err)
	}

	from, to, err := svc.UsagePeriod("", "")
	if err != nil {
		t.Fatal(err)
	}
	exp, err := svc.ExportActivity(ctx, c.ta, from, to)
	if err != nil || exp.Scope != "team" || exp.Team.Slug != "cs101" || len(exp.Entries) != 4 || exp.Entries[0].Action != "workload.create" {
		t.Errorf("the TA's export = %+v, %v; want the team's, oldest first", exp, err)
	}
	own, err := svc.ExportActivity(ctx, c.s2, from, to)
	if err != nil || own.Scope != "own" || len(own.Entries) != 1 {
		t.Errorf("a student's export = %+v, %v; want their own", own, err)
	}
}

// A long field is cut between characters, never inside one, and says it was cut: Postgres refuses
// text that isn't valid UTF-8, and a refused entry would vanish.
func TestActivityFieldsStayValidText(t *testing.T) {
	c := newClass(t)
	long := strings.Repeat("a", 510) + strings.Repeat("界", 10) // byte 512 falls inside a 3-byte character
	if ok, err := c.svc.RecordActivity(c.ctx, c.s1, service.ActivityEntry{Action: "workload.create", Detail: long, Status: 201}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, err := c.svc.Activity(c.ctx, c.s1, domain.ActivityFilter{})
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	d := got[0].Detail
	if !utf8.ValidString(d) || len(d) > 512 || !strings.HasSuffix(d, "… [cut]") {
		t.Errorf("a long detail = %q (%d bytes); want valid text, at most 512 bytes, marked as cut", d, len(d))
	}
	// A dev caller naming a team that doesn't exist has no log to write to.
	if ok, err := c.svc.RecordActivity(c.ctx, domain.Principal{TenantSlug: "nowhere", Subject: "dev"}, service.ActivityEntry{Action: "x", Status: 200}); err != nil || ok {
		t.Errorf("recording in a team that doesn't exist = %v, %v; want nothing recorded, no error", ok, err)
	}
}
