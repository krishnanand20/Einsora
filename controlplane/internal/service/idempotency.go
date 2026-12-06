package service

import (
	"context"
	"errors"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Idempotency keys (ADR-0037), as the IETF's Idempotency-Key header draft describes: a client that
// sends a request again, after a lost connection or a timeout, with the same key, gets the first
// answer instead of a second workload.
const (
	// IdempotencyKeyTTL is how long a key and its answer are kept.
	IdempotencyKeyTTL = 24 * time.Hour
	// idempotencyStale is how long a key stays claimed by a request that hasn't answered: past it,
	// the request is taken to have died with its server, and the key can be claimed again.
	idempotencyStale = 2 * time.Minute
	// MaxIdempotentAnswer is the largest answer kept; a larger one isn't, and its key is released.
	MaxIdempotentAnswer   = 64 << 10
	idempotencySweepEvery = time.Minute
)

// IdempotentAnswer is a stored answer, sent again for a repeated request.
type IdempotentAnswer struct {
	Status int
	Body   []byte
}

// ClaimIdempotencyKey claims key for p's request, whose content hashes to requestHash. It returns
// the stored answer if the same request already ran (send it again; run nothing), or nil and when
// p claimed the key: run the request, then call FinishIdempotencyKey with that time. A key still
// claimed by a running request is a conflict, and the same key on a different request is refused.
func (s *Service) ClaimIdempotencyKey(ctx context.Context, p domain.Principal, key, requestHash string) (*IdempotentAnswer, time.Time, error) {
	if len(key) < 1 || len(key) > 255 {
		return nil, time.Time{}, domain.Errorf(domain.CodeInvalid, "Idempotency-Key must be 1 to 255 characters")
	}
	// To the microsecond, which every store keeps: the claim is found again by its time.
	now := s.now().UTC().Truncate(time.Microsecond)
	s.sweepIdempotencyKeys(ctx, now)
	var answer *IdempotentAnswer
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		answer = nil // in case the transaction is tried again
		claim := domain.IdempotencyRecord{TenantID: t.ID, Subject: p.Subject, Key: key, RequestHash: requestHash, CreatedAt: now}
		r, err := q.GetIdempotencyKey(ctx, t.ID, p.Subject, key)
		switch {
		case domain.IsNotFound(err):
			return q.InsertIdempotencyKey(ctx, claim)
		case err != nil:
			return err
		case now.Sub(r.CreatedAt) >= IdempotencyKeyTTL, r.Pending() && now.Sub(r.CreatedAt) >= idempotencyStale:
			// Expired, or claimed by a request that died: it's a new use of the key.
			if err := q.DeleteIdempotencyKey(ctx, t.ID, p.Subject, key, r.CreatedAt); err != nil {
				return err
			}
			return q.InsertIdempotencyKey(ctx, claim)
		case r.RequestHash != requestHash:
			return domain.Errorf(domain.CodeIdempotencyKeyReused,
				"this Idempotency-Key was used for a different request in the last %s; use a new key for a new request", IdempotencyKeyTTL)
		case r.Pending():
			return domain.Errorf(domain.CodeIdempotencyKeyInUse, "a request with this Idempotency-Key is still running; send it again in a moment for its answer")
		}
		answer = &IdempotentAnswer{Status: r.Status, Body: r.Body}
		return nil
	})
	if code, _ := domain.CodeOf(err); code == domain.CodeConflict {
		// Another request claimed it between the read and the insert.
		return nil, time.Time{}, domain.Errorf(domain.CodeIdempotencyKeyInUse, "a request with this Idempotency-Key is still running; send it again in a moment for its answer")
	}
	if err != nil || answer != nil {
		return answer, time.Time{}, err
	}
	return nil, now, nil
}

// FinishIdempotencyKey keeps the answer to a request p claimed key for at claimed, when it
// succeeded (a status below 400) and is small enough. Otherwise the key is released, so the
// request can be sent again with it: a failed request changed nothing worth replaying. Either
// acts only on that claim: if it went stale and another request took the key, that one answers.
func (s *Service) FinishIdempotencyKey(ctx context.Context, p domain.Principal, key string, claimed time.Time, status int, body []byte) error {
	return s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		if status >= 400 || status < 100 || len(body) > MaxIdempotentAnswer {
			return q.DeleteIdempotencyKey(ctx, t.ID, p.Subject, key, claimed)
		}
		err := q.CompleteIdempotencyKey(ctx, t.ID, p.Subject, key, claimed, status, body)
		if domain.IsNotFound(err) {
			return nil // taken over after it went stale: the request that took it answers for it
		}
		return err
	})
}

// sweepIdempotencyKeys removes expired keys, at most once a minute. A failure is retried later:
// an expired key is treated as absent anyway.
func (s *Service) sweepIdempotencyKeys(ctx context.Context, now time.Time) {
	last := s.swept.Load()
	if now.UnixNano()-last < int64(idempotencySweepEvery) || !s.swept.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	err := s.store.InTx(ctx, func(q store.Queries) error {
		_, err := q.DeleteIdempotencyKeysBefore(ctx, now.Add(-IdempotencyKeyTTL))
		return err
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		s.swept.Store(last) // try again on the next request
	}
}
