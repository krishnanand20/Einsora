package service_test

import (
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// The model requests report (ADR-0033): per endpoint and credential, with the key's name and the
// account; a member sees their own endpoints' rows, an admin the team's.
func TestInferenceReport(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	mine, theirs := c.endpoint(t, c.s1, "mine"), c.endpoint(t, c.s2, "theirs")
	key, err := svc.CreateEndpointKey(ctx, c.s1, mine.ID, "my app", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	hour := c.clock.Now().UTC().Truncate(time.Hour)
	add := func(u domain.InferenceUsage) {
		t.Helper()
		if err := c.st.InTx(ctx, func(q store.Queries) error { return q.AddInferenceUsage(ctx, u) }); err != nil {
			t.Fatal(err)
		}
	}
	add(domain.InferenceUsage{TenantID: mine.TenantID, WorkloadID: mine.ID, PeriodStart: hour, Via: domain.AuthEndpointKey,
		CredentialID: key.Key.ID, UserID: c.s1.UserID, Requests: 3, Errors: 1, PromptTokens: 30, CompletionTokens: 12, Unreported: 1})
	add(domain.InferenceUsage{TenantID: theirs.TenantID, WorkloadID: theirs.ID, PeriodStart: hour, Via: domain.AuthToken,
		CredentialID: c.s2.UserID, UserID: c.s2.UserID, Requests: 2, PromptTokens: 8, CompletionTokens: 4})
	from, to, err := svc.UsagePeriod("", "")
	if err != nil {
		t.Fatal(err)
	}

	rows, err := svc.InferenceReport(ctx, c.s1, from, to)
	if err != nil || len(rows) != 1 {
		t.Fatalf("a student's report = %+v, %v; want only their own endpoint", rows, err)
	}
	if r := rows[0]; r.Workload != "mine" || r.Via != domain.AuthEndpointKey || r.KeyName != "my app" || r.KeyPrefix != key.Key.Prefix ||
		r.Email != "s1@example.com" || r.Requests != 3 || r.Errors != 1 || r.PromptTokens != 30 || r.CompletionTokens != 12 || r.Unreported != 1 {
		t.Errorf("the student's row = %+v", r)
	}
	all, err := svc.InferenceReport(ctx, c.ta, from, to)
	if err != nil || len(all) != 2 || all[1].Workload != "theirs" || all[1].Via != domain.AuthToken || all[1].Email != "s2@example.com" {
		t.Errorf("the TA's report = %+v, %v; want both endpoints", all, err)
	}
	if rows, err := svc.InferenceReport(ctx, c.ta, from.AddDate(0, -2, 0), from.AddDate(0, -1, 0)); err != nil || len(rows) != 0 {
		t.Errorf("an earlier period = %+v, %v", rows, err)
	}
}
