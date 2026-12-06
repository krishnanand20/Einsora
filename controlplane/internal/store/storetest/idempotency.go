package storetest

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Idempotency keys (ADR-0037): claimed pending, completed once with the answer, scoped to the tenant
// and the person who sent them, and removed when they expire.
func testIdempotencyKeys(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	claim := domain.IdempotencyRecord{TenantID: a.ID, Subject: "ann", Key: "k-1", RequestHash: "h1", CreatedAt: t0}
	tx(t, st, func(q store.Queries) error { return q.InsertIdempotencyKey(ctx, claim) })

	for name, tt := range map[string]struct {
		fn   func(q store.Queries) error
		want domain.Code
	}{
		"the same key again": {func(q store.Queries) error { return q.InsertIdempotencyKey(ctx, claim) }, domain.CodeConflict},
		"a key for a missing tenant": {func(q store.Queries) error {
			orphan := claim
			orphan.TenantID = uuid.New()
			return q.InsertIdempotencyKey(ctx, orphan)
		}, domain.CodeNotFound},
		"completing an unknown key": {func(q store.Queries) error {
			return q.CompleteIdempotencyKey(ctx, a.ID, "ann", "k-unknown", t0, 201, []byte("{}"))
		}, domain.CodeNotFound},
		// A request whose claim was taken over doesn't answer for the one that took it.
		"completing another claim of the key": {func(q store.Queries) error {
			return q.CompleteIdempotencyKey(ctx, a.ID, "ann", "k-1", t0.Add(2*time.Minute), 201, []byte("{}"))
		}, domain.CodeNotFound},
	} {
		if code, _ := domain.CodeOf(st.InTx(ctx, tt.fn)); code != tt.want {
			t.Errorf("%s: code = %q, want %q", name, code, tt.want)
		}
	}

	// The same key from another person or another team is theirs, not this one.
	tx(t, st, func(q store.Queries) error {
		other := claim
		other.Subject = "bob"
		if err := q.InsertIdempotencyKey(ctx, other); err != nil {
			return err
		}
		other.TenantID, other.Subject = b.ID, "ann"
		return q.InsertIdempotencyKey(ctx, other)
	})
	tx(t, st, func(q store.Queries) error {
		got, err := q.GetIdempotencyKey(ctx, a.ID, "ann", "k-1")
		if err != nil || !got.Pending() || got.RequestHash != "h1" || !got.CreatedAt.Equal(t0) || len(got.Body) != 0 {
			t.Errorf("pending key = %+v, %v", got, err)
		}
		for _, who := range []struct {
			tenant  uuid.UUID
			subject string
		}{{a.ID, "carol"}, {b.ID, "bob"}} {
			if _, err := q.GetIdempotencyKey(ctx, who.tenant, who.subject, "k-1"); !domain.IsNotFound(err) {
				t.Errorf("another person's key: %v; want not found", err)
			}
		}
		return nil
	})

	// Completed once: the answer is kept, and a second completion finds nothing pending.
	answer := []byte(`{"id":"w"}`)
	tx(t, st, func(q store.Queries) error { return q.CompleteIdempotencyKey(ctx, a.ID, "ann", "k-1", t0, 201, answer) })
	if !domain.IsNotFound(st.InTx(ctx, func(q store.Queries) error {
		return q.CompleteIdempotencyKey(ctx, a.ID, "ann", "k-1", t0, 200, []byte("{}"))
	})) {
		t.Error("completing a completed key must be not found")
	}
	tx(t, st, func(q store.Queries) error {
		got, err := q.GetIdempotencyKey(ctx, a.ID, "ann", "k-1")
		if err != nil || got.Pending() || got.Status != 201 || !bytes.Equal(got.Body, answer) {
			t.Errorf("completed key = %+v, %v", got, err)
		}
		if bob, err := q.GetIdempotencyKey(ctx, a.ID, "bob", "k-1"); err != nil || !bob.Pending() {
			t.Errorf("bob's key = %+v, %v; want untouched", bob, err)
		}
		return nil
	})

	// Removed one at a time, only by the claim that made them, and when they expire.
	tx(t, st, func(q store.Queries) error {
		if err := q.DeleteIdempotencyKey(ctx, a.ID, "bob", "k-1", t0.Add(2*time.Minute)); err != nil {
			return err
		}
		if _, err := q.GetIdempotencyKey(ctx, a.ID, "bob", "k-1"); err != nil {
			t.Errorf("deleted by another claim of the key: %v; want it kept", err)
		}
		if err := q.DeleteIdempotencyKey(ctx, a.ID, "bob", "k-1", t0); err != nil {
			return err
		}
		if err := q.DeleteIdempotencyKey(ctx, a.ID, "bob", "k-1", t0); err != nil {
			return err // nothing there is fine
		}
		if _, err := q.GetIdempotencyKey(ctx, a.ID, "bob", "k-1"); !domain.IsNotFound(err) {
			t.Errorf("deleted by its claim: %v; want it gone", err)
		}
		// A claim's time, to the microsecond, finds it again.
		later := domain.IdempotencyRecord{TenantID: a.ID, Subject: "ann", Key: "k-2", RequestHash: "h2",
			CreatedAt: t0.Add(time.Hour + 123456*time.Microsecond)}
		if err := q.InsertIdempotencyKey(ctx, later); err != nil {
			return err
		}
		return q.CompleteIdempotencyKey(ctx, a.ID, "ann", "k-2", later.CreatedAt, 201, answer)
	})
	tx(t, st, func(q store.Queries) error {
		if n, err := q.DeleteIdempotencyKeysBefore(ctx, t0.Add(time.Minute)); err != nil || n != 2 {
			t.Errorf("DeleteIdempotencyKeysBefore = %d, %v; want ann's k-1 and bravo's", n, err)
		}
		if _, err := q.GetIdempotencyKey(ctx, a.ID, "ann", "k-2"); err != nil {
			t.Errorf("a newer key: %v; want it kept", err)
		}
		return nil
	})
}
