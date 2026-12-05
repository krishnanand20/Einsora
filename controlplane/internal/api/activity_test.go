package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
)

type activityEntry struct {
	ID         int64  `json:"id"`
	RequestID  string `json:"request_id"`
	Actor      string `json:"actor"`
	Credential string `json:"credential"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	Detail     string `json:"detail"`
	Status     int    `json:"status"`
	Error      string `json:"error"`
}

func activity(t *testing.T, h http.Handler, who *http.Cookie, header map[string]string, query string) ([]activityEntry, int64, string) {
	t.Helper()
	rec := do(t, h, request{method: "GET", path: "/v1/activity" + query, cookie: who, header: header})
	var page struct {
		Items      []activityEntry `json:"items"`
		NextBefore int64           `json:"next_before"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("activity: %d %s", rec.Code, rec.Body)
	}
	return page.Items, page.NextBefore, rec.Body.String()
}

// find is the newest entry for action that succeeded; findRefused, the newest that was refused.
func find(entries []activityEntry, action string) (activityEntry, bool) {
	return findWhere(entries, action, false)
}

func findRefused(entries []activityEntry, action string) (activityEntry, bool) {
	return findWhere(entries, action, true)
}

func findWhere(entries []activityEntry, action string, refused bool) (activityEntry, bool) {
	for _, e := range entries {
		if e.Action == action && (e.Error != "") == refused {
			return e, true
		}
	}
	return activityEntry{}, false
}

// A class's actions over the API (ADR-0031): each is in its team's log, refused ones too, with its
// request ID; a member reads their own; no password or token is ever in it.
func TestActivityOverTheAPI(t *testing.T) {
	h := localServer(t)
	owner := signIn(t, h, request{})
	inClass := map[string]string{api.TeamHeader: "cs101"}
	if rec := do(t, h, request{method: "POST", path: "/v1/teams", cookie: owner, csrf: true, body: `{"slug":"cs101","name":"CS 101"}`}); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	rec := do(t, h, request{method: "POST", path: "/v1/tokens", cookie: owner, csrf: true, body: `{"name":"laptop"` + ownerPassword + `}`})
	token, _ := body(t, rec)["token"].(string)

	// In the class: an invite, its acceptance, a launch, a refused delete, and a refused team switch.
	rec = do(t, h, request{method: "POST", path: "/v1/invites", cookie: owner, csrf: true, header: inClass, body: `{"email":"s1@example.com"}`})
	invite, _ := body(t, rec)["token"].(string)
	rec = do(t, h, request{method: "POST", path: "/v1/invites/accept", csrf: true, body: `{"token":"` + invite + `","password":"` + studentPassword + `"}`})
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	student := rec.Result().Cookies()[0]
	launch := do(t, h, request{method: "POST", path: "/v1/workloads", cookie: student, csrf: true,
		body: `{"name":"nb","kind":"notebook","image_id":"pytorch-notebook","gpu_class":"l40s-48gb","gpu_count":1}`})
	launched, _ := body(t, launch)["id"].(string)
	missing := uuid.NewString()
	if rec := do(t, h, request{method: "DELETE", path: "/v1/workloads/" + missing, cookie: student, csrf: true}); rec.Code != http.StatusNotFound {
		t.Fatalf("delete a missing workload: %d", rec.Code)
	}
	if rec := do(t, h, request{method: "POST", path: "/v1/workloads", cookie: student, csrf: true, header: map[string]string{api.TeamHeader: "home"},
		body: `{"name":"x","kind":"notebook","image_id":"pytorch-notebook","gpu_class":"l40s-48gb","gpu_count":1}`}); rec.Code != http.StatusNotFound {
		t.Fatalf("launch in the owner's team: %d", rec.Code)
	}

	// The owner, in the class: everything that happened there.
	class, _, raw := activity(t, h, owner, inClass, "")
	for _, secret := range []string{studentPassword, invite, token, "correct horse battery staple"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the activity log holds a secret: %s", raw)
		}
	}
	if e, ok := find(class, "invite.create"); !ok || e.Target != "s1@example.com" || e.Detail != "as member" || e.Actor != "owner@example.com" || e.Status != http.StatusCreated {
		t.Errorf("invite.create = %+v, %v", e, ok)
	}
	if e, ok := find(class, "invite.accept"); !ok || e.Actor != "s1@example.com" || e.Detail != "as member" {
		t.Errorf("invite.accept = %+v, %v", e, ok)
	}
	if e, ok := find(class, "workload.create"); !ok || e.Target != launched || !strings.Contains(e.Detail, `notebook "nb": 1 × l40s-48gb in local`) || e.Credential != "browser session" || e.RequestID != launch.Header().Get("X-Request-ID") {
		t.Errorf("workload.create = %+v, %v", e, ok)
	}
	if e, ok := findRefused(class, "workload.delete"); !ok || e.Target != missing || e.Status != http.StatusNotFound || e.Error != "not_found" {
		t.Errorf("a refused delete = %+v, %v", e, ok)
	}
	var refusedSwitch bool
	for _, e := range class {
		if e.Action == "workload.create" && e.Error == "not_found" && strings.Contains(e.Detail, `named the team "home"`) {
			refusedSwitch = true
		}
	}
	if !refusedSwitch {
		t.Errorf("the refused team switch isn't in the student's team: %s", raw)
	}

	// The owner's own team: sign-in, the new team, and the token, but nothing from the class.
	home, _, _ := activity(t, h, owner, nil, "")
	for _, action := range []string{"session.sign_in", "team.create", "token.create"} {
		if _, ok := find(home, action); !ok {
			t.Errorf("the owner's team has no %s: %+v", action, home)
		}
	}
	if e, _ := find(home, "token.create"); e.Target != "laptop" || e.Detail != "never expires" {
		t.Errorf("token.create = %+v", e)
	}
	if _, ok := find(home, "invite.create"); ok {
		t.Error("the class's activity is in the owner's own team")
	}

	// The student reads only their own.
	mine, _, _ := activity(t, h, student, nil, "")
	for _, e := range mine {
		if e.Actor != "s1@example.com" {
			t.Errorf("the student sees another's action: %+v", e)
		}
	}
	if len(mine) != 4 {
		t.Errorf("the student's activity = %+v; want accept, launch, and two refusals", mine)
	}

	// Pages, and an export, which is recorded too.
	first, next, _ := activity(t, h, owner, inClass, "?limit=2")
	if len(first) != 2 || next != first[1].ID {
		t.Errorf("a page of 2 = %+v, next %d", first, next)
	}
	older, _, _ := activity(t, h, owner, inClass, "?limit=2&before="+jsonNumber(next))
	if len(older) == 0 || older[0].ID >= next {
		t.Errorf("the next page = %+v", older)
	}
	rec = do(t, h, request{method: "GET", path: "/v1/activity/export", cookie: owner, header: inClass})
	var exp struct {
		Format  string          `json:"format"`
		Scope   string          `json:"scope"`
		Entries []activityEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exp); err != nil || rec.Code != http.StatusOK || exp.Format != "einsora.activity-export/v1" || exp.Scope != "team" ||
		len(exp.Entries) != len(class) || exp.Entries[0].ID > exp.Entries[len(exp.Entries)-1].ID ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "einsora-activity-cs101-") {
		t.Errorf("export: %d %s %s", rec.Code, rec.Header().Get("Content-Disposition"), rec.Body)
	}
	after, _, _ := activity(t, h, owner, inClass, "?limit=1")
	if len(after) != 1 || after[0].Action != "activity.export" {
		t.Errorf("the export isn't recorded: %+v", after)
	}
	for _, bad := range []string{"?limit=501", "?before=x", "?user=x"} {
		if rec := do(t, h, request{method: "GET", path: "/v1/activity" + bad, cookie: owner}); rec.Code != http.StatusBadRequest {
			t.Errorf("activity%s: %d; want 400", bad, rec.Code)
		}
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Dev mode records too: a dev caller is its team's admin, and reads the team's log.
func TestDevModeActivity(t *testing.T) {
	h := newHandler(t)
	if code, _ := call(t, h, "POST", "/v1/workloads", "acme", endpointBody); code != http.StatusCreated {
		t.Fatalf("launch: %d", code)
	}
	code, got := call(t, h, "GET", "/v1/activity", "acme", "")
	items, _ := got["items"].([]any)
	if code != http.StatusOK || len(items) != 1 {
		t.Fatalf("dev activity: %d %v", code, got)
	}
	if e := items[0].(map[string]any); e["action"] != "workload.create" || e["actor"] != "dev@acme" || e["credential"] != "dev" {
		t.Errorf("a dev launch = %v", e)
	}
	if code, got := call(t, h, "GET", "/v1/activity", "globex", ""); code != http.StatusOK || len(got["items"].([]any)) != 0 {
		t.Errorf("another team's activity: %d %v", code, got)
	}
}

// Refused requests cost nothing, so one account's are bounded (ADR-0031): past 30 a minute, one
// entry says the rest are in the server's log only. And a path that isn't an ID isn't recorded as one.
func TestRefusalsAreBounded(t *testing.T) {
	h := localServer(t)
	owner := signIn(t, h, request{})
	if rec := do(t, h, request{method: "DELETE", path: "/v1/workloads/<script>", cookie: owner, csrf: true}); rec.Code != http.StatusNotFound {
		t.Fatalf("delete a junk path: %d", rec.Code)
	}
	for range 34 {
		do(t, h, request{method: "DELETE", path: "/v1/workloads/" + uuid.NewString(), cookie: owner, csrf: true})
	}
	entries, _, raw := activity(t, h, owner, nil, "?limit=500")
	var refused, limited int
	for _, e := range entries {
		switch {
		case e.Action == "workload.delete" && e.Error == "not_found":
			refused++
		case e.Action == "activity.limited":
			limited++
		}
	}
	if refused != 31 || limited != 1 {
		t.Errorf("35 refused deletes recorded %d, with %d limit notes; want 31 and 1", refused, limited)
	}
	if e, ok := findRefused(entries, "workload.delete"); !ok || strings.Contains(raw, "<script>") {
		t.Errorf("a junk path is in the log: %+v", e)
	}
	if !strings.Contains(raw, `"target":"(not an ID)"`) {
		t.Errorf("the junk path's target: %s", raw)
	}
	// A successful action is always recorded, over the budget or not.
	if rec := do(t, h, request{method: "POST", path: "/v1/teams", cookie: owner, csrf: true, body: `{"slug":"after"}`}); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	if after, _, _ := activity(t, h, owner, nil, "?limit=1"); len(after) != 1 || after[0].Action != "team.create" {
		t.Errorf("a success over the budget = %+v", after)
	}
}
