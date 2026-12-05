package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Endpoint keys over the API (ADR-0032): made by whoever may see the endpoint, shown once, listed
// without their value, revoked at once, and recorded in the activity log without their value.
func TestEndpointKeysOverTheAPI(t *testing.T) {
	h := localServer(t)
	owner := signIn(t, h, request{})
	if rec := do(t, h, request{method: "POST", path: "/v1/teams", cookie: owner, csrf: true, body: `{"slug":"cs101"}`}); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	s1, s2 := joinTeam(t, h, owner, "cs101", "s1@example.com"), joinTeam(t, h, owner, "cs101", "s2@example.com")
	rec := do(t, h, request{method: "POST", path: "/v1/workloads", cookie: s1, csrf: true,
		body: `{"name":"llm","kind":"endpoint","image_id":"openai-endpoint","gpu_class":"l40s-48gb","gpu_count":1,"model_uri":"hf://Qwen/Qwen2.5-0.5B-Instruct"}`})
	id, _ := body(t, rec)["id"].(string)
	keys := "/v1/workloads/" + id + "/keys"

	rec = do(t, h, request{method: "POST", path: keys, cookie: s1, csrf: true, body: `{"name":"my app","expires_in_days":30,"requests_per_minute":60}`})
	made := body(t, rec)
	key, _ := made["key"].(string)
	if rec.Code != http.StatusCreated || !strings.HasPrefix(key, "tek_") || made["created_by"] != "s1@example.com" || made["expires_at"] == nil || made["requests_per_minute"] != 60.0 ||
		rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create a key: %d %v", rec.Code, made)
	}
	rec = do(t, h, request{method: "GET", path: keys, cookie: s1})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), key) || strings.Contains(rec.Body.String(), "hash") ||
		!strings.Contains(rec.Body.String(), `"name":"my app"`) {
		t.Errorf("list keys: %d %s", rec.Code, rec.Body)
	}
	for _, r := range []request{
		{method: "GET", path: keys, cookie: s2},
		{method: "POST", path: keys, cookie: s2, csrf: true, body: `{"name":"mine now"}`},
		{method: "DELETE", path: keys + "/" + made["id"].(string), cookie: s2, csrf: true},
		{method: "PATCH", path: keys + "/" + made["id"].(string), cookie: s2, csrf: true, body: `{"requests_per_minute":1}`},
	} {
		if rec := do(t, h, r); rec.Code != http.StatusNotFound {
			t.Errorf("another student %s %s: %d; want 404", r.method, r.path, rec.Code)
		}
	}
	if rec := do(t, h, request{method: "POST", path: keys, cookie: s1, csrf: true, body: `{"name":"x","expires_in_days":400}`}); rec.Code != http.StatusBadRequest {
		t.Errorf("a key for 400 days: %d; want 400", rec.Code)
	}
	// Rate limits (ADR-0034): changed with PATCH; a number is required, within range.
	for _, in := range []string{`{}`, `{"requests_per_minute":-1}`, `{"requests_per_minute":100001}`} {
		if rec := do(t, h, request{method: "PATCH", path: keys + "/" + made["id"].(string), cookie: s1, csrf: true, body: in}); rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s: %d; want 400", in, rec.Code)
		}
	}
	if rec := do(t, h, request{method: "PATCH", path: keys + "/" + made["id"].(string), cookie: s1, csrf: true, body: `{"requests_per_minute":120}`}); rec.Code != http.StatusOK {
		t.Errorf("PATCH a new limit: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, request{method: "GET", path: keys, cookie: s1}); !strings.Contains(rec.Body.String(), `"requests_per_minute":120`) {
		t.Errorf("after the new limit: %s", rec.Body)
	}
	if rec := do(t, h, request{method: "DELETE", path: keys + "/" + made["id"].(string), cookie: s1, csrf: true}); rec.Code != http.StatusOK {
		t.Errorf("revoke: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, request{method: "GET", path: keys, cookie: s1})
	var list struct{ Items []map[string]any }
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Items) != 1 || list.Items[0]["revoked_at"] == nil {
		t.Errorf("after revoking: %s", rec.Body)
	}

	// In the activity log: who made it and its name, never the key.
	entries, _, raw := activity(t, h, s1, nil, "")
	if strings.Contains(raw, key) {
		t.Error("the activity log holds a key")
	}
	if e, ok := find(entries, "endpoint_key.create"); !ok || e.Target != id || !strings.Contains(e.Detail, `"my app"`) || !strings.Contains(e.Detail, "30 day") {
		t.Errorf("endpoint_key.create = %+v, %v", e, ok)
	}
	if e, ok := find(entries, "endpoint_key.change"); !ok || e.Target != id || !strings.Contains(e.Detail, "120 requests a minute") {
		t.Errorf("endpoint_key.change = %+v, %v", e, ok)
	}
	if _, ok := find(entries, "endpoint_key.revoke"); !ok {
		t.Error("the revocation isn't in the activity log")
	}
	// A notebook takes no keys.
	nb := do(t, h, request{method: "POST", path: "/v1/workloads", cookie: s1, csrf: true,
		body: `{"name":"nb","kind":"notebook","image_id":"pytorch-notebook","gpu_class":"l40s-48gb","gpu_count":1}`})
	if rec := do(t, h, request{method: "POST", path: "/v1/workloads/" + body(t, nb)["id"].(string) + "/keys", cookie: s1, csrf: true, body: `{"name":"x"}`}); rec.Code != http.StatusBadRequest {
		t.Errorf("a key for a notebook: %d; want 400", rec.Code)
	}
}
