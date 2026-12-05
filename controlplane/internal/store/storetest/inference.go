package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// testInferenceUsage (ADR-0033): each request adds to its endpoint's row for its hour and credential,
// as does each one refused for a rate limit (ADR-0034); a report sums a period per endpoint and
// credential, within the team.
func testInferenceUsage(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	alice := domain.User{ID: uuid.New(), TenantID: a.ID, Email: "alice@example.com", PasswordHash: "hash", Role: domain.RoleMember, CreatedAt: t0}
	carol := domain.User{ID: uuid.New(), TenantID: b.ID, Email: "carol@example.com", PasswordHash: "hash", Role: domain.RoleMember, CreatedAt: t0}
	tx(t, st, func(q store.Queries) error {
		if err := q.CreateUser(ctx, alice); err != nil {
			return err
		}
		return q.CreateUser(ctx, carol)
	})
	w, wb := workload(t, st, a, domain.StateRunning, 1), workload(t, st, b, domain.StateRunning, 1)
	key := uuid.New()
	add := func(u domain.InferenceUsage) {
		t.Helper()
		tx(t, st, func(q store.Queries) error { return q.AddInferenceUsage(ctx, u) })
	}
	byKey := func(hour int, requests, errors, prompt, completion, unreported int64) domain.InferenceUsage {
		return domain.InferenceUsage{TenantID: a.ID, WorkloadID: w.ID, PeriodStart: t0.Add(time.Duration(hour) * time.Hour),
			Via: domain.AuthEndpointKey, CredentialID: key, UserID: alice.ID, Requests: requests, Errors: errors,
			PromptTokens: prompt, CompletionTokens: completion, Unreported: unreported}
	}
	add(byKey(0, 1, 0, 30, 20, 0))
	add(byKey(0, 1, 1, 0, 0, 0)) // the same hour: added to the row
	add(byKey(1, 1, 0, 0, 0, 1)) // the next hour: its own row
	add(byKey(5, 1, 0, 9, 9, 0)) // after the period
	limited := byKey(1, 0, 0, 0, 0, 0)
	limited.Limited = 4 // refused for the key's rate limit (ADR-0034)
	add(limited)
	add(limited)
	add(domain.InferenceUsage{TenantID: a.ID, WorkloadID: w.ID, PeriodStart: t0, Via: domain.AuthToken, CredentialID: alice.ID,
		UserID: alice.ID, Requests: 2, PromptTokens: 10, CompletionTokens: 5})
	add(domain.InferenceUsage{TenantID: b.ID, WorkloadID: wb.ID, PeriodStart: t0, Via: domain.AuthToken, CredentialID: carol.ID,
		UserID: carol.ID, Requests: 7})
	if err := st.InTx(ctx, func(q store.Queries) error {
		u := byKey(0, 1, 0, 0, 0, 0)
		u.TenantID = b.ID // a workload of another team
		return q.AddInferenceUsage(ctx, u)
	}); err == nil {
		t.Error("recorded usage for another team's workload")
	}

	tx(t, st, func(q store.Queries) error {
		got, err := q.InferenceUsage(ctx, a.ID, t0, t0.Add(3*time.Hour))
		if err != nil || len(got) != 2 {
			t.Fatalf("InferenceUsage = %+v, %v; want a row per credential", got, err)
		}
		for _, u := range got {
			switch u.Via {
			case domain.AuthEndpointKey:
				if u.CredentialID != key || u.UserID != alice.ID || u.Requests != 3 || u.Errors != 1 || u.PromptTokens != 30 ||
					u.CompletionTokens != 20 || u.Unreported != 1 || u.Limited != 8 || u.WorkloadID != w.ID {
					t.Errorf("the key's sums = %+v", u)
				}
			case domain.AuthToken:
				if u.CredentialID != alice.ID || u.Requests != 2 || u.PromptTokens != 10 || u.CompletionTokens != 5 || u.Limited != 0 {
					t.Errorf("the token's sums = %+v", u)
				}
			default:
				t.Errorf("a row by %q", u.Via)
			}
		}
		if got, err := q.InferenceUsage(ctx, b.ID, t0, t0.Add(3*time.Hour)); err != nil || len(got) != 1 || got[0].Requests != 7 {
			t.Errorf("bravo's = %+v, %v; want only its own", got, err)
		}
		return nil
	})
}
