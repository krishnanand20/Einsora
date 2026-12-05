package service_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

func (c classFixture) endpoint(t *testing.T, p domain.Principal, name string) domain.Workload {
	t.Helper()
	w, err := c.svc.CreateWorkload(c.ctx, p, service.CreateWorkloadInput{Name: name, Kind: domain.KindEndpoint,
		ImageID: "openai-endpoint", GPUClass: "l40s-48gb", GPUCount: 1, ModelURI: "hf://Qwen/Qwen2.5-0.5B-Instruct"})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Endpoint keys (ADR-0032): whoever may see an endpoint makes keys for it; a key opens only its own
// endpoint, while it's usable and its maker is active and may still see the endpoint.
func TestEndpointKeys(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	mine := c.endpoint(t, c.s1, "mine")
	theirs := c.endpoint(t, c.s2, "theirs")

	made, err := svc.CreateEndpointKey(ctx, c.s1, mine.ID, "my app", 0, 0)
	if err != nil || !strings.HasPrefix(made.Token, domain.EndpointKeyPrefix) || made.Key.Prefix != made.Token[:8] ||
		made.Key.CreatedBy != c.s1.UserID || !made.Key.ExpiresAt.IsZero() || made.Key.TokenHash == made.Token {
		t.Fatalf("CreateEndpointKey = %+v, %v", made, err)
	}
	for name, call := range map[string]func() error{
		"a student making a key for another's endpoint": func() error {
			_, err := svc.CreateEndpointKey(ctx, c.s2, mine.ID, "x", 0, 0)
			return err
		},
		"a student listing another's keys": func() error { _, err := svc.ListEndpointKeys(ctx, c.s2, mine.ID); return err },
		"a student revoking another's key": func() error { return svc.RevokeEndpointKey(ctx, c.s2, mine.ID, made.Key.ID) },
		"the owner, in their own team":     func() error { _, err := svc.ListEndpointKeys(ctx, c.owner, mine.ID); return err },
	} {
		if err := call(); code(err) != domain.CodeNotFound {
			t.Errorf("%s = %v, want not found", name, err)
		}
	}
	for name, in := range map[string]struct {
		name string
		ttl  time.Duration
	}{"no name": {"", 0}, "a name with a control character": {"a\x00b", 0}, "over a year": {"x", 367 * 24 * time.Hour}} {
		if _, err := svc.CreateEndpointKey(ctx, c.s1, mine.ID, in.name, in.ttl, 0); code(err) != domain.CodeInvalid {
			t.Errorf("%s = %v, want invalid", name, err)
		}
	}
	// At most 100 working keys per endpoint; a revoked one makes room.
	many := c.endpoint(t, c.s2, "many")
	for i := 1; i < 100; i++ {
		if _, err := svc.CreateEndpointKey(ctx, c.s2, many.ID, "k", 0, 0); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	last, err := svc.CreateEndpointKey(ctx, c.s2, many.ID, "k", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateEndpointKey(ctx, c.s2, many.ID, "one too many", 0, 0); code(err) != domain.CodeConflict {
		t.Errorf("a 101st working key = %v, want conflict", err)
	}
	if err := svc.RevokeEndpointKey(ctx, c.s2, many.ID, last.Key.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateEndpointKey(ctx, c.s2, many.ID, "room again", 0, 0); err != nil {
		t.Errorf("a key after revoking one = %v", err)
	}
	nb := c.launch(c.s1, "nb")
	if _, err := svc.CreateEndpointKey(ctx, c.s1, nb.ID, "x", 0, 0); code(err) != domain.CodeInvalid {
		t.Errorf("a key for a notebook = %v, want invalid", err)
	}

	// The key acts as its maker, in its team, for its endpoint only.
	p, err := svc.PrincipalForEndpointKey(ctx, made.Token, mine.ID)
	if err != nil || p.UserID != c.s1.UserID || p.TenantSlug != "cs101" || p.Via != domain.AuthEndpointKey ||
		p.Credential != `endpoint key "my app" (`+made.Key.Prefix+`…)` || !p.Sees(mine) {
		t.Fatalf("PrincipalForEndpointKey = %+v, %v", p, err)
	}
	for name, try := range map[string]struct {
		token string
		id    uuid.UUID
	}{
		"for another endpoint":    {made.Token, theirs.ID},
		"an unknown key":          {domain.EndpointKeyPrefix + strings.Repeat("x", 43), mine.ID},
		"an API token's prefix":   {"tsk_" + made.Token[4:], mine.ID},
		"a key cut short":         {made.Token[:12], mine.ID},
		"for a workload not here": {made.Token, uuid.New()},
	} {
		if _, err := svc.PrincipalForEndpointKey(ctx, try.token, try.id); code(err) != domain.CodeUnauthenticated {
			t.Errorf("a key %s = %v, want unauthenticated", name, err)
		}
	}
	if keys, err := svc.ListEndpointKeys(ctx, c.ta, mine.ID); err != nil || len(keys) != 1 || keys[0].Key.LastUsedAt.IsZero() ||
		keys[0].CreatedByEmail != "s1@example.com" {
		t.Errorf("the TA's view of the keys = %+v, %v; want one, used", keys, err)
	}

	// Expiry, and revocation.
	short, err := svc.CreateEndpointKey(ctx, c.s1, mine.ID, "short", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.clock.Advance(2 * time.Hour)
	if _, err := svc.PrincipalForEndpointKey(ctx, short.Token, mine.ID); code(err) != domain.CodeUnauthenticated {
		t.Errorf("an expired key = %v", err)
	}
	if err := svc.RevokeEndpointKey(ctx, c.s1, mine.ID, made.Key.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PrincipalForEndpointKey(ctx, made.Token, mine.ID); code(err) != domain.CodeUnauthenticated {
		t.Errorf("a revoked key = %v", err)
	}

	// A key ends with its maker: disabled, or no longer allowed to see the endpoint.
	byTA, err := svc.CreateEndpointKey(ctx, c.ta, theirs.ID, "ta's", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	bys2, err := svc.CreateEndpointKey(ctx, c.s2, theirs.ID, "s2's", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := svc.ChangeMember(ctx, c.inClass, c.s2.UserID, service.MemberChange{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PrincipalForEndpointKey(ctx, bys2.Token, theirs.ID); code(err) != domain.CodeUnauthenticated {
		t.Errorf("a disabled maker's key = %v", err)
	}
	if _, err := svc.PrincipalForEndpointKey(ctx, byTA.Token, theirs.ID); err != nil {
		t.Errorf("the TA's key, its maker still allowed = %v", err)
	}
	if _, err := svc.ChangeMember(ctx, c.inClass, c.ta.UserID, service.MemberChange{Role: domain.RoleMember}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PrincipalForEndpointKey(ctx, byTA.Token, theirs.ID); code(err) != domain.CodeUnauthenticated {
		t.Errorf("a demoted maker's key for an endpoint they can't see = %v", err)
	}
}

// Rate limits (ADR-0034): set when a key is made, changed by whoever may see its endpoint, and
// passed to the gateway with the key's next request.
func TestEndpointKeyLimits(t *testing.T) {
	c := newClass(t)
	ctx, svc := c.ctx, c.svc
	mine := c.endpoint(t, c.s1, "mine")
	for _, rpm := range []int{-1, domain.MaxKeyRequestsPerMinute + 1} {
		if _, err := svc.CreateEndpointKey(ctx, c.s1, mine.ID, "app", 0, rpm); code(err) != domain.CodeInvalid {
			t.Errorf("a key limited to %d a minute = %v, want invalid", rpm, err)
		}
	}
	made, err := svc.CreateEndpointKey(ctx, c.s1, mine.ID, "app", 0, 60)
	if err != nil || made.Key.RequestsPerMinute != 60 {
		t.Fatalf("CreateEndpointKey = %+v, %v", made.Key, err)
	}
	limit := func() int {
		t.Helper()
		p, err := svc.PrincipalForEndpointKey(ctx, made.Token, mine.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p.KeyRequestsPerMinute
	}
	if got := limit(); got != 60 {
		t.Errorf("the gateway's limit = %d, want 60", got)
	}
	if err := svc.SetEndpointKeyLimit(ctx, c.ta, mine.ID, made.Key.ID, 0); err != nil {
		t.Fatalf("the TA lifting the limit = %v", err)
	}
	if got := limit(); got != 0 {
		t.Errorf("after lifting it = %d, want 0 (none)", got)
	}
	for name, call := range map[string]func() error{
		"a student limiting another's key": func() error { return svc.SetEndpointKeyLimit(ctx, c.s2, mine.ID, made.Key.ID, 1) },
		"the owner, in their own team":     func() error { return svc.SetEndpointKeyLimit(ctx, c.owner, mine.ID, made.Key.ID, 1) },
		"a key not on this endpoint": func() error {
			return svc.SetEndpointKeyLimit(ctx, c.s1, c.endpoint(t, c.s1, "other").ID, made.Key.ID, 1)
		},
	} {
		if err := call(); code(err) != domain.CodeNotFound {
			t.Errorf("%s = %v, want not found", name, err)
		}
	}
	if err := svc.SetEndpointKeyLimit(ctx, c.s1, mine.ID, made.Key.ID, -5); code(err) != domain.CodeInvalid {
		t.Errorf("a negative limit = %v, want invalid", err)
	}
	if err := svc.RevokeEndpointKey(ctx, c.s1, mine.ID, made.Key.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetEndpointKeyLimit(ctx, c.s1, mine.ID, made.Key.ID, 1); code(err) != domain.CodeNotFound {
		t.Errorf("limiting a revoked key = %v, want not found", err)
	}
}
