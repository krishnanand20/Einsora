package access_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func endpointFixture(t *testing.T) (fixture, *service.Service) {
	t.Helper()
	f := newFixture(t)
	notebook := f.workload
	f.workload = uuid.New()
	machine := uuid.New()
	err := f.st.InTx(context.Background(), func(q store.Queries) error {
		if err := q.CreateMachine(context.Background(), domain.Machine{ID: machine, TenantID: f.tenant,
			Name: "mac", Region: domain.RegionLocal, OS: "darwin", Arch: "arm64", CPUs: 8, MemoryMiB: 32768,
			Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}); err != nil {
			return err
		}
		return q.CreateWorkload(context.Background(), domain.Workload{ID: f.workload, TenantID: f.tenant,
			Name: "model", Kind: domain.KindEndpoint, State: domain.StateRunning, ImageID: "openai-endpoint",
			GPUClass: "apple-silicon-32gb", PlacedClass: "apple-silicon-32gb", GPUCount: 1, MachineID: machine,
			Driver: domain.DriverMacOSNative, Region: domain.RegionLocal, CreatedAt: testutil.T0, UpdatedAt: testutil.T0,
			Params: map[string]string{domain.ParamModelURI: "hf://org/model"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	f.targets[f.workload] = f.targets[notebook]
	svc := service.New(f.st, testutil.Catalog(t), func() time.Time { return testutil.T0 })
	f.proxy = access.New(f.st, f.targets, slog.New(slog.DiscardHandler), nil).WithAPITokens(svc)
	return f, svc
}

// apiToken is an API token for a new admin of tenant, who sees every workload in it.
func apiToken(t *testing.T, f fixture, tenant string) (string, uuid.UUID, uuid.UUID) {
	t.Helper()
	return apiTokenAs(t, f, tenant, domain.RoleAdmin)
}

func apiTokenAs(t *testing.T, f fixture, tenant string, role domain.Role) (string, uuid.UUID, uuid.UUID) {
	t.Helper()
	value, hash, err := credential.NewToken(service.TokenPrefix)
	if err != nil {
		t.Fatal(err)
	}
	user, token := uuid.New(), uuid.New()
	err = f.st.InTx(context.Background(), func(q store.Queries) error {
		tenant, err := q.TenantBySlug(context.Background(), tenant)
		if err != nil {
			return err
		}
		if err := q.CreateUser(context.Background(), domain.User{ID: user, TenantID: tenant.ID,
			Email: user.String() + "@example.test", PasswordHash: "unused", Role: role, CreatedAt: testutil.T0}); err != nil {
			return err
		}
		return q.CreateAPIToken(context.Background(), domain.APIToken{ID: token, UserID: user, Name: "test",
			Prefix: value[:8], TokenHash: hash, CreatedAt: testutil.T0})
	})
	if err != nil {
		t.Fatal(err)
	}
	return value, user, token
}

func TestEndpointUsesTenantScopedAPITokens(t *testing.T) {
	f, _ := endpointFixture(t)
	value, user, token := apiToken(t, f, "internal")
	header := map[string]string{"Authorization": "Bearer " + value}
	response := f.do("GET", f.host(f.workload), "/v1/models", &http.Cookie{Name: "private", Value: "browser-only"}, header)
	if response.Code != http.StatusOK || response.Header().Get("X-Request-ID") == "" ||
		response.Header().Get("X-Einsora-Region") != "local" || response.Header().Get("X-Einsora-Fallback") != "false" ||
		response.Header().Get("X-Einsora-Compute-Class") != "apple-silicon-32gb" || len(response.Result().Cookies()) != 0 {
		t.Fatalf("endpoint response = %d, %v", response.Code, response.Header())
	}
	seen := <-f.seen
	if seen.Header.Get("Authorization") != "Bearer jupyter-token" || seen.Header.Get("Cookie") != "" ||
		seen.Header.Get("X-Request-ID") != response.Header().Get("X-Request-ID") {
		t.Error("the endpoint received browser credentials or lost its request ID")
	}
	other, _, _ := apiToken(t, f, "globex")
	for _, id := range []uuid.UUID{f.workload, uuid.New()} {
		if response := f.do("GET", f.host(id), "/v1/models", nil, map[string]string{"Authorization": "Bearer " + other}); response.Code != http.StatusNotFound {
			t.Errorf("another tenant's request: %d; want 404", response.Code)
		}
	}
	if err := f.st.InTx(context.Background(), func(q store.Queries) error {
		return q.RevokeAPIToken(context.Background(), user, token, testutil.T0)
	}); err != nil {
		t.Fatal(err)
	}
	if response := f.do("GET", f.host(f.workload), "/v1/models", nil, header); response.Code != http.StatusUnauthorized {
		t.Errorf("revoked token: %d; want 401", response.Code)
	}
}

func TestEndpointRejectsCookiesWrongRoutesAndStoppedWorkloads(t *testing.T) {
	f, svc := endpointFixture(t)
	value, _, _ := apiToken(t, f, "internal")
	header := map[string]string{"Authorization": "Bearer " + value}
	for _, path := range []string{"/v1/models", "/v1/chat/completions"} {
		if response := f.do("GET", f.host(f.workload), path, &http.Cookie{Name: "einsora_access", Value: "planted"}, nil); response.Code != http.StatusUnauthorized {
			t.Errorf("cookie request for %s: %d; want 401", path, response.Code)
		}
	}
	for _, path := range []string{"/api", "/v1/load", "/v1/models/../../api"} {
		if response := f.do("POST", f.host(f.workload), path, nil, header); response.Code != http.StatusNotFound {
			t.Errorf("unsupported endpoint path %s: %d; want 404", path, response.Code)
		}
	}
	req := httptest.NewRequest("GET", "http://"+f.host(f.workload)+"/v1/models", nil)
	req.RemoteAddr = fromThisMachine
	req.Header.Add("Authorization", "Bearer "+value)
	req.Header.Add("Authorization", "Bearer "+value)
	rec := httptest.NewRecorder()
	f.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("ambiguous credentials: %d; want 401", rec.Code)
	}
	if _, err := svc.StopWorkload(context.Background(), domain.Principal{TenantSlug: "internal", Subject: "owner"}, f.workload); err != nil {
		t.Fatal(err)
	}
	if response := f.do("GET", f.host(f.workload), "/v1/models", nil, header); response.Code != http.StatusServiceUnavailable ||
		response.Header().Get("Retry-After") != "5" {
		t.Errorf("stopped endpoint: %d, Retry-After %q; want 503 and when to retry", response.Code, response.Header().Get("Retry-After"))
	}
}

// A member's endpoint is theirs (ADR-0029): another member of the team gets the same 404 as for
// another team's, and never reaches the model; its owner and the team's admins do.
func TestEndpointIsHiddenFromOtherMembers(t *testing.T) {
	f, _ := endpointFixture(t)
	ctx := context.Background()
	mine, alice, _ := apiTokenAs(t, f, "internal", domain.RoleMember)
	theirs, _, _ := apiTokenAs(t, f, "internal", domain.RoleMember)
	admin, _, _ := apiToken(t, f, "internal")
	alices := uuid.New()
	err := f.st.InTx(ctx, func(q store.Queries) error {
		w, err := q.GetWorkload(ctx, f.tenant, f.workload)
		if err != nil {
			return err
		}
		w.ID, w.UserID, w.Name = alices, alice, "alices"
		return q.CreateWorkload(ctx, w)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.targets[alices] = f.targets[f.workload]
	for who, want := range map[string]int{mine: http.StatusOK, admin: http.StatusOK, theirs: http.StatusNotFound} {
		response := f.do("GET", f.host(alices), "/v1/models", nil, map[string]string{"Authorization": "Bearer " + who})
		if response.Code != want {
			t.Errorf("%s: %d %s; want %d", who[:8], response.Code, response.Body, want)
		}
	}
	// The fixture's endpoint records no creator, so it's for the team's admins only.
	if response := f.do("GET", f.host(f.workload), "/v1/models", nil, map[string]string{"Authorization": "Bearer " + mine}); response.Code != http.StatusNotFound {
		t.Errorf("a member reaching an endpoint without a creator: %d; want 404", response.Code)
	}
}

// An endpoint key (ADR-0032) opens the endpoint it was made for, and no other; revoked, it opens nothing.
func TestEndpointKeysOpenOnlyTheirEndpoint(t *testing.T) {
	f, svc := endpointFixture(t)
	ctx := context.Background()
	_, admin, _ := apiToken(t, f, "internal")
	p := domain.Principal{Subject: "admin", Email: "admin@example.test", TenantSlug: "internal", UserID: admin, Role: domain.RoleAdmin}
	made, err := svc.CreateEndpointKey(ctx, p, f.workload, "app", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	other := uuid.New()
	err = f.st.InTx(ctx, func(q store.Queries) error {
		w, err := q.GetWorkload(ctx, f.tenant, f.workload)
		if err != nil {
			return err
		}
		w.ID, w.Name = other, "other"
		return q.CreateWorkload(ctx, w)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.targets[other] = f.targets[f.workload]
	bearer := map[string]string{"Authorization": "Bearer " + made.Token}
	if rec := f.do("GET", f.host(f.workload), "/v1/models", nil, bearer); rec.Code != http.StatusOK {
		t.Errorf("the key on its endpoint: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("GET", f.host(other), "/v1/models", nil, bearer); rec.Code != http.StatusUnauthorized {
		t.Errorf("the key on another endpoint: %d; want 401", rec.Code)
	}
	if err := svc.RevokeEndpointKey(ctx, p, f.workload, made.Key.ID); err != nil {
		t.Fatal(err)
	}
	if rec := f.do("GET", f.host(f.workload), "/v1/models", nil, bearer); rec.Code != http.StatusUnauthorized {
		t.Errorf("a revoked key: %d; want 401", rec.Code)
	}
}

// The gateway counts each model request per endpoint and credential (ADR-0033): tokens as the model
// server reported them, errors, and successful requests that reported none.
func TestEndpointRequestsAreCounted(t *testing.T) {
	f, svc := endpointFixture(t)
	ctx := context.Background()
	token, admin, _ := apiToken(t, f, "internal")
	p := domain.Principal{Subject: "admin", Email: "admin@example.test", TenantSlug: "internal", UserID: admin, Role: domain.RoleAdmin}
	made, err := svc.CreateEndpointKey(ctx, p, f.workload, "app", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(bearer, reply string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "http://"+f.host(f.workload)+"/v1/chat/completions", strings.NewReader(`{"messages":[]}`))
		req.RemoteAddr = fromThisMachine
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("X-Test-Reply", reply)
		rec := httptest.NewRecorder()
		f.proxy.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, reply := range []string{"json", "stream", "stream-without-usage", "busy"} {
		ask(made.Token, reply)
	}
	if code := ask(token, "json"); code != http.StatusOK {
		t.Fatalf("with an API token: %d", code)
	}
	f.proxy.(*access.Server).WaitForCounts() // counts are written in the background
	var got []domain.InferenceUsage
	err = f.st.InTx(ctx, func(q store.Queries) error {
		var err error
		got, err = q.InferenceUsage(ctx, f.tenant, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return err
	})
	if err != nil || len(got) != 2 {
		t.Fatalf("InferenceUsage = %+v, %v; want a row for the key and one for the token", got, err)
	}
	for _, u := range got {
		switch u.Via {
		case domain.AuthEndpointKey:
			if u.CredentialID != made.Key.ID || u.UserID != admin || u.Requests != 4 || u.Errors != 1 || u.Unreported != 1 ||
				u.PromptTokens != 12+7 || u.CompletionTokens != 5+3 {
				t.Errorf("the key's count = %+v", u)
			}
		case domain.AuthToken:
			if u.CredentialID != admin || u.Requests != 1 || u.PromptTokens != 12 || u.CompletionTokens != 5 {
				t.Errorf("the token's count = %+v", u)
			}
		}
	}
}

// A key's rate limit (ADR-0034): requests over it get 429 and aren't forwarded, and are counted as
// limited; a lifted limit applies to the next request; API tokens have none.
func TestEndpointKeyRateLimits(t *testing.T) {
	f, svc := endpointFixture(t)
	ctx := context.Background()
	token, admin, _ := apiToken(t, f, "internal")
	p := domain.Principal{Subject: "admin", Email: "admin@example.test", TenantSlug: "internal", UserID: admin, Role: domain.RoleAdmin}
	made, err := svc.CreateEndpointKey(ctx, p, f.workload, "app", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	models := func(bearer string) *httptest.ResponseRecorder {
		t.Helper()
		return f.do("GET", f.host(f.workload), "/v1/models", nil, map[string]string{"Authorization": "Bearer " + bearer})
	}
	for i := range 2 {
		rec := models(made.Token)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Ratelimit-Limit-Requests") != "2" ||
			rec.Header().Get("X-Ratelimit-Remaining-Requests") != []string{"1", "0"}[i] {
			t.Fatalf("request %d: %d %v", i+1, rec.Code, rec.Header())
		}
	}
	rec := models(made.Token)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "rate_limit_exceeded") ||
		rec.Header().Get("Retry-After") == "" || rec.Header().Get("X-Einsora-Served-By") != "" {
		t.Errorf("over the limit: %d %v %s; want 429, not forwarded", rec.Code, rec.Header(), rec.Body)
	}
	for range 3 {
		if rec := models(token); rec.Code != http.StatusOK || rec.Header().Get("X-Ratelimit-Limit-Requests") != "" {
			t.Errorf("an API token: %d %v; want no limit", rec.Code, rec.Header())
		}
	}
	if err := svc.SetEndpointKeyLimit(ctx, p, f.workload, made.Key.ID, 0); err != nil {
		t.Fatal(err)
	}
	if rec := models(made.Token); rec.Code != http.StatusOK || rec.Header().Get("X-Ratelimit-Limit-Requests") != "" {
		t.Errorf("after lifting the limit: %d %v", rec.Code, rec.Header())
	}

	f.proxy.(*access.Server).WaitForCounts()
	var got []domain.InferenceUsage
	err = f.st.InTx(ctx, func(q store.Queries) error {
		var err error
		got, err = q.InferenceUsage(ctx, f.tenant, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range got {
		if u.Via == domain.AuthEndpointKey && (u.Requests != 3 || u.Limited != 1) {
			t.Errorf("the key's count = %+v; want 3 forwarded, 1 limited", u)
		}
		if u.Via == domain.AuthToken && (u.Requests != 3 || u.Limited != 0) {
			t.Errorf("the token's count = %+v", u)
		}
	}
}
