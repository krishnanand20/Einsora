package sqlitestore

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

const enrollmentCols = `id, tenant_id, machine_id, name, region, token_hash, created_at, expires_at, used_at, revoked_at, public_key_hash, expected_fingerprint` //nolint:gosec // column names
const enrollmentSelect = `id, tenant_id, machine_id, name, region, token_hash, created_at, expires_at, COALESCE(used_at, ''), COALESCE(revoked_at, ''), public_key_hash, expected_fingerprint`
const certificateCols = `machine_id, tenant_id, fingerprint, certificate, not_before, not_after, revoked_at, previous_fingerprint`
const certificateSelect = `machine_id, tenant_id, fingerprint, certificate, not_before, not_after, COALESCE(revoked_at, ''), previous_fingerprint`

func scanEnrollment(row scanner) (domain.AgentEnrollment, error) {
	var e domain.AgentEnrollment
	err := row.Scan(&e.ID, &e.TenantID, &e.MachineID, &e.Name, &e.Region, &e.TokenHash, timeCol{&e.CreatedAt}, timeCol{&e.ExpiresAt}, optionalTimeCol{&e.UsedAt}, optionalTimeCol{&e.RevokedAt}, &e.PublicKeyHash, &e.ExpectedFingerprint)
	return e, err
}
func scanCertificate(row scanner) (domain.AgentCertificate, error) {
	var c domain.AgentCertificate
	err := row.Scan(&c.MachineID, &c.TenantID, &c.Fingerprint, &c.Certificate, timeCol{&c.NotBefore}, timeCol{&c.NotAfter}, optionalTimeCol{&c.RevokedAt}, &c.PreviousFingerprint)
	return c, err
}
func (q *queries) CreateAgentEnrollment(ctx context.Context, e domain.AgentEnrollment) error {
	if !e.Region.Valid() {
		return store.InvalidRegion("enrollment", e.Region)
	}
	_, err := q.db.ExecContext(ctx, `INSERT INTO agent_enrollments (`+enrollmentCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.TenantID, e.MachineID, e.Name, e.Region, e.TokenHash, ts(e.CreatedAt), ts(e.ExpiresAt), nullTS(e.UsedAt), nullTS(e.RevokedAt), e.PublicKeyHash, e.ExpectedFingerprint)
	return mapErr(err, "enrollment")
}
func (q *queries) ListAgentEnrollments(ctx context.Context, tenantID uuid.UUID) ([]domain.AgentEnrollment, error) {
	return collect(ctx, q, scanEnrollment, `SELECT `+enrollmentSelect+` FROM agent_enrollments WHERE tenant_id = ? ORDER BY created_at, id`, tenantID)
}
func (q *queries) AgentEnrollmentByHash(ctx context.Context, hash string) (domain.AgentEnrollment, error) {
	e, err := scanEnrollment(q.db.QueryRowContext(ctx, `SELECT `+enrollmentSelect+` FROM agent_enrollments WHERE token_hash = ?`, hash))
	return e, mapErr(err, "enrollment")
}
func (q *queries) UseAgentEnrollment(ctx context.Context, tenantID, id uuid.UUID, keyHash string, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE agent_enrollments SET used_at = ?, public_key_hash = ? WHERE tenant_id = ? AND id = ? AND used_at IS NULL AND revoked_at IS NULL AND expires_at > ?`, ts(at), keyHash, tenantID, id, ts(at))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.NotFound("enrollment")
	}
	return nil
}
func (q *queries) RevokeAgentEnrollment(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE agent_enrollments SET revoked_at = COALESCE(revoked_at, ?) WHERE tenant_id = ? AND id = ?`, ts(at), tenantID, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.NotFound("enrollment")
	}
	return nil
}
func (q *queries) CreateAgentCertificate(ctx context.Context, c domain.AgentCertificate) error {
	if _, err := q.GetMachine(ctx, c.TenantID, c.MachineID); err != nil {
		return err
	}
	_, err := q.db.ExecContext(ctx, `INSERT INTO agent_certificates (`+certificateCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, c.MachineID, c.TenantID, c.Fingerprint, c.Certificate, ts(c.NotBefore), ts(c.NotAfter), nullTS(c.RevokedAt), c.PreviousFingerprint)
	return mapErr(err, "agent certificate")
}
func (q *queries) AgentCertificate(ctx context.Context, tenantID, machineID uuid.UUID) (domain.AgentCertificate, error) {
	c, err := scanCertificate(q.db.QueryRowContext(ctx, `SELECT `+certificateSelect+` FROM agent_certificates WHERE tenant_id = ? AND machine_id = ?`, tenantID, machineID))
	return c, mapErr(err, "agent certificate")
}
func (q *queries) AgentCertificateByFingerprint(ctx context.Context, fingerprint string) (domain.AgentCertificate, error) {
	c, err := scanCertificate(q.db.QueryRowContext(ctx, `SELECT `+certificateSelect+` FROM agent_certificates WHERE fingerprint = ?`, fingerprint))
	return c, mapErr(err, "agent certificate")
}
func (q *queries) RevokeAgentCertificate(ctx context.Context, tenantID, machineID uuid.UUID, at time.Time) error {
	res, err := q.db.ExecContext(ctx, `UPDATE agent_certificates SET revoked_at = COALESCE(revoked_at, ?) WHERE tenant_id = ? AND machine_id = ?`, ts(at), tenantID, machineID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.NotFound("agent certificate")
	}
	_, err = q.db.ExecContext(ctx, `UPDATE agent_enrollments SET revoked_at = COALESCE(revoked_at, ?) WHERE tenant_id = ? AND machine_id = ?`, ts(at), tenantID, machineID)
	return err
}

func (q *queries) ReplaceAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error {
	res, err := q.db.ExecContext(ctx, `UPDATE agent_certificates SET fingerprint = ?, certificate = ?, not_before = ?, not_after = ?, revoked_at = NULL, previous_fingerprint = '' WHERE tenant_id = ? AND machine_id = ? AND fingerprint = ?`, c.Fingerprint, c.Certificate, ts(c.NotBefore), ts(c.NotAfter), c.TenantID, c.MachineID, expectedFingerprint)
	if err != nil {
		return mapErr(err, "agent certificate")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.NotFound("agent certificate")
	}
	return nil
}

func (q *queries) RenewAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error {
	res, err := q.db.ExecContext(ctx, `UPDATE agent_certificates SET fingerprint = ?, certificate = ?, not_before = ?, not_after = ?, previous_fingerprint = ?
		WHERE tenant_id = ? AND machine_id = ? AND fingerprint = ? AND revoked_at IS NULL`,
		c.Fingerprint, c.Certificate, ts(c.NotBefore), ts(c.NotAfter), expectedFingerprint, c.TenantID, c.MachineID, expectedFingerprint)
	if err != nil {
		return mapErr(err, "agent certificate")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.NotFound("agent certificate")
	}
	return nil
}
