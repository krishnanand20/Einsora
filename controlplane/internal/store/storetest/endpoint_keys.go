package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// testEndpointKeys (ADR-0032): a key belongs to one of its team's workloads; it's found by its hash;
// listing, revoking, and limiting stay within the team and the workload; and a revocation keeps its
// first time.
func testEndpointKeys(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	alice := domain.User{ID: uuid.New(), TenantID: a.ID, Email: "alice@example.com", PasswordHash: "hash", Role: domain.RoleMember, CreatedAt: t0}
	tx(t, st, func(q store.Queries) error { return q.CreateUser(ctx, alice) })
	w, other := workload(t, st, a, domain.StateRunning, 1), workload(t, st, a, domain.StateRunning, 1)
	key := domain.EndpointKey{ID: uuid.New(), TenantID: a.ID, WorkloadID: w.ID, CreatedBy: alice.ID, Name: "my app",
		Prefix: "tek_abcd", TokenHash: "key-hash", CreatedAt: t0, ExpiresAt: t0.Add(24 * time.Hour), RequestsPerMinute: 60}
	tx(t, st, func(q store.Queries) error { return q.CreateEndpointKey(ctx, key) })
	notFound := func(what string, fn func(store.Queries) error) {
		t.Helper()
		if err := st.InTx(ctx, fn); !domain.IsNotFound(err) {
			t.Errorf("%s = %v, want not found", what, err)
		}
	}
	notFound("a key for another team's workload", func(q store.Queries) error {
		k := key
		k.ID, k.TokenHash, k.TenantID = uuid.New(), "h2", b.ID
		return q.CreateEndpointKey(ctx, k)
	})
	if err := st.InTx(ctx, func(q store.Queries) error {
		k := key
		k.ID = uuid.New()
		return q.CreateEndpointKey(ctx, k)
	}); err == nil {
		t.Error("stored two keys with one hash")
	}

	tx(t, st, func(q store.Queries) error {
		got, err := q.EndpointKeyByHash(ctx, "key-hash")
		if err != nil || got.ID != key.ID || got.WorkloadID != w.ID || got.CreatedBy != alice.ID || got.Name != "my app" || got.RequestsPerMinute != 60 ||
			!got.ExpiresAt.Equal(key.ExpiresAt) || !got.LastUsedAt.IsZero() || !got.Usable(t0) || got.Usable(t0.Add(25*time.Hour)) {
			t.Errorf("EndpointKeyByHash = %+v, %v", got, err)
		}
		if list, err := q.ListEndpointKeys(ctx, a.ID, w.ID); err != nil || len(list) != 1 {
			t.Errorf("ListEndpointKeys = %+v, %v", list, err)
		}
		if list, err := q.ListEndpointKeys(ctx, a.ID, other.ID); err != nil || len(list) != 0 {
			t.Errorf("another workload's keys = %+v, %v", list, err)
		}
		if list, err := q.ListEndpointKeys(ctx, b.ID, w.ID); err != nil || len(list) != 0 {
			t.Errorf("another team's view = %+v, %v", list, err)
		}
		return q.TouchEndpointKey(ctx, key.ID, t0.Add(time.Hour))
	})
	notFound("an unknown key", func(q store.Queries) error { _, err := q.EndpointKeyByHash(ctx, "nope"); return err })

	// Rate limits (ADR-0034): changed only within the team and the workload; never negative.
	tx(t, st, func(q store.Queries) error { return q.SetEndpointKeyLimit(ctx, a.ID, w.ID, key.ID, 0) })
	tx(t, st, func(q store.Queries) error { return q.SetEndpointKeyLimit(ctx, a.ID, w.ID, key.ID, 120) })
	notFound("limiting from another team", func(q store.Queries) error { return q.SetEndpointKeyLimit(ctx, b.ID, w.ID, key.ID, 1) })
	notFound("limiting through another workload", func(q store.Queries) error { return q.SetEndpointKeyLimit(ctx, a.ID, other.ID, key.ID, 1) })
	if err := st.InTx(ctx, func(q store.Queries) error { return q.SetEndpointKeyLimit(ctx, a.ID, w.ID, key.ID, -1) }); err == nil {
		t.Error("stored a negative rate limit")
	}
	negative := key
	negative.ID, negative.TokenHash, negative.RequestsPerMinute = uuid.New(), "negative-hash", -1
	if err := st.InTx(ctx, func(q store.Queries) error { return q.CreateEndpointKey(ctx, negative) }); err == nil {
		t.Error("created a key with a negative rate limit")
	}
	tx(t, st, func(q store.Queries) error {
		if got, err := q.EndpointKeyByHash(ctx, "key-hash"); err != nil || got.RequestsPerMinute != 120 {
			t.Errorf("after a new limit = %+v, %v", got, err)
		}
		return nil
	})
	notFound("revoking from another team", func(q store.Queries) error { return q.RevokeEndpointKey(ctx, b.ID, w.ID, key.ID, t0) })
	notFound("revoking through another workload", func(q store.Queries) error { return q.RevokeEndpointKey(ctx, a.ID, other.ID, key.ID, t0) })
	tx(t, st, func(q store.Queries) error { return q.RevokeEndpointKey(ctx, a.ID, w.ID, key.ID, t0.Add(2*time.Hour)) })
	tx(t, st, func(q store.Queries) error { return q.RevokeEndpointKey(ctx, a.ID, w.ID, key.ID, t0.Add(3*time.Hour)) })
	notFound("limiting a revoked key", func(q store.Queries) error { return q.SetEndpointKeyLimit(ctx, a.ID, w.ID, key.ID, 1) })
	tx(t, st, func(q store.Queries) error {
		got, err := q.EndpointKeyByHash(ctx, "key-hash")
		if err != nil || !got.LastUsedAt.Equal(t0.Add(time.Hour)) || !got.RevokedAt.Equal(t0.Add(2*time.Hour)) || got.Usable(t0) {
			t.Errorf("after use and revocation = %+v, %v", got, err)
		}
		return nil
	})
}
