package domain

import (
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// User is a local account (ADR-0012): someone who signs in with an email and a password. Each
// belongs to one tenant for now; invites and teams arrive in Phase 2.
type User struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Email        string // normalized: trimmed and lowercase
	PasswordHash string // argon2id, from package credential; never the password
	Role         Role
	CreatedAt    time.Time
	DisabledAt   time.Time // zero while the account is active
}

// Role is what an account may do in its team (ADR-0029).
type Role string

const (
	RoleOwner  Role = "owner"  // runs the instance, and acts in every team
	RoleAdmin  Role = "admin"  // organizes a team: its members, its invites, and every workload in it
	RoleMember Role = "member" // launches workloads, and sees their own
)

func (r Role) Valid() bool { return r == RoleOwner || r == RoleAdmin || r == RoleMember }

// SeesTeam reports whether the role sees and acts on every workload in its team, not only its own.
func (r Role) SeesTeam() bool { return r == RoleOwner || r == RoleAdmin }

// MaySee reports whether u, as it is now, may see and act on w (ADR-0029): u is active, and is the
// instance's owner (who acts in every team), or is in w's team and an admin or w's creator. The
// access proxy checks it again while a session is open (ADR-0030).
func (u User) MaySee(w Workload) bool {
	switch {
	case !u.DisabledAt.IsZero():
		return false
	case u.Role == RoleOwner:
		return true
	}
	return u.TenantID == w.TenantID && (u.Role.SeesTeam() || w.UserID == u.ID)
}

// Invite lets one email address join a team with a role (ADR-0029). Only its token's hash is stored;
// the token is shown once, in the link that creates it.
type Invite struct {
	ID, TenantID uuid.UUID
	Email        string
	Role         Role // admin or member: owners aren't invited
	TokenHash    string
	CreatedBy    uuid.UUID
	CreatedAt    time.Time
	ExpiresAt    time.Time
	AcceptedAt   time.Time // zero until it's used
	RevokedAt    time.Time // zero unless it was revoked
}

// Usable reports whether the invite may still be accepted at time now.
func (i Invite) Usable(now time.Time) bool {
	return i.AcceptedAt.IsZero() && i.RevokedAt.IsZero() && now.Before(i.ExpiresAt)
}

// Session is a signed-in browser. Only the hash of its token is stored.
type Session struct {
	TokenHash string
	UserID    uuid.UUID
	CreatedAt time.Time
	ExpiresAt time.Time
}

// APIToken is a credential for the CLI and scripts. Only the hash of the token is stored; the token
// itself is shown once, when it's created.
type APIToken struct {
	ID         uuid.UUID
	UserID     uuid.UUID
	Name       string
	Prefix     string // the first characters, so its owner can recognize it in a list
	TokenHash  string
	CreatedAt  time.Time
	ExpiresAt  time.Time // zero for a token that doesn't expire
	LastUsedAt time.Time // zero until first used
	RevokedAt  time.Time // zero while it's valid
}

// Usable reports whether the token may still authenticate at time now.
func (t APIToken) Usable(now time.Time) bool {
	return t.RevokedAt.IsZero() && (t.ExpiresAt.IsZero() || now.Before(t.ExpiresAt))
}

// AccessTicket lets one person open one workload once, through the access proxy (ADR-0017). Only
// its hash is stored.
type AccessTicket struct {
	Hash       string
	TenantID   uuid.UUID
	WorkloadID uuid.UUID
	Subject    string    // who opened it, for the operator's log
	UserID     uuid.UUID // the account that opened it (ADR-0030); uuid.Nil without one (dev, OIDC)
	ExpiresAt  time.Time
	UsedAt     time.Time // zero until used
}

// NormalizeEmail trims and lowercases an email, and reports whether it looks like one: a local part,
// an @, and a domain, with no spaces or control characters, at most 254 bytes. Sign-in compares the
// normalized form.
func NormalizeEmail(email string) (string, bool) {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || !strings.Contains(domain, ".") || strings.Contains(domain, "@") || len(email) > 254 ||
		strings.IndexFunc(email, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", false
	}
	return email, true
}

// ValidTokenName is a short, printable label for an API token.
func ValidTokenName(name string) bool {
	return name != "" && len(name) <= 64 && strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

// Activity is one action someone took in a team through the API (ADR-0031), whether it succeeded
// or was refused. It holds only checked values: never a request body, a password, or a token.
type Activity struct {
	ID         int64
	TenantID   uuid.UUID
	At         time.Time
	RequestID  string    // finds the operator's log lines for the request, including its address
	Actor      string    // who: the account's email, or a dev or OIDC subject
	UserID     uuid.UUID // the account; uuid.Nil without one
	Credential string    // how: "browser session", `API token "laptop" (tsk_ab12)`, "dev header", …
	Action     string    // what, from a fixed vocabulary: "workload.create", "member.change", …
	Target     string    // which: a workload's ID, an email, a class, …
	Detail     string    // more, from checked values only
	Status     int       // the HTTP status it got
	ErrorCode  string    // why it was refused (a domain.Code); empty when it succeeded
}

// ActivityFilter selects a team's activity: At in [From, To) when set, one account's when UserID is
// set, older than Before (an ID) when set, and at most Limit entries (0: all), newest first.
type ActivityFilter struct {
	From, To time.Time
	UserID   uuid.UUID
	Before   int64
	Limit    int
}

// EndpointKeyPrefix starts every endpoint key, so a key is told apart from an API token at a glance.
const EndpointKeyPrefix = "tek_"

// MaxKeyRequestsPerMinute is the highest rate limit a key may have (ADR-0034): more than any one
// endpoint answers, so a bigger number would mean no limit.
const MaxKeyRequestsPerMinute = 100_000

// EndpointKey lets a client call one model endpoint's API, and nothing else in Einsora (ADR-0032). It
// acts for the account that made it, while that account is active and may see the endpoint. Only its
// hash is stored; the key is shown once, when it's made.
type EndpointKey struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	WorkloadID uuid.UUID
	CreatedBy  uuid.UUID
	Name       string
	Prefix     string // the first characters, so it can be recognized in a list
	TokenHash  string
	CreatedAt  time.Time
	ExpiresAt  time.Time // zero for a key that doesn't expire
	LastUsedAt time.Time // zero until first used
	RevokedAt  time.Time // zero while it's valid
	// RequestsPerMinute is the most requests a minute the gateway forwards with the key, in bursts of
	// up to that many (ADR-0034); 0 for no limit.
	RequestsPerMinute int
}

// Usable reports whether the key may still be used at time now.
func (k EndpointKey) Usable(now time.Time) bool {
	return k.RevokedAt.IsZero() && (k.ExpiresAt.IsZero() || now.Before(k.ExpiresAt))
}
