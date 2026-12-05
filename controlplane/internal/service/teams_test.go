package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

const goodPassword = "correct horse battery staple"

type teamFixture struct {
	t     *testing.T
	ctx   context.Context
	svc   *service.Service
	clock *testutil.Clock
	st    store.Store
	owner domain.Principal // the instance's owner, in the trusted team "internal"
}

func newTeamFixture(t *testing.T) *teamFixture {
	t.Helper()
	ctx := context.Background()
	clock := testutil.NewClock(testutil.T0)
	st := testutil.SeededStore(t)
	svc := service.New(st, testutil.Catalog(t), clock.Now)
	if _, err := svc.SetupOwner(ctx, service.SetupInput{Email: "owner@example.com", Password: goodPassword, TenantSlug: "internal"}); err != nil {
		t.Fatal(err)
	}
	f := &teamFixture{t: t, ctx: ctx, svc: svc, clock: clock, st: st}
	f.owner = f.signIn("owner@example.com")
	return f
}

func (f *teamFixture) signIn(email string) domain.Principal {
	f.t.Helper()
	session, err := f.svc.Login(f.ctx, email, goodPassword, "192.0.2.1")
	if err != nil {
		f.t.Fatal(err)
	}
	return f.principal(session)
}

func (f *teamFixture) principal(session string) domain.Principal {
	f.t.Helper()
	p, err := f.svc.PrincipalForSession(f.ctx, session)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// join invites email into p's team with role, accepts it, and returns the new account's principal.
func (f *teamFixture) join(p domain.Principal, email string, role domain.Role) domain.Principal {
	f.t.Helper()
	inv, err := f.svc.CreateInvite(f.ctx, p, email, role)
	if err != nil {
		f.t.Fatal(err)
	}
	session, _, err := f.svc.AcceptInvite(f.ctx, inv.Token, goodPassword, "198.51.100.7")
	if err != nil {
		f.t.Fatal(err)
	}
	return f.principal(session)
}

func (f *teamFixture) launch(p domain.Principal, name string) domain.Workload {
	f.t.Helper()
	w, err := f.svc.CreateWorkload(f.ctx, p, service.CreateWorkloadInput{
		Name: name, Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

func code(err error) domain.Code {
	c, _ := domain.CodeOf(err)
	return c
}

// A class (ADR-0029): the owner makes an invited team, its TA and students join by invite, and each
// student sees only their own work, while the TA and the owner see everyone's.
func TestTeamsInvitesAndVisibility(t *testing.T) {
	f := newTeamFixture(t)
	ctx, svc := f.ctx, f.svc
	if f.owner.Role != domain.RoleOwner {
		t.Fatalf("setup's account has role %q, want owner", f.owner.Role)
	}

	class, err := svc.CreateTeam(ctx, f.owner, service.CreateTeamInput{Slug: "cs101", Name: "CS 101"})
	if err != nil || class.Tier != domain.TierUntrusted {
		t.Fatalf("CreateTeam = %+v, %v; want an invited (untrusted) team", class, err)
	}
	if _, err := svc.CreateTeam(ctx, f.owner, service.CreateTeamInput{Slug: "cs101"}); code(err) != domain.CodeConflict {
		t.Errorf("a second cs101 = %v, want conflict", err)
	}
	inClass, err := svc.InTeam(ctx, f.owner, "cs101")
	if err != nil || inClass.TenantSlug != "cs101" {
		t.Fatalf("owner InTeam(cs101) = %+v, %v", inClass, err)
	}
	if _, err := svc.InTeam(ctx, f.owner, "nope"); code(err) != domain.CodeNotFound {
		t.Errorf("owner InTeam(unknown) = %v, want not found", err)
	}

	ta := f.join(inClass, "ta@example.com", domain.RoleAdmin)
	student := f.join(inClass, "s1@example.com", "")
	other := f.join(ta, "s2@example.com", domain.RoleMember) // the TA invites too
	if ta.Role != domain.RoleAdmin || student.Role != domain.RoleMember || student.TenantSlug != "cs101" || other.TenantSlug != "cs101" {
		t.Fatalf("joined: ta %+v, student %+v, other %+v", ta, student, other)
	}

	mine, theirs := f.launch(student, "mine"), f.launch(other, "theirs")
	if mine.UserID != student.UserID {
		t.Errorf("a workload records %v as its account, want %v", mine.UserID, student.UserID)
	}
	if list, err := svc.ListWorkloads(ctx, student, true); err != nil || len(list) != 1 || list[0].ID != mine.ID {
		t.Errorf("a student's list = %+v, %v; want only their own", list, err)
	}
	for name, call := range map[string]func() error{
		"get":    func() error { _, err := svc.GetWorkload(ctx, student, theirs.ID); return err },
		"events": func() error { _, err := svc.WorkloadEvents(ctx, student, theirs.ID); return err },
		"export": func() error { _, err := svc.ExportWorkload(ctx, student, theirs.ID); return err },
		"output": func() error { _, err := svc.WorkloadOutput(ctx, student, theirs.ID, 0, 10); return err },
		"delete": func() error { _, err := svc.DeleteWorkload(ctx, student, theirs.ID); return err },
	} {
		if err := call(); code(err) != domain.CodeNotFound {
			t.Errorf("a student's %s of another's workload = %v, want not found", name, err)
		}
	}
	for who, p := range map[string]domain.Principal{"the TA": ta, "the owner, in the class": inClass} {
		if list, err := svc.ListWorkloads(ctx, p, false); err != nil || len(list) != 2 {
			t.Errorf("%s sees %d workloads, %v; want both", who, len(list), err)
		}
	}
	if list, err := svc.ListWorkloads(ctx, f.owner, false); err != nil || len(list) != 0 {
		t.Errorf("the owner's own team shows the class's workloads: %+v, %v", list, err)
	}

	// Members don't manage the team, and can't act in another.
	if _, err := svc.CreateInvite(ctx, student, "friend@example.com", ""); code(err) != domain.CodeForbidden {
		t.Errorf("a student inviting = %v, want forbidden", err)
	}
	if _, err := svc.ListMembers(ctx, student); code(err) != domain.CodeForbidden {
		t.Errorf("a student listing members = %v, want forbidden", err)
	}
	// Nor its machines: a machine a member enrolled would host the others' workloads, and its host
	// can see what runs there.
	for name, call := range map[string]func() error{
		"enroll a machine": func() error {
			_, err := svc.CreateAgentEnrollment(ctx, student, service.CreateAgentEnrollmentInput{Name: "mine", Password: goodPassword}, "192.0.2.9")
			return err
		},
		"list enrollments":     func() error { _, err := svc.ListAgentEnrollments(ctx, student); return err },
		"revoke an enrollment": func() error { return svc.RevokeAgentEnrollment(ctx, student, uuid.New()) },
		"revoke a machine":     func() error { return svc.RevokeAgentCertificate(ctx, student, uuid.New()) },
	} {
		if err := call(); code(err) != domain.CodeForbidden {
			t.Errorf("a student trying to %s = %v, want forbidden", name, err)
		}
	}
	if _, err := svc.InTeam(ctx, ta, "internal"); code(err) != domain.CodeNotFound {
		t.Errorf("the TA naming another team = %v, want not found", err)
	}
	if _, err := svc.CreateTeam(ctx, ta, service.CreateTeamInput{Slug: "side"}); code(err) != domain.CodeForbidden {
		t.Errorf("the TA creating a team = %v, want forbidden", err)
	}
	if teams, err := svc.ListTeams(ctx, ta); err != nil || len(teams) != 1 || teams[0].Slug != "cs101" {
		t.Errorf("the TA's teams = %+v, %v", teams, err)
	}
	if teams, err := svc.ListTeams(ctx, f.owner); err != nil || len(teams) < 2 {
		t.Errorf("the owner's teams = %+v, %v; want every team", teams, err)
	}

	// The TA disables a student: their sessions stop at once, and their workload stays.
	session, err := svc.Login(ctx, "s2@example.com", goodPassword, "192.0.2.2")
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := svc.ChangeMember(ctx, ta, other.UserID, service.MemberChange{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PrincipalForSession(ctx, session); err == nil {
		t.Error("a disabled student's session still works")
	}
	if _, err := svc.GetWorkload(ctx, ta, theirs.ID); err != nil {
		t.Errorf("a disabled student's workload is gone: %v", err)
	}
	if _, err := svc.ChangeMember(ctx, ta, ta.UserID, service.MemberChange{Role: domain.RoleMember}); code(err) != domain.CodeForbidden {
		t.Errorf("the TA demoting themselves = %v, want forbidden", err)
	}
	if _, err := svc.ChangeMember(ctx, ta, student.UserID, service.MemberChange{Role: domain.RoleOwner}); code(err) != domain.CodeForbidden {
		t.Errorf("the TA making an owner = %v, want forbidden", err)
	}
	if _, err := svc.ChangeMember(ctx, f.owner, ta.UserID, service.MemberChange{}); code(err) != domain.CodeNotFound {
		t.Errorf("the owner changing a class member from their own team = %v, want not found", err)
	}
	if _, err := svc.ChangeMember(ctx, inClass, student.UserID, service.MemberChange{Role: domain.RoleOwner}); code(err) != domain.CodeForbidden {
		t.Errorf("making an owner in an invited team = %v, want forbidden", err)
	}
	if got, err := svc.ChangeMember(ctx, inClass, student.UserID, service.MemberChange{Role: domain.RoleAdmin}); err != nil || got.Role != domain.RoleAdmin {
		t.Errorf("the owner promoting a student = %+v, %v", got, err)
	}
}

// Invites are used once, by the address invited, while they're open; and an address with an
// account, or an open invite, can't be invited again.
func TestInvites(t *testing.T) {
	f := newTeamFixture(t)
	ctx, svc := f.ctx, f.svc
	if _, err := svc.CreateInvite(ctx, f.owner, "owner@example.com", ""); code(err) != domain.CodeConflict {
		t.Errorf("inviting an address with an account = %v, want conflict", err)
	}
	if _, err := svc.CreateInvite(ctx, f.owner, "x@example.com", domain.RoleOwner); code(err) != domain.CodeInvalid {
		t.Errorf("inviting an owner = %v, want invalid", err)
	}
	inv, err := svc.CreateInvite(ctx, f.owner, "New@Example.com ", "")
	if err != nil || inv.Invite.Email != "new@example.com" || inv.Invite.Role != domain.RoleMember || len(inv.Token) < 40 {
		t.Fatalf("CreateInvite = %+v, %v", inv, err)
	}
	if _, err := svc.CreateInvite(ctx, f.owner, "new@example.com", ""); code(err) != domain.CodeConflict {
		t.Errorf("a second open invite = %v, want conflict", err)
	}
	if list, err := svc.ListInvites(ctx, f.owner); err != nil || len(list) != 1 || list[0].TokenHash == inv.Token {
		t.Errorf("ListInvites = %+v, %v", list, err)
	}
	for name, token := range map[string]string{"a made-up token": service.InvitePrefix + "nope", "no prefix": "abc"} {
		if _, _, err := svc.AcceptInvite(ctx, token, goodPassword, "203.0.113.1"); code(err) != domain.CodeUnauthenticated {
			t.Errorf("accepting %s = %v", name, err)
		}
	}
	if _, _, err := svc.AcceptInvite(ctx, inv.Token, "short", "203.0.113.1"); code(err) != domain.CodeInvalid {
		t.Errorf("accepting with a weak password = %v, want invalid", err)
	}
	if _, u, err := svc.AcceptInvite(ctx, inv.Token, goodPassword, "203.0.113.1"); err != nil || u.Email != "new@example.com" {
		t.Fatalf("AcceptInvite = %+v, %v", u, err)
	}
	if _, _, err := svc.AcceptInvite(ctx, inv.Token, goodPassword, "203.0.113.1"); code(err) != domain.CodeUnauthenticated {
		t.Errorf("accepting twice = %v", err)
	}

	revoked, err := svc.CreateInvite(ctx, f.owner, "later@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RevokeInvite(ctx, f.owner, revoked.Invite.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AcceptInvite(ctx, revoked.Token, goodPassword, "203.0.113.1"); code(err) != domain.CodeUnauthenticated {
		t.Errorf("accepting a revoked invite = %v", err)
	}
	expiring, err := svc.CreateInvite(ctx, f.owner, "slow@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(service.InviteTTL + time.Minute)
	if _, _, err := svc.AcceptInvite(ctx, expiring.Token, goodPassword, "203.0.113.1"); code(err) != domain.CodeUnauthenticated {
		t.Errorf("accepting an expired invite = %v", err)
	}
	if err := svc.RevokeInvite(ctx, f.owner, uuid.New()); code(err) != domain.CodeNotFound {
		t.Errorf("revoking an unknown invite = %v", err)
	}
}

// The last owner can't be disabled or demoted; a second owner, in a trusted team, makes it possible.
func TestLastOwner(t *testing.T) {
	f := newTeamFixture(t)
	ctx, svc := f.ctx, f.svc
	deputy := f.join(f.owner, "deputy@example.com", domain.RoleAdmin)
	yes := true
	if _, err := svc.ChangeMember(ctx, deputy, f.owner.UserID, service.MemberChange{Disabled: &yes}); code(err) != domain.CodeForbidden {
		t.Errorf("an admin disabling the owner = %v, want forbidden", err)
	}
	// An admin of a trusted team can't invite into it: its people run code natively on its machines.
	if _, err := svc.CreateInvite(ctx, deputy, "stranger@example.com", ""); code(err) != domain.CodeForbidden {
		t.Errorf("an admin inviting into a trusted team = %v, want forbidden", err)
	}
	if got, err := svc.ChangeMember(ctx, f.owner, deputy.UserID, service.MemberChange{Role: domain.RoleOwner}); err != nil || got.Role != domain.RoleOwner {
		t.Fatalf("making a second owner = %+v, %v", got, err)
	}
	deputy = f.signIn("deputy@example.com")
	if _, err := svc.ChangeMember(ctx, deputy, f.owner.UserID, service.MemberChange{Role: domain.RoleMember}); err != nil {
		t.Fatalf("one of two owners demoting the other = %v", err)
	}
	f.owner = f.signIn("owner@example.com")
	if _, err := svc.ChangeMember(ctx, f.owner, deputy.UserID, service.MemberChange{Disabled: &yes}); code(err) != domain.CodeForbidden {
		t.Errorf("a member disabling the owner = %v, want forbidden", err)
	}
	if got, err := svc.ChangeMember(ctx, deputy, f.owner.UserID, service.MemberChange{Role: domain.RoleOwner}); err != nil || got.Role != domain.RoleOwner {
		t.Fatalf("restoring the first owner = %+v, %v", got, err)
	}
	f.owner = f.signIn("owner@example.com") // each request reads the role afresh
	if _, err := svc.ChangeMember(ctx, f.owner, deputy.UserID, service.MemberChange{Disabled: &yes}); err != nil {
		t.Fatalf("disabling one of two owners = %v", err)
	}
	f.owner = f.signIn("owner@example.com")
	other := f.join(f.owner, "third@example.com", domain.RoleAdmin)
	if _, err := svc.ChangeMember(ctx, other, f.owner.UserID, service.MemberChange{Disabled: &yes}); code(err) != domain.CodeForbidden {
		t.Errorf("an admin disabling the last owner = %v, want forbidden", err)
	}
	// Re-enable the second owner, demote it, then try to disable the only owner left: refused.
	no := false
	if _, err := svc.ChangeMember(ctx, f.owner, deputy.UserID, service.MemberChange{Disabled: &no, Role: domain.RoleMember}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ChangeMember(ctx, f.owner, f.owner.UserID, service.MemberChange{Disabled: &yes}); code(err) != domain.CodeForbidden {
		t.Errorf("the owner disabling themselves = %v, want forbidden", err)
	}
}
