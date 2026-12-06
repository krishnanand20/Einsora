package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// send is call with headers: X-Dev-User (who sends it) and Idempotency-Key, each when not empty.
func send(t *testing.T, h http.Handler, method, path, tenant, user, key, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Dev-Tenant", tenant)
	if user != "" {
		req.Header.Set("X-Dev-User", user)
	}
	if key != "" {
		req.Header.Set(api.IdempotencyKeyHeader, key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: non-JSON response %q", method, path, rec.Body.String())
	}
	return rec, out
}

// A launch sent again with the same Idempotency-Key gets the first answer and launches nothing
// (ADR-0037, the IETF draft).
func TestIdempotentLaunch(t *testing.T) {
	h := newHandler(t)
	first, created := send(t, h, "POST", "/v1/workloads", "acme", "", "launch-1", endpointBody)
	if first.Code != http.StatusCreated || first.Header().Get(api.ReplayedHeader) != "" {
		t.Fatalf("first: %d %v", first.Code, created)
	}
	again, replayed := send(t, h, "POST", "/v1/workloads", "acme", "", `"launch-1"`, endpointBody) // quoted, as the draft writes it
	if again.Code != http.StatusCreated || again.Header().Get(api.ReplayedHeader) != "true" || replayed["id"] != created["id"] {
		t.Fatalf("sent again: %d %v %v; want the first answer, marked replayed", again.Code, again.Header(), replayed)
	}
	if again.Header().Get("X-Request-ID") == "" || again.Header().Get("X-Request-ID") == first.Header().Get("X-Request-ID") {
		t.Error("a replay is a request of its own: it gets its own request ID")
	}
	if _, list := call(t, h, "GET", "/v1/workloads", "acme", ""); len(list["items"].([]any)) != 1 {
		t.Fatalf("workloads = %v; want one", list)
	}

	// The same key for a different request is refused, not answered with the first one's answer.
	other := strings.Replace(endpointBody, `"llm"`, `"llm-2"`, 1)
	if rec, body := send(t, h, "POST", "/v1/workloads", "acme", "", "launch-1", other); rec.Code != http.StatusUnprocessableEntity ||
		errCode(body) != "idempotency_key_reused" {
		t.Errorf("same key, other request: %d %v; want 422", rec.Code, body)
	}
	// Keys are each person's: someone else's same key is their own request.
	if rec, body := send(t, h, "POST", "/v1/workloads", "acme", "bob@acme", "launch-1", other); rec.Code != http.StatusCreated ||
		body["id"] == created["id"] {
		t.Errorf("another person's same key: %d %v; want a launch of their own", rec.Code, body)
	}
	if rec, body := send(t, h, "POST", "/v1/workloads", "globex", "", "launch-1", endpointBody); rec.Code != http.StatusCreated ||
		body["id"] == created["id"] {
		t.Errorf("another team's same key: %d %v; want a launch of its own", rec.Code, body)
	}

	// A failed request keeps nothing: fixed and sent again with its key, it runs.
	bad := strings.Replace(endpointBody, `"gpu_count":1`, `"gpu_count":0`, 1)
	if rec, _ := send(t, h, "POST", "/v1/workloads", "globex", "", "launch-2", bad); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid launch: %d", rec.Code)
	}
	if rec, body := send(t, h, "POST", "/v1/workloads", "globex", "", "launch-2", bad); rec.Code != http.StatusBadRequest || rec.Header().Get(api.ReplayedHeader) != "" {
		t.Errorf("an error sent again: %d %v; want it run again, not replayed", rec.Code, body)
	}

	// The activity log has the replay, as one: nothing ran again.
	_, log := call(t, h, "GET", "/v1/activity", "acme", "")
	replays := 0
	for _, item := range log["items"].([]any) {
		e := item.(map[string]any)
		if d, _ := e["detail"].(string); strings.Contains(d, "sent again with the same Idempotency-Key") {
			replays++
			if e["target"] != created["id"] {
				t.Errorf("replay entry %v; want the workload it answered with", e)
			}
		}
	}
	if replays != 1 {
		t.Errorf("activity = %v; want one replay entry", log)
	}
}

// A key is refused where it can't be kept, and must be well formed.
func TestIdempotencyKeyIsCheckedEverywhere(t *testing.T) {
	h := newHandler(t)
	for name, tt := range map[string]struct{ method, path, key, body string }{
		"a route whose answer holds a secret": {"POST", "/v1/workloads/" + uuid.NewString() + "/access", "k", `{}`},
		"a read":                              {"GET", "/v1/workloads", "k", ""},
		"a key over 255 characters":           {"POST", "/v1/workloads", strings.Repeat("k", 256), endpointBody},
		"a key with a space":                  {"POST", "/v1/workloads", "a key", endpointBody},
		"an empty quoted key":                 {"POST", "/v1/workloads", `""`, endpointBody},
	} {
		if rec, body := send(t, h, tt.method, tt.path, "acme", "", tt.key, tt.body); rec.Code != http.StatusBadRequest ||
			errCode(body) != "invalid_request" {
			t.Errorf("%s: %d %v; want 400", name, rec.Code, body)
		}
	}
	req := httptest.NewRequest("POST", "/v1/workloads", strings.NewReader(endpointBody))
	req.Header.Set("X-Dev-Tenant", "acme")
	req.Header.Add(api.IdempotencyKeyHeader, "a")
	req.Header.Add(api.IdempotencyKeyHeader, "b")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("two keys: %d; want 400", rec.Code)
	}
	if _, list := call(t, h, "GET", "/v1/workloads", "acme", ""); len(list["items"].([]any)) != 0 {
		t.Errorf("refused requests launched %v", list)
	}
}

// While the first request runs, the same one gets 409 and when to ask again.
func TestIdempotencyKeyInUse(t *testing.T) {
	st := testutil.SeededStore(t)
	svc := service.New(st, testutil.Catalog(t), nil)
	h := api.New(svc, auth.Dev{}, slog.New(slog.DiscardHandler), st.Ping).Handler()
	sum := sha256.Sum256([]byte("POST /v1/workloads?\n" + endpointBody))
	running := domain.Principal{Subject: "dev@acme", TenantSlug: "acme"}
	if answer, _, err := svc.ClaimIdempotencyKey(context.Background(), running, "busy", hex.EncodeToString(sum[:])); err != nil || answer != nil {
		t.Fatalf("claim: %v, %v", answer, err)
	}
	rec, body := send(t, h, "POST", "/v1/workloads", "acme", "", "busy", endpointBody)
	if rec.Code != http.StatusConflict || errCode(body) != "idempotency_key_in_use" || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("while running: %d %v %v; want 409 with Retry-After", rec.Code, rec.Header(), body)
	}
}

// demoted signs in X-Dev-User as Dev does, but as a member with an account of their own when
// X-Test-Member is set: the same person, after their role changed.
type demoted struct{ account uuid.UUID }

func (d demoted) Authenticate(r *http.Request) (domain.Principal, error) {
	p, err := auth.Dev{}.Authenticate(r)
	if r.Header.Get("X-Test-Member") != "" {
		p.Role, p.UserID = domain.RoleMember, d.account
	}
	return p, err
}

// A kept answer goes only to someone who can still see its workload: a launch sent again after
// its sender became a member, who can't see it, is refused as for any workload they can't see.
func TestReplayIsOnlyForWhoCanStillSeeIt(t *testing.T) {
	st := testutil.SeededStore(t)
	svc := service.New(st, testutil.Catalog(t), nil)
	h := api.New(svc, demoted{account: uuid.New()}, slog.New(slog.DiscardHandler), st.Ping).Handler()
	if rec, body := send(t, h, "POST", "/v1/workloads", "acme", "", "launch-1", endpointBody); rec.Code != http.StatusCreated {
		t.Fatalf("launch: %d %v", rec.Code, body)
	}
	req := httptest.NewRequest("POST", "/v1/workloads", strings.NewReader(endpointBody))
	req.Header.Set("X-Dev-Tenant", "acme")
	req.Header.Set("X-Test-Member", "yes")
	req.Header.Set(api.IdempotencyKeyHeader, "launch-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get(api.ReplayedHeader) != "" || strings.Contains(rec.Body.String(), `"llm"`) {
		t.Errorf("sent again as a member: %d %v %s; want 404, nothing of the workload", rec.Code, rec.Header(), rec.Body.String())
	}
}
