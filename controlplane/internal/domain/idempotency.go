package domain

import (
	"time"

	"github.com/google/uuid"
)

// IdempotencyRecord is a request sent with an Idempotency-Key (ADR-0037), kept for a day, so a
// request that's sent again gets the same answer instead of running twice. A key belongs to the
// tenant and the person who sent it, and is never shared. Status is 0 while the request runs.
type IdempotencyRecord struct {
	TenantID    uuid.UUID
	Subject     string
	Key         string
	RequestHash string // what was asked: the same key on a different request is refused
	Status      int
	Body        []byte // the answer, which never holds a secret: only routes whose answers hold none take keys
	CreatedAt   time.Time
}

// Pending reports whether the request the key was claimed for hasn't answered yet.
func (r IdempotencyRecord) Pending() bool { return r.Status == 0 }
