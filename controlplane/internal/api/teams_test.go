package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
)

const studentPassword = "a long student password"

func body(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("non-JSON response %q: %v", rec.Body.String(), err)
	}
	return out
}

// noSecrets fails if a response carries a password hash or an invite token's hash.
func noSecrets(t *testing.T, what, raw string) {
	t.Helper()
	for _, field := range []string{"password", "token_hash", "argon2"} {
		if strings.Contains(raw, field) {
			t.Errorf("%s carries %q: %s", what, field, raw)
		}
	}
}

// A class over the API (ADR-0029): the owner makes a team and invites two students, who join from
// their links; each student sees only their own work; the owner sees both, but only in that team.
func TestTeamsOverTheAPI(t *testing.T) {
	h := localServer(t)
	owner := signIn(t, h, request{})
	inClass := map[string]string{api.TeamHeader: "cs101"}

	rec := do(t, h, request{method: "POST", path: "/v1/teams", cookie: owner, csrf: true, body: `{"slug":"cs101","name":"CS 101"}`})
	if team := body(t, rec); rec.Code != http.StatusCreated || team["tier"] != "untrusted" || team["slug"] != "cs101" {
		t.Fatalf("create team: %d %v", rec.Code, team)
	}

	join := func(email string) (*http.Cookie, string) {
		t.Helper()
		rec := do(t, h, request{method: "POST", path: "/v1/invites", cookie: owner, csrf: true, header: inClass, body: `{"email":"` + email + `"}`})
		raw := rec.Body.String()
		inv := body(t, rec)
		token, _ := inv["token"].(string)
		if rec.Code != http.StatusCreated || !strings.HasPrefix(token, "tsi_") || inv["role"] != "member" {
			t.Fatalf("invite %s: %d %v", email, rec.Code, inv)
		}
		noSecrets(t, "a new invite", strings.ReplaceAll(raw, token, ""))
		tokenBody := `{"token":"` + token + `"}`
		if rec := do(t, h, request{method: "POST", path: "/v1/invites/preview", body: tokenBody}); rec.Code != http.StatusForbidden {
			t.Errorf("preview without the CSRF header: %d; want 403", rec.Code)
		}
		rec = do(t, h, request{method: "POST", path: "/v1/invites/preview", csrf: true, body: tokenBody})
		pv := body(t, rec)
		if team, _ := pv["team"].(map[string]any); rec.Code != http.StatusOK || pv["email"] != email || team["name"] != "CS 101" {
			t.Fatalf("preview: %d %v", rec.Code, pv)
		}
		accept := `{"token":"` + token + `","password":"` + studentPassword + `"}`
		if rec := do(t, h, request{method: "POST", path: "/v1/invites/accept", body: accept}); rec.Code != http.StatusForbidden {
			t.Errorf("accept without the CSRF header: %d; want 403", rec.Code)
		}
		rec = do(t, h, request{method: "POST", path: "/v1/invites/accept", csrf: true, body: accept})
		me := body(t, rec)
		if rec.Code != http.StatusCreated || me["tenant"] != "cs101" || me["role"] != "member" || len(rec.Result().Cookies()) != 1 {
			t.Fatalf("accept: %d %v", rec.Code, me)
		}
		if rec := do(t, h, request{method: "POST", path: "/v1/invites/accept", csrf: true, body: accept}); rec.Code != http.StatusUnauthorized {
			t.Errorf("accepting twice: %d; want 401", rec.Code)
		}
		return rec.Result().Cookies()[0], token
	}
	alice, _ := join("alice@example.com")
	bob, _ := join("bob@example.com")

	launch := func(who *http.Cookie, name string) string {
		t.Helper()
		rec := do(t, h, request{method: "POST", path: "/v1/workloads", cookie: who, csrf: true,
			body: `{"name":"` + name + `","kind":"notebook","image_id":"pytorch-notebook","gpu_class":"l40s-48gb","gpu_count":1}`})
		w := body(t, rec)
		if rec.Code != http.StatusCreated {
			t.Fatalf("launch %s: %d %v", name, rec.Code, w)
		}
		return w["id"].(string)
	}
	launch(alice, "alices")
	bobs := launch(bob, "bobs")
	count := func(who *http.Cookie, header map[string]string) int {
		t.Helper()
		rec := do(t, h, request{method: "GET", path: "/v1/workloads", cookie: who, header: header})
		items, _ := body(t, rec)["items"].([]any)
		return len(items)
	}

	// A student: only their own, and nothing to manage.
	if n := count(alice, nil); n != 1 {
		t.Errorf("alice sees %d workloads; want her own", n)
	}
	for _, path := range []string{"/v1/workloads/" + bobs, "/v1/workloads/" + bobs + "/events", "/v1/workloads/" + bobs + "/export", "/v1/workloads/" + bobs + "/logs"} {
		if rec := do(t, h, request{method: "GET", path: path, cookie: alice}); rec.Code != http.StatusNotFound {
			t.Errorf("alice GET %s: %d; want 404", path, rec.Code)
		}
	}
	if rec := do(t, h, request{method: "POST", path: "/v1/workloads/" + bobs + "/stop", cookie: alice, csrf: true}); rec.Code != http.StatusNotFound {
		t.Errorf("alice stopping bob's workload: %d; want 404", rec.Code)
	}
	for _, path := range []string{"/v1/members", "/v1/invites"} {
		if rec := do(t, h, request{method: "GET", path: path, cookie: alice}); rec.Code != http.StatusForbidden {
			t.Errorf("alice GET %s: %d; want 403", path, rec.Code)
		}
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/auth/me", cookie: alice, header: map[string]string{api.TeamHeader: "home"}}); rec.Code != http.StatusNotFound {
		t.Errorf("alice naming the owner's team: %d; want 404", rec.Code)
	}

	// The owner: everyone's, in the class; none of it in their own team.
	if n := count(owner, inClass); n != 2 {
		t.Errorf("the owner sees %d workloads in the class; want 2", n)
	}
	if n := count(owner, nil); n != 0 {
		t.Errorf("the owner's own team shows %d of the class's workloads", n)
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/workloads", cookie: owner, header: map[string]string{api.TeamHeader: "nope"}}); rec.Code != http.StatusNotFound {
		t.Errorf("the owner naming an unknown team: %d; want 404", rec.Code)
	}
	rec = do(t, h, request{method: "GET", path: "/v1/teams", cookie: owner})
	if items, _ := body(t, rec)["items"].([]any); len(items) != 2 {
		t.Errorf("the owner's teams: %v", items)
	}

	rec = do(t, h, request{method: "GET", path: "/v1/members", cookie: owner, header: inClass})
	raw := rec.Body.String()
	noSecrets(t, "the member list", raw)
	var members struct{ Items []map[string]any }
	_ = json.Unmarshal([]byte(raw), &members)
	if rec.Code != http.StatusOK || len(members.Items) != 2 {
		t.Fatalf("members: %d %s", rec.Code, raw)
	}
	var bobID string
	for _, m := range members.Items {
		if m["email"] == "bob@example.com" {
			bobID, _ = m["id"].(string)
		}
	}

	// Disabling bob ends his session at once.
	rec = do(t, h, request{method: "PATCH", path: "/v1/members/" + bobID, cookie: owner, csrf: true, header: inClass, body: `{"disabled":true}`})
	if m := body(t, rec); rec.Code != http.StatusOK || m["disabled_at"] == nil {
		t.Errorf("disable bob: %d %v", rec.Code, m)
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/workloads", cookie: bob}); rec.Code != http.StatusUnauthorized {
		t.Errorf("a disabled account's session: %d; want 401", rec.Code)
	}
	if rec := do(t, h, request{method: "PATCH", path: "/v1/members/" + bobID, cookie: owner, csrf: true, body: `{"role":"admin"}`}); rec.Code != http.StatusNotFound {
		t.Errorf("changing a class member from the owner's own team: %d; want 404", rec.Code)
	}

	// Invites: listed without tokens; only an open one can be revoked.
	rec = do(t, h, request{method: "GET", path: "/v1/invites", cookie: owner, header: inClass})
	raw = rec.Body.String()
	noSecrets(t, "the invite list", raw)
	var invites struct{ Items []map[string]any }
	_ = json.Unmarshal([]byte(raw), &invites)
	if len(invites.Items) != 2 || invites.Items[0]["accepted_at"] == nil || invites.Items[0]["token"] != nil {
		t.Fatalf("invites: %s", raw)
	}
	used, _ := invites.Items[0]["id"].(string)
	if rec := do(t, h, request{method: "DELETE", path: "/v1/invites/" + used, cookie: owner, csrf: true, header: inClass}); rec.Code != http.StatusNotFound {
		t.Errorf("revoking an accepted invite: %d; want 404", rec.Code)
	}
	rec = do(t, h, request{method: "POST", path: "/v1/invites", cookie: owner, csrf: true, header: inClass, body: `{"email":"carol@example.com","role":"admin"}`})
	open := body(t, rec)
	if rec.Code != http.StatusCreated || open["role"] != "admin" {
		t.Fatalf("invite an admin: %d %v", rec.Code, open)
	}
	if rec := do(t, h, request{method: "DELETE", path: "/v1/invites/" + open["id"].(string), cookie: owner, csrf: true}); rec.Code != http.StatusNotFound {
		t.Errorf("revoking a class invite from the owner's own team: %d; want 404", rec.Code)
	}
	if rec := do(t, h, request{method: "DELETE", path: "/v1/invites/" + open["id"].(string), cookie: owner, csrf: true, header: inClass}); rec.Code != http.StatusOK {
		t.Errorf("revoke: %d", rec.Code)
	}
	accept := `{"token":"` + open["token"].(string) + `","password":"` + studentPassword + `"}`
	if rec := do(t, h, request{method: "POST", path: "/v1/invites/accept", csrf: true, body: accept}); rec.Code != http.StatusUnauthorized {
		t.Errorf("accepting a revoked invite: %d; want 401", rec.Code)
	}
}

func TestDevModeHasNoTeamRoutes(t *testing.T) {
	h := newHandler(t)
	for _, path := range []string{"/v1/teams", "/v1/members", "/v1/invites"} {
		if rec := do(t, h, request{method: "GET", path: path, header: map[string]string{"X-Dev-Tenant": "acme"}}); rec.Code != http.StatusNotFound {
			t.Errorf("dev-mode %s: %d; want it absent", path, rec.Code)
		}
	}
	// A dev caller is an admin of the team it names, never the owner, so it can't name another.
	req := request{method: "GET", path: "/v1/workloads", header: map[string]string{"X-Dev-Tenant": "acme", api.TeamHeader: "globex"}}
	if rec := do(t, h, req); rec.Code != http.StatusNotFound {
		t.Errorf("a dev caller naming another team: %d; want 404", rec.Code)
	}
}
