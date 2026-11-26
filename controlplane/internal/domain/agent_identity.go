package domain

import (
	"time"

	"github.com/google/uuid"
)

// AgentEnrollment fixes policy before a machine joins. Only TokenHash is persisted.
// A used token may recover the same public certificate for the same key until expiry.
type AgentEnrollment struct {
	ID, TenantID, MachineID                 uuid.UUID
	Name                                    string
	Region                                  Region
	TokenHash                               string
	CreatedAt, ExpiresAt, UsedAt, RevokedAt time.Time
	PublicKeyHash                           string
	ExpectedFingerprint                     string // empty for first enrollment; CAS for renewal
}

// AgentCertificate contains public material only. Its private key stays on the machine.
type AgentCertificate struct {
	MachineID, TenantID            uuid.UUID
	Fingerprint                    string
	Certificate                    []byte
	NotBefore, NotAfter, RevokedAt time.Time
	// PreviousFingerprint is the certificate a machine's own renewal replaced; a token renewal
	// clears it. It authorizes only fetching this certificate again, for a renewal whose answer
	// was lost (ADR-0028).
	PreviousFingerprint string
}

func (c AgentCertificate) ValidAt(now time.Time) bool {
	return c.RevokedAt.IsZero() && !now.Before(c.NotBefore) && now.Before(c.NotAfter)
}
