package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// testActivity (ADR-0031): a team's activity is its own, newest first, filtered by period, account,
// and position; and it can't be changed or deleted.
func testActivity(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	alice := domain.User{ID: uuid.New(), TenantID: a.ID, Email: "alice@example.com", PasswordHash: "hash", Role: domain.RoleMember, CreatedAt: t0}
	tx(t, st, func(q store.Queries) error { return q.CreateUser(ctx, alice) })
	add := func(tn domain.Tenant, at time.Time, user uuid.UUID, action string) {
		t.Helper()
		tx(t, st, func(q store.Queries) error {
			return q.AppendActivity(ctx, domain.Activity{TenantID: tn.ID, At: at, RequestID: "req-" + action, Actor: "someone",
				UserID: user, Credential: "browser session", Action: action, Target: "target", Detail: "detail", Status: 200})
		})
	}
	add(a, t0, alice.ID, "one")
	add(a, t0.Add(time.Hour), uuid.Nil, "two")
	add(b, t0.Add(time.Hour), uuid.Nil, "elsewhere")
	add(a, t0.Add(2*time.Hour), alice.ID, "three")
	label := `API token "laptop" (tsk_ab12)` // which credential acted: a label, never a secret
	tx(t, st, func(q store.Queries) error {
		return q.AppendActivity(ctx, domain.Activity{TenantID: a.ID, At: t0.Add(3 * time.Hour), RequestID: "req-refused", Actor: "alice@example.com",
			UserID: alice.ID, Credential: label, Action: "workload.delete", Target: "w", Detail: "", Status: 404, ErrorCode: "not_found"})
	})
	list := func(tn domain.Tenant, f domain.ActivityFilter) []domain.Activity {
		t.Helper()
		var out []domain.Activity
		tx(t, st, func(q store.Queries) error {
			var err error
			out, err = q.ListActivity(ctx, tn.ID, f)
			return err
		})
		return out
	}
	actions := func(as []domain.Activity) []string {
		var out []string
		for _, x := range as {
			out = append(out, x.Action)
		}
		return out
	}
	equal := func(what string, got []domain.Activity, want ...string) {
		t.Helper()
		g := actions(got)
		if len(g) != len(want) {
			t.Errorf("%s = %v, want %v", what, g, want)
			return
		}
		for i := range want {
			if g[i] != want[i] {
				t.Errorf("%s = %v, want %v", what, g, want)
				return
			}
		}
	}

	all := list(a, domain.ActivityFilter{})
	equal("alpha's activity", all, "workload.delete", "three", "two", "one")
	if r := all[0]; r.Status != 404 || r.ErrorCode != "not_found" || r.UserID != alice.ID || r.Credential != label ||
		!r.At.Equal(t0.Add(3*time.Hour)) || r.RequestID != "req-refused" || r.TenantID != a.ID || r.ID == 0 {
		t.Errorf("a refused action = %+v", r)
	}
	if all[2].UserID != uuid.Nil {
		t.Errorf("an action without an account = %+v", all[2])
	}
	equal("bravo's", list(b, domain.ActivityFilter{}), "elsewhere")
	equal("alice's", list(a, domain.ActivityFilter{UserID: alice.ID}), "workload.delete", "three", "one")
	equal("a period", list(a, domain.ActivityFilter{From: t0.Add(time.Hour), To: t0.Add(3 * time.Hour)}), "three", "two")
	equal("a page", list(a, domain.ActivityFilter{Limit: 2}), "workload.delete", "three")
	equal("the next page", list(a, domain.ActivityFilter{Before: all[1].ID, Limit: 2}), "two", "one")

	if err := st.InTx(ctx, func(q store.Queries) error {
		return q.AppendActivity(ctx, domain.Activity{TenantID: uuid.New(), At: t0, Action: "x", Status: 200})
	}); err == nil {
		t.Error("stored activity for a team that doesn't exist")
	}
}
