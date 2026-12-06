package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// A key claimed by a request that never answered frees itself after a while, and every key
// expires after a day (ADR-0037).
func TestIdempotencyKeysGoStaleAndExpire(t *testing.T) {
	st := testutil.SeededStore(t)
	clock := testutil.NewClock(testutil.T0)
	svc := service.New(st, testutil.Catalog(t), clock.Now)
	ctx := context.Background()
	var claimed time.Time
	claim := func(key, hash string) (*service.IdempotentAnswer, error) {
		a, at, err := svc.ClaimIdempotencyKey(ctx, testutil.Acme, key, hash)
		if a == nil && err == nil {
			claimed = at
		}
		return a, err
	}
	finish := func(key string, status int, body string) {
		t.Helper()
		if err := svc.FinishIdempotencyKey(ctx, testutil.Acme, key, claimed, status, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	clock.Advance(1500 * time.Nanosecond) // finer than stores keep: a claim is still found by its time

	if a, err := claim("k", "h"); a != nil || err != nil {
		t.Fatalf("first claim = %v, %v", a, err)
	}
	first := claimed
	clock.Advance(time.Minute)
	if _, err := claim("k", "h"); !isCode(err, domain.CodeIdempotencyKeyInUse) {
		t.Fatalf("while it runs: %v; want in use", err)
	}
	clock.Advance(time.Minute) // the request is taken to have died with its server
	if a, err := claim("k", "h"); a != nil || err != nil {
		t.Fatalf("a stale claim = %v, %v; want it taken over", a, err)
	}
	// The first request was only slow: when it ends, it neither releases nor answers for the
	// request that took its key.
	for _, status := range []int{500, 201} {
		if err := svc.FinishIdempotencyKey(ctx, testutil.Acme, "k", first, status, []byte(`{"id":"first"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := claim("k", "h"); !isCode(err, domain.CodeIdempotencyKeyInUse) {
			t.Fatalf("after the first ended with %d: %v; want the key still held by the second", status, err)
		}
	}
	finish("k", 201, `{"id":"x"}`)
	clock.Advance(23 * time.Hour)
	if a, err := claim("k", "h"); err != nil || a == nil || a.Status != 201 || string(a.Body) != `{"id":"x"}` {
		t.Fatalf("within a day = %v, %v; want the answer", a, err)
	}
	if _, err := claim("k", "other"); !isCode(err, domain.CodeIdempotencyKeyReused) {
		t.Fatalf("another request with it: %v; want reused", err)
	}
	clock.Advance(time.Hour)
	if a, err := claim("k", "other"); a != nil || err != nil {
		t.Fatalf("after a day = %v, %v; want a new use of the key", a, err)
	}

	// Expired keys are removed as requests come in, not only when they're used again.
	if a, err := claim("old", "h"); a != nil || err != nil {
		t.Fatal(a, err)
	}
	clock.Advance(25 * time.Hour)
	if _, err := claim("new", "h"); err != nil {
		t.Fatal(err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		tn, _ := q.TenantBySlug(ctx, "acme")
		if _, err := q.GetIdempotencyKey(ctx, tn.ID, testutil.Acme.Subject, "old"); !domain.IsNotFound(err) {
			t.Errorf("an expired key: %v; want it removed", err)
		}
		return nil
	})

	// Answers that aren't kept release their key.
	for _, status := range []int{400, 409, 500} {
		if _, err := claim("failed", "h"); err != nil {
			t.Fatal(err)
		}
		finish("failed", status, `{}`)
	}
	if _, err := claim("big", "h"); err != nil {
		t.Fatal(err)
	}
	finish("big", 200, string(make([]byte, service.MaxIdempotentAnswer+1)))
	if a, err := claim("big", "h"); a != nil || err != nil {
		t.Errorf("an answer too large to keep = %v, %v; want the key free", a, err)
	}
}

func isCode(err error, code domain.Code) bool {
	got, _ := domain.CodeOf(err)
	return got == code
}
