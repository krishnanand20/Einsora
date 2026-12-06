package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// flaky answers with the statuses in order (0: drop the connection), then 201 with a workload, and
// records each request's Idempotency-Key.
type flaky struct {
	mu       sync.Mutex
	statuses []int
	headers  []http.Header
	keys     []string
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.keys = append(f.keys, r.Header.Get(client.IdempotencyKeyHeader))
	status, header := http.StatusCreated, http.Header{}
	if n := len(f.keys) - 1; n < len(f.statuses) {
		status = f.statuses[n]
		if n < len(f.headers) {
			header = f.headers[n]
		}
	}
	f.mu.Unlock()
	if status == 0 {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close() // the connection is lost before any answer
		}
		return
	}
	for k, v := range header {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status == http.StatusCreated || status == http.StatusOK {
		_, _ = w.Write([]byte(`{"id":"0190a000-0000-7000-8000-000000000001","name":"nb","state":"pending"}`))
		return
	}
	code := "unavailable"
	if status == http.StatusConflict {
		code = "idempotency_key_in_use"
	}
	_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"try again","request_id":"r"}}`))
}

func newFlaky(t *testing.T, f *flaky) (*client.Client, *[]time.Duration) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := client.FromEnv(func(k string) string {
		return map[string]string{"EINSORA_API_URL": srv.URL, "EINSORA_DEV_TENANT": "acme"}[k]
	})
	var waits []time.Duration
	client.SetSleep(c, func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil })
	return c, &waits
}

// A launch is sent again, with the same Idempotency-Key, when the server is busy or the connection
// is lost (ADR-0037), waiting at least as long as the server asked.
func TestLaunchIsSentAgainWithItsKey(t *testing.T) {
	f := &flaky{
		statuses: []int{http.StatusServiceUnavailable, 0, http.StatusConflict},
		headers:  []http.Header{{"Retry-After": {"2"}}},
	}
	c, waits := newFlaky(t, f)
	w, err := c.Launch(context.Background(), client.LaunchInput{Name: "nb"})
	if err != nil || w.Name != "nb" {
		t.Fatalf("launch = %+v, %v", w, err)
	}
	if len(f.keys) != 4 || f.keys[0] == "" || f.keys[1] != f.keys[0] || f.keys[2] != f.keys[0] || f.keys[3] != f.keys[0] {
		t.Fatalf("keys = %q; want one key, sent 4 times", f.keys)
	}
	// Go's transport itself sends a request with an Idempotency-Key again once when a reused
	// connection drops, so a lost connection may cost no wait of the client's own.
	if len(*waits) < 2 || (*waits)[0] < 2*time.Second {
		t.Errorf("waits = %v; want one per answer that said to wait, the first at least the 2s the server asked", *waits)
	}
	for _, d := range *waits {
		if d <= 0 || d > 8*time.Second {
			t.Errorf("wait %v; want between 0 and 8s", d)
		}
	}
	// Each launch is a new request, with a key of its own.
	if _, err := c.Launch(context.Background(), client.LaunchInput{Name: "nb"}); err != nil || f.keys[4] == f.keys[0] {
		t.Errorf("second launch: %v, key %q; want a new key", err, f.keys[4])
	}
}

// What isn't safe to send again is sent once, and so is anything the server says to wait long for.
func TestOnlySafeRequestsAreSentAgain(t *testing.T) {
	f := &flaky{statuses: []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable}}
	c, _ := newFlaky(t, f)
	if _, err := c.CreateTeam(context.Background(), client.CreateTeamInput{Name: "x"}); err == nil || len(f.keys) != 1 {
		t.Errorf("a POST without a key: %v after %d requests; want the error after 1", err, len(f.keys))
	}

	f = &flaky{statuses: []int{http.StatusTooManyRequests}, headers: []http.Header{{"Retry-After": {"60"}}}}
	c, _ = newFlaky(t, f)
	var apiErr *client.APIError
	if _, err := c.ListWorkloads(context.Background(), false); !errors.As(err, &apiErr) || apiErr.Status != 429 || len(f.keys) != 1 {
		t.Errorf("asked to wait a minute: %v after %d requests; want the 429, at once", err, len(f.keys))
	}

	f = &flaky{statuses: []int{503, 503, 503, 503, 503}}
	c, _ = newFlaky(t, f)
	if _, err := c.ListWorkloads(context.Background(), false); !errors.As(err, &apiErr) || apiErr.Status != 503 || len(f.keys) != 4 {
		t.Errorf("always unavailable: %v after %d requests; want the 503 after 4", err, len(f.keys))
	}
	if f.keys[0] != "" {
		t.Errorf("a read sent key %q; want none", f.keys[0])
	}
}
