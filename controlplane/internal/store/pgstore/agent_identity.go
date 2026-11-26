package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

const enrollmentCols = `id, tenant_id, machine_id, name, region, token_hash, created_at, expires_at, used_at, revoked_at, public_key_hash, expected_fingerprint` //nolint:gosec // column names
const enrollmentSelect = enrollmentCols
const certificateCols = `machine_id, tenant_id, fingerprint, certificate, not_before, not_after, revoked_at, previous_fingerprint`
const certificateSelect = certificateCols

func scanEnrollment(row pgx.Row) (domain.AgentEnrollment, error) {
	var e domain.AgentEnrollment
	var used, revoked *time.Time
	err := row.Scan(&e.ID, &e.TenantID, &e.MachineID, &e.Name, &e.Region, &e.TokenHash, &e.CreatedAt, &e.ExpiresAt, &used, &revoked, &e.PublicKeyHash, &e.ExpectedFingerprint)
	e.UsedAt, e.RevokedAt = optionalTime(used), optionalTime(revoked)
	return e, err
}
func scanCertificate(row pgx.Row) (domain.AgentCertificate, error) {
	var c domain.AgentCertificate
	var revoked *time.Time
	err := row.Scan(&c.MachineID, &c.TenantID, &c.Fingerprint, &c.Certificate, &c.NotBefore, &c.NotAfter, &revoked, &c.PreviousFingerprint)
	c.RevokedAt = optionalTime(revoked)
	return c, err
}
func (q *queries) CreateAgentEnrollment(ctx context.Context, e domain.AgentEnrollment) error {
	if !e.Region.Valid() {
		return store.InvalidRegion("enrollment", e.Region)
	}
	if err := q.lockAgentIdentity(ctx, e.MachineID); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `INSERT INTO agent_enrollments (`+enrollmentCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		e.ID, e.TenantID, e.MachineID, e.Name, e.Region, e.TokenHash, e.CreatedAt, e.ExpiresAt, nullTime(e.UsedAt), nullTime(e.RevokedAt), e.PublicKeyHash, e.ExpectedFingerprint)
	return mapErr(err, "enrollment")
}
func (q *queries) ListAgentEnrollments(ctx context.Context, tenantID uuid.UUID) ([]domain.AgentEnrollment, error) {
	rows, err := q.db.Query(ctx, `SELECT `+enrollmentSelect+` FROM agent_enrollments WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.AgentEnrollment, error) { return scanEnrollment(r) })
}
func (q *queries) AgentEnrollmentByHash(ctx context.Context, hash string) (domain.AgentEnrollment, error) {
	// All identity mutations take the machine lock before enrollment/certificate row locks.
	// The machine ID in an enrollment is immutable. Re-read after waiting for the lock.
	if _, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('einsora-agent:' || machine_id::text, 0)) FROM agent_enrollments WHERE token_hash = $1`, hash); err != nil {
		return domain.AgentEnrollment{}, err
	}
	e, err := scanEnrollment(q.db.QueryRow(ctx, `SELECT `+enrollmentSelect+` FROM agent_enrollments WHERE token_hash = $1 FOR UPDATE`, hash))
	return e, mapErr(err, "enrollment")
}
func (q *queries) UseAgentEnrollment(ctx context.Context, tenantID, id uuid.UUID, keyHash string, at time.Time) error {
	res, err := q.db.Exec(ctx, `UPDATE agent_enrollments SET used_at = $1, public_key_hash = $2 WHERE tenant_id = $3 AND id = $4 AND used_at IS NULL AND revoked_at IS NULL AND expires_at > $5`, at, keyHash, tenantID, id, at)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return store.NotFound("enrollment")
	}
	return nil
}
func (q *queries) RevokeAgentEnrollment(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error {
	res, err := q.db.Exec(ctx, `UPDATE agent_enrollments SET revoked_at = COALESCE(revoked_at, $1) WHERE tenant_id = $2 AND id = $3`, at, tenantID, id)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return store.NotFound("enrollment")
	}
	return nil
}
func (q *queries) CreateAgentCertificate(ctx context.Context, c domain.AgentCertificate) error {
	if _, err := q.GetMachine(ctx, c.TenantID, c.MachineID); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `INSERT INTO agent_certificates (`+certificateCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, c.MachineID, c.TenantID, c.Fingerprint, c.Certificate, c.NotBefore, c.NotAfter, nullTime(c.RevokedAt), c.PreviousFingerprint)
	return mapErr(err, "agent certificate")
}
func (q *queries) AgentCertificate(ctx context.Context, tenantID, machineID uuid.UUID) (domain.AgentCertificate, error) {
	c, err := scanCertificate(q.db.QueryRow(ctx, `SELECT `+certificateSelect+` FROM agent_certificates WHERE tenant_id = $1 AND machine_id = $2`, tenantID, machineID))
	return c, mapErr(err, "agent certificate")
}
func (q *queries) AgentCertificateByFingerprint(ctx context.Context, fingerprint string) (domain.AgentCertificate, error) {
	c, err := scanCertificate(q.db.QueryRow(ctx, `SELECT `+certificateSelect+` FROM agent_certificates WHERE fingerprint = $1`, fingerprint))
	return c, mapErr(err, "agent certificate")
}
func (q *queries) RevokeAgentCertificate(ctx context.Context, tenantID, machineID uuid.UUID, at time.Time) error {
	if err := q.lockAgentIdentity(ctx, machineID); err != nil {
		return err
	}
	res, err := q.db.Exec(ctx, `UPDATE agent_certificates SET revoked_at = COALESCE(revoked_at, $1) WHERE tenant_id = $2 AND machine_id = $3`, at, tenantID, machineID)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return store.NotFound("agent certificate")
	}
	_, err = q.db.Exec(ctx, `UPDATE agent_enrollments SET revoked_at = COALESCE(revoked_at, $1) WHERE tenant_id = $2 AND machine_id = $3`, at, tenantID, machineID)
	return err
}

func (q *queries) lockAgentIdentity(ctx context.Context, machineID uuid.UUID) error {
	_, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('einsora-agent:' || $1::text, 0))`, machineID.String())
	return err
}

func (q *queries) ReplaceAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error {
	res, err := q.db.Exec(ctx, `UPDATE agent_certificates SET fingerprint = $1, certificate = $2, not_before = $3, not_after = $4, revoked_at = NULL, previous_fingerprint = '' WHERE tenant_id = $5 AND machine_id = $6 AND fingerprint = $7`, c.Fingerprint, c.Certificate, c.NotBefore, c.NotAfter, c.TenantID, c.MachineID, expectedFingerprint)
	if err != nil {
		return mapErr(err, "agent certificate")
	}
	n := res.RowsAffected()
	if n == 0 {
		return store.NotFound("agent certificate")
	}
	return nil
}

func (q *queries) RenewAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error {
	if err := q.lockAgentIdentity(ctx, c.MachineID); err != nil {
		return err
	}
	res, err := q.db.Exec(ctx, `UPDATE agent_certificates SET fingerprint = $1, certificate = $2, not_before = $3, not_after = $4, previous_fingerprint = $7
		WHERE tenant_id = $5 AND machine_id = $6 AND fingerprint = $7 AND revoked_at IS NULL`,
		c.Fingerprint, c.Certificate, c.NotBefore, c.NotAfter, c.TenantID, c.MachineID, expectedFingerprint)
	if err != nil {
		return mapErr(err, "agent certificate")
	}
	if res.RowsAffected() == 0 {
		return store.NotFound("agent certificate")
	}
	return nil
}
