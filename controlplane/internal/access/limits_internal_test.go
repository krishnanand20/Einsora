package access

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A key's bucket (ADR-0034): a burst of its limit, then its limit a minute; over it, when to retry.
func TestLimiter(t *testing.T) {
	var l limiter
	key, other := uuid.New(), uuid.New()
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	if r := l.take(key, 0, t0); !r.allowed || r.limit != 0 {
		t.Errorf("no limit = %+v", r)
	}
	for i := range 3 {
		if r := l.take(key, 3, t0); !r.allowed || r.remaining != 2-i {
			t.Fatalf("request %d of a burst of 3 = %+v", i+1, r)
		}
	}
	r := l.take(key, 3, t0)
	if r.allowed || r.retry != 20*time.Second || r.reset != time.Minute || r.remaining != 0 {
		t.Errorf("the 4th = %+v; want refused, retry in 20s (3 a minute), full in a minute", r)
	}
	if r := l.take(other, 3, t0); !r.allowed {
		t.Errorf("another key = %+v; want its own bucket", r)
	}
	if r := l.take(key, 3, t0.Add(10*time.Second)); r.allowed || r.retry != 10*time.Second {
		t.Errorf("half a refill later = %+v; want retry in 10s", r)
	}
	if r := l.take(key, 3, t0.Add(20*time.Second)); !r.allowed {
		t.Errorf("a refill later = %+v; want allowed", r)
	}
	// A lower limit applies at once: what's left is cut to it.
	if r := l.take(other, 1, t0.Add(20*time.Second)); !r.allowed || r.remaining != 0 {
		t.Errorf("lowered to 1 = %+v", r)
	}
	if r := l.take(other, 1, t0.Add(21*time.Second)); r.allowed {
		t.Errorf("over the lowered limit = %+v", r)
	}
	// Lifted, the bucket goes; idle a minute, it's dropped.
	l.take(key, 0, t0.Add(21*time.Second))
	if _, ok := l.buckets[key]; ok {
		t.Error("a key without a limit keeps its bucket")
	}
	l.take(uuid.New(), 5, t0.Add(2*time.Minute))
	if _, ok := l.buckets[other]; ok || len(l.buckets) != 1 {
		t.Errorf("after a minute idle: %d buckets; want only the new one", len(l.buckets))
	}

	rec := httptest.NewRecorder()
	rate{limit: 3, retry: 19500 * time.Millisecond, reset: time.Minute}.refuse(rec, "req-1")
	h := rec.Header()
	if rec.Code != http.StatusTooManyRequests || h.Get("Retry-After") != "20" || h.Get("Retry-After-Ms") != "19500" ||
		h.Get("X-Ratelimit-Limit-Requests") != "3" || h.Get("X-Ratelimit-Remaining-Requests") != "0" ||
		h.Get("X-Ratelimit-Reset-Requests") != "1m0s" || h.Get("X-Request-ID") != "req-1" {
		t.Errorf("refused: %d %v %s", rec.Code, h, rec.Body)
	}
}
