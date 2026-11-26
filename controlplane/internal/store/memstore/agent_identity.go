package memstore

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

func (q *queries) CreateAgentEnrollment(_ context.Context, e domain.AgentEnrollment) error {
	if _, ok := q.d.tenants[e.TenantID]; !ok {
		return store.NotFound("tenant")
	}
	if !e.Region.Valid() {
		return store.InvalidRegion("enrollment", e.Region)
	}
	for _, old := range q.d.enrollments {
		if old.ID == e.ID || old.TokenHash == e.TokenHash {
			return domain.Errorf(domain.CodeConflict, "enrollment already exists")
		}
	}
	q.d.enrollments[e.ID] = e
	return nil
}

func (q *queries) ListAgentEnrollments(_ context.Context, tenantID uuid.UUID) ([]domain.AgentEnrollment, error) {
	out := []domain.AgentEnrollment{}
	for _, e := range q.d.enrollments {
		if e.TenantID == tenantID {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b domain.AgentEnrollment) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID.String(), b.ID.String())
	})
	return out, nil
}

func (q *queries) AgentEnrollmentByHash(_ context.Context, hash string) (domain.AgentEnrollment, error) {
	for _, e := range q.d.enrollments {
		if e.TokenHash == hash {
			return e, nil
		}
	}
	return domain.AgentEnrollment{}, store.NotFound("enrollment")
}

func (q *queries) UseAgentEnrollment(_ context.Context, tenantID, id uuid.UUID, keyHash string, at time.Time) error {
	e, ok := q.d.enrollments[id]
	if !ok || e.TenantID != tenantID || !e.UsedAt.IsZero() || !e.RevokedAt.IsZero() || !at.Before(e.ExpiresAt) {
		return store.NotFound("enrollment")
	}
	e.UsedAt, e.PublicKeyHash = at, keyHash
	q.d.enrollments[id] = e
	return nil
}

func (q *queries) RevokeAgentEnrollment(_ context.Context, tenantID, id uuid.UUID, at time.Time) error {
	e, ok := q.d.enrollments[id]
	if !ok || e.TenantID != tenantID {
		return store.NotFound("enrollment")
	}
	if e.RevokedAt.IsZero() {
		e.RevokedAt = at
		q.d.enrollments[id] = e
	}
	return nil
}

func (q *queries) CreateAgentCertificate(_ context.Context, c domain.AgentCertificate) error {
	m, ok := q.d.machines[c.MachineID]
	if !ok || m.TenantID != c.TenantID {
		return store.NotFound("machine")
	}
	for _, old := range q.d.certificates {
		if old.MachineID == c.MachineID || old.Fingerprint == c.Fingerprint {
			return domain.Errorf(domain.CodeConflict, "agent certificate already exists")
		}
	}
	c.Certificate = slices.Clone(c.Certificate)
	q.d.certificates[c.MachineID] = c
	return nil
}

func (q *queries) AgentCertificate(_ context.Context, tenantID, machineID uuid.UUID) (domain.AgentCertificate, error) {
	c, ok := q.d.certificates[machineID]
	if !ok || c.TenantID != tenantID {
		return domain.AgentCertificate{}, store.NotFound("agent certificate")
	}
	c.Certificate = slices.Clone(c.Certificate)
	return c, nil
}

func (q *queries) AgentCertificateByFingerprint(ctx context.Context, fingerprint string) (domain.AgentCertificate, error) {
	for _, c := range q.d.certificates {
		if c.Fingerprint == fingerprint {
			return q.AgentCertificate(ctx, c.TenantID, c.MachineID)
		}
	}
	return domain.AgentCertificate{}, store.NotFound("agent certificate")
}

func (q *queries) RevokeAgentCertificate(_ context.Context, tenantID, machineID uuid.UUID, at time.Time) error {
	c, ok := q.d.certificates[machineID]
	if !ok || c.TenantID != tenantID {
		return store.NotFound("agent certificate")
	}
	if c.RevokedAt.IsZero() {
		c.RevokedAt = at
		q.d.certificates[machineID] = c
	}
	for id, e := range q.d.enrollments {
		if e.TenantID == tenantID && e.MachineID == machineID && e.RevokedAt.IsZero() {
			e.RevokedAt = at
			q.d.enrollments[id] = e
		}
	}
	return nil
}

func (q *queries) ReplaceAgentCertificate(_ context.Context, c domain.AgentCertificate, expectedFingerprint string) error {
	old, ok := q.d.certificates[c.MachineID]
	if !ok || old.TenantID != c.TenantID || old.Fingerprint != expectedFingerprint {
		return store.NotFound("agent certificate")
	}
	for id, existing := range q.d.certificates {
		if id != c.MachineID && existing.Fingerprint == c.Fingerprint {
			return domain.Errorf(domain.CodeConflict, "agent certificate already exists")
		}
	}
	c.Certificate = slices.Clone(c.Certificate)
	c.PreviousFingerprint, c.RevokedAt = "", time.Time{}
	q.d.certificates[c.MachineID] = c
	return nil
}

func (q *queries) RenewAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error {
	if old, ok := q.d.certificates[c.MachineID]; !ok || !old.RevokedAt.IsZero() {
		return store.NotFound("agent certificate")
	}
	if err := q.ReplaceAgentCertificate(ctx, c, expectedFingerprint); err != nil {
		return err
	}
	renewed := q.d.certificates[c.MachineID]
	renewed.PreviousFingerprint = expectedFingerprint
	q.d.certificates[c.MachineID] = renewed
	return nil
}
