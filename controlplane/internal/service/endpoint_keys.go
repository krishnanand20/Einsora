package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Endpoint keys (ADR-0032): a key calls one model endpoint's API, and nothing else in Einsora, so an
// app can be given access to a model without an API token, which acts as its account everywhere. A
// key acts for the account that made it, while that account is active and may see the endpoint.

// maxEndpointKeys bounds an endpoint's working keys: past it, one is revoked first.
const maxEndpointKeys = 100

// CreatedEndpointKey is a new key, with its value, which is shown only now.
type CreatedEndpointKey struct {
	Key   domain.EndpointKey
	Token string
}

// CreateEndpointKey makes a key for endpoint id, named name, that lasts ttl (0: until revoked), with a
// rate limit of requestsPerMinute (0: none; ADR-0034). Anyone who may see the endpoint may make one:
// its creator, and its team's admins.
func (s *Service) CreateEndpointKey(ctx context.Context, p domain.Principal, id uuid.UUID, name string, ttl time.Duration,
	requestsPerMinute int) (CreatedEndpointKey, error) {
	if err := requireAccount(p); err != nil {
		return CreatedEndpointKey{}, err
	}
	if err := checkKeyLimit(requestsPerMinute); err != nil {
		return CreatedEndpointKey{}, err
	}
	if !domain.ValidTokenName(name) {
		return CreatedEndpointKey{}, invalid("a key's name is 1-64 printable characters")
	}
	if ttl < 0 || ttl > maxTokenTTL {
		return CreatedEndpointKey{}, invalid("a key can last at most 366 days (or not expire)")
	}
	token, hash, err := credential.NewToken(domain.EndpointKeyPrefix)
	if err != nil {
		return CreatedEndpointKey{}, err
	}
	now := s.now().UTC()
	out := CreatedEndpointKey{Token: token}
	_, err = s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		if err := managedByEndpoint(*w, "make keys for"); err != nil {
			return err
		}
		switch {
		case w.Kind != domain.KindEndpoint:
			return invalid("only model endpoints take keys")
		case w.State == domain.StateDeleting || w.State == domain.StateDeleted:
			return invalid("this endpoint is being deleted")
		}
		keys, err := q.ListEndpointKeys(ctx, t.ID, w.ID)
		if err != nil {
			return err
		}
		working := 0
		for _, k := range keys {
			if k.Usable(now) {
				working++
			}
		}
		if working >= maxEndpointKeys {
			return domain.Errorf(domain.CodeConflict, "this endpoint has %d working keys, the most it can have: revoke one first", maxEndpointKeys)
		}
		out.Key = domain.EndpointKey{ID: uuid.Must(uuid.NewV7()), TenantID: t.ID, WorkloadID: w.ID, CreatedBy: p.UserID,
			Name: name, Prefix: token[:len(domain.EndpointKeyPrefix)+4], TokenHash: hash, CreatedAt: now, RequestsPerMinute: requestsPerMinute}
		if ttl > 0 {
			out.Key.ExpiresAt = now.Add(ttl)
		}
		return q.CreateEndpointKey(ctx, out.Key)
	})
	if err != nil {
		return CreatedEndpointKey{}, err
	}
	return out, nil
}

// EndpointKeyInfo is a key and the email of the account that made it.
type EndpointKeyInfo struct {
	Key            domain.EndpointKey
	CreatedByEmail string
}

// ListEndpointKeys lists endpoint id's keys, used and revoked ones too, for those who may see it.
func (s *Service) ListEndpointKeys(ctx context.Context, p domain.Principal, id uuid.UUID) ([]EndpointKeyInfo, error) {
	var out []EndpointKeyInfo
	_, err := s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		keys, err := q.ListEndpointKeys(ctx, t.ID, w.ID)
		if err != nil {
			return err
		}
		emails, err := s.emails(ctx, q, t.ID)
		if err != nil {
			return err
		}
		for _, k := range keys {
			email, ok := emails[k.CreatedBy]
			if !ok { // the owner, acting in another team: their account is elsewhere
				if u, err := q.UserByID(ctx, k.CreatedBy); err == nil && u.Role == domain.RoleOwner {
					email = u.Email
				}
			}
			out = append(out, EndpointKeyInfo{Key: k, CreatedByEmail: email})
		}
		return nil
	})
	return out, err
}

// RevokeEndpointKey stops key keyID of endpoint id working, at once.
func (s *Service) RevokeEndpointKey(ctx context.Context, p domain.Principal, id, keyID uuid.UUID) error {
	_, err := s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		return q.RevokeEndpointKey(ctx, t.ID, w.ID, keyID, s.now().UTC())
	})
	return err
}

// SetEndpointKeyLimit sets the rate limit of key keyID of endpoint id to requestsPerMinute (0: none;
// ADR-0034), for its next request. Anyone who may see the endpoint may change it, as they may revoke
// the key; a revoked key's limit can't be changed.
func (s *Service) SetEndpointKeyLimit(ctx context.Context, p domain.Principal, id, keyID uuid.UUID, requestsPerMinute int) error {
	if err := checkKeyLimit(requestsPerMinute); err != nil {
		return err
	}
	_, err := s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		return q.SetEndpointKeyLimit(ctx, t.ID, w.ID, keyID, requestsPerMinute)
	})
	return err
}

func checkKeyLimit(requestsPerMinute int) error {
	if requestsPerMinute < 0 || requestsPerMinute > domain.MaxKeyRequestsPerMinute {
		return invalid("a key's rate limit is 0 (none) to %d requests a minute", domain.MaxKeyRequestsPerMinute)
	}
	return nil
}

// PrincipalForEndpointKey is who token acts as, to call endpoint workloadID: the account that made the
// key, in the key's team. The key must be usable and for this endpoint, and its account active and
// still allowed to see the endpoint; anything else is the same error as an unknown key, so a key
// tells nothing about other endpoints.
func (s *Service) PrincipalForEndpointKey(ctx context.Context, token string, workloadID uuid.UUID) (domain.Principal, error) {
	refused := domain.Errorf(domain.CodeUnauthenticated, "invalid, expired, or revoked endpoint key")
	if len(token) < len(domain.EndpointKeyPrefix)+16 || token[:len(domain.EndpointKeyPrefix)] != domain.EndpointKeyPrefix {
		return domain.Principal{}, refused
	}
	now := s.now().UTC()
	var p domain.Principal
	err := s.store.InTx(ctx, func(q store.Queries) error {
		k, err := q.EndpointKeyByHash(ctx, credential.HashToken(token))
		if domain.IsNotFound(err) {
			return refused
		}
		if err != nil {
			return err
		}
		if !k.Usable(now) || k.WorkloadID != workloadID {
			return refused
		}
		u, err := q.UserByID(ctx, k.CreatedBy)
		if domain.IsNotFound(err) {
			return refused
		}
		if err != nil {
			return err
		}
		w, err := q.GetWorkload(ctx, k.TenantID, k.WorkloadID)
		if domain.IsNotFound(err) {
			return refused
		}
		if err != nil {
			return err
		}
		if !u.MaySee(w) {
			return refused
		}
		t, err := q.TenantByID(ctx, k.TenantID)
		if err != nil {
			return err
		}
		if now.Sub(k.LastUsedAt) >= touchEvery {
			if err := q.TouchEndpointKey(ctx, k.ID, now); err != nil {
				return err
			}
		}
		p = domain.Principal{Subject: u.Email, Email: u.Email, TenantSlug: t.Slug, UserID: u.ID, Role: u.Role,
			Via: domain.AuthEndpointKey, Credential: fmt.Sprintf("endpoint key %q (%s…)", k.Name, k.Prefix), KeyID: k.ID,
			KeyRequestsPerMinute: k.RequestsPerMinute}
		return nil
	})
	return p, err
}
