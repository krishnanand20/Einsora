package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
)

// joinTeam invites email into team as the owner and accepts it; it returns the new session.
func joinTeam(t *testing.T, h http.Handler, owner *http.Cookie, team, email string) *http.Cookie {
	t.Helper()
	in := map[string]string{api.TeamHeader: team}
	rec := do(t, h, request{method: "POST", path: "/v1/invites", cookie: owner, csrf: true, header: in, body: `{"email":"` + email + `"}`})
	token, _ := body(t, rec)["token"].(string)
	rec = do(t, h, request{method: "POST", path: "/v1/invites/accept", csrf: true, body: `{"token":"` + token + `","password":"` + studentPassword + `"}`})
	if rec.Code != http.StatusCreated {
		t.Fatalf("join %s: %d %s", email, rec.Code, rec.Body)
	}
	return rec.Result().Cookies()[0]
}

// Limits and usage over the API (ADR-0030).
func TestQuotasAndUsageOverTheAPI(t *testing.T) {
	h := localServer(t)
	owner := signIn(t, h, request{})
	inClass := map[string]string{api.TeamHeader: "cs101"}
	if rec := do(t, h, request{method: "POST", path: "/v1/teams", cookie: owner, csrf: true, body: `{"slug":"cs101"}`}); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	student := joinTeam(t, h, owner, "cs101", "s1@example.com")
	patch := func(who *http.Cookie, header map[string]string, b string) (int, map[string]any) {
		t.Helper()
		rec := do(t, h, request{method: "PATCH", path: "/v1/quotas/l40s-48gb", cookie: who, csrf: true, header: header, body: b})
		return rec.Code, body(t, rec)
	}

	if code, got := patch(owner, inClass, `{"per_person_max_gpus":1}`); code != http.StatusOK || got["per_person_max_gpus"] != 1.0 || got["max_gpus"] != 2.0 {
		t.Errorf("cap each person at 1: %d %v; want the team's quota kept at 2", code, got)
	}
	if code, _ := patch(owner, inClass, `{}`); code != http.StatusBadRequest {
		t.Errorf("a change with nothing in it: %d; want 400", code)
	}
	if code, _ := patch(student, nil, `{"per_person_max_gpus":5}`); code != http.StatusForbidden {
		t.Errorf("a student changing the cap: %d; want 403", code)
	}
	if code, _ := patch(owner, inClass, `{"max_gpus":3,"per_person_max_gpus":null}`); code != http.StatusOK {
		t.Errorf("raise the quota and remove the cap: %d", code)
	}
	rec := do(t, h, request{method: "GET", path: "/v1/quotas", cookie: student})
	var mine struct {
		Items []struct {
			GPUClass         string `json:"gpu_class"`
			Team             struct{ MaxGPUs, InUse int }
			PerPersonMaxGPUs *int `json:"per_person_max_gpus"`
			You              *struct {
				MaxGPUs *int `json:"max_gpus"`
				InUse   int  `json:"in_use"`
			}
		}
		Accounts []any
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &mine); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("a student's quotas: %d %s", rec.Code, rec.Body)
	}
	if mine.Accounts != nil || len(mine.Items) == 0 || mine.Items[0].GPUClass != "l40s-48gb" || mine.Items[0].PerPersonMaxGPUs != nil || mine.Items[0].You == nil {
		t.Errorf("a student's quotas = %s", rec.Body)
	}

	// An account's own limit.
	rec = do(t, h, request{method: "GET", path: "/v1/members", cookie: owner, header: inClass})
	var members struct{ Items []struct{ ID, Email string } }
	_ = json.Unmarshal(rec.Body.Bytes(), &members)
	id := members.Items[0].ID
	limit := "/v1/members/" + id + "/quotas/l40s-48gb"
	if rec := do(t, h, request{method: "PUT", path: limit, cookie: owner, csrf: true, header: inClass, body: `{"max_gpus":2}`}); rec.Code != http.StatusOK {
		t.Errorf("give s1 their own limit: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, request{method: "PUT", path: limit, cookie: owner, csrf: true, body: `{"max_gpus":2}`}); rec.Code != http.StatusNotFound {
		t.Errorf("the same from the owner's own team: %d; want 404", rec.Code)
	}
	if rec := do(t, h, request{method: "PUT", path: limit, cookie: student, csrf: true, body: `{"max_gpus":9}`}); rec.Code != http.StatusForbidden {
		t.Errorf("a student raising their own limit: %d; want 403", rec.Code)
	}
	rec = do(t, h, request{method: "GET", path: "/v1/quotas", cookie: owner, header: inClass})
	if !strings.Contains(rec.Body.String(), `"accounts":[{"user_id":"`+id+`","email":"s1@example.com","gpu_class":"l40s-48gb","max_gpus":2,"in_use":0}]`) {
		t.Errorf("the owner's view of account limits: %s", rec.Body)
	}
	if rec := do(t, h, request{method: "DELETE", path: limit, cookie: owner, csrf: true, header: inClass}); rec.Code != http.StatusOK {
		t.Errorf("remove it: %d", rec.Code)
	}
	if rec := do(t, h, request{method: "DELETE", path: limit, cookie: owner, csrf: true, header: inClass}); rec.Code != http.StatusNotFound {
		t.Errorf("remove it twice: %d; want 404", rec.Code)
	}

	// Usage reports.
	rec = do(t, h, request{method: "GET", path: "/v1/usage", cookie: student})
	if got := body(t, rec); rec.Code != http.StatusOK || got["items"] == nil || got["from"] == nil || got["to"] == nil {
		t.Errorf("a student's usage: %d %v", rec.Code, got)
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/usage?from=2026-02-30", cookie: student}); rec.Code != http.StatusBadRequest {
		t.Errorf("a date that doesn't exist: %d; want 400", rec.Code)
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/usage/teams", cookie: student}); rec.Code != http.StatusForbidden {
		t.Errorf("a student's report on every team: %d; want 403", rec.Code)
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/usage/teams?from=2026-01-01&to=2026-01-31", cookie: owner}); rec.Code != http.StatusOK {
		t.Errorf("the owner's report on every team: %d %s", rec.Code, rec.Body)
	}
}

func TestDevModeQuotasAndUsage(t *testing.T) {
	h := newHandler(t)
	for _, path := range []string{"/v1/quotas", "/v1/usage"} {
		if code, got := call(t, h, "GET", path, "acme", ""); code != http.StatusOK {
			t.Errorf("dev-mode %s: %d %v", path, code, got)
		}
	}
	for _, path := range []string{"/v1/usage/teams"} {
		if rec := do(t, h, request{method: "GET", path: path, header: map[string]string{"X-Dev-Tenant": "acme"}}); rec.Code != http.StatusNotFound {
			t.Errorf("dev-mode %s: %d; want it absent", path, rec.Code)
		}
	}
}
