package api_test

import (
	"net/http"
	"testing"
)

// The model requests report over the API (ADR-0033); its contents are tested in the service.
func TestInferenceUsageOverTheAPI(t *testing.T) {
	h := localServer(t)
	owner := signIn(t, h, request{})
	rec := do(t, h, request{method: "GET", path: "/v1/usage/requests?from=2026-01-01&to=2026-01-31", cookie: owner})
	if got := body(t, rec); rec.Code != http.StatusOK || got["items"] == nil || got["from"] != "2026-01-01T00:00:00Z" {
		t.Errorf("model requests: %d %v", rec.Code, got)
	}
	if rec := do(t, h, request{method: "GET", path: "/v1/usage/requests?from=soon", cookie: owner}); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad date: %d; want 400", rec.Code)
	}
}
