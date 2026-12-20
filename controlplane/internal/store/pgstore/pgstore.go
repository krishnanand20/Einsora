// Package pgstore is the Postgres Store used outside local dev.
package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver, used only by goose
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/migrations"
)

type Store struct{ pool *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{pool: pool}, nil
}

func (s *Store) InTx(ctx context.Context, fn func(store.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return fn(&queries{db: tx}) })
}

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }
func (s *Store) Close()                         { s.pool.Close() }

// Migrate applies pending migrations and returns how many ran. It holds a Postgres advisory lock
// while it does, so processes that start together migrate one at a time. With refuseNewer, it first
// refuses a database a newer einsora has migrated (*store.NewerSchemaError), as einsora up and setup
// do (ADR-0043); the Datacenter's migrate job leaves that to its rollout.
func Migrate(ctx context.Context, url string, refuseNewer bool) (applied int, err error) {
	db, err := sql.Open("pgx", url)
	if err != nil {
		return 0, err
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close migration connection: %w", cerr)
		}
	}()
	// Tried every second, for up to 5 minutes: another process's migration is usually moments away.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 300))
	if err != nil {
		return 0, err
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Postgres, goose.WithSessionLocker(locker))
	if err != nil {
		return 0, fmt.Errorf("load migrations: %w", err)
	}
	if refuseNewer {
		at, err := p.GetDBVersion(ctx)
		if err != nil {
			return 0, fmt.Errorf("read the schema version: %w", err)
		}
		sources := p.ListSources()
		if err := store.CheckSchema(at, sources[len(sources)-1].Version); err != nil {
			return 0, err
		}
	}
	results, err := p.Up(ctx)
	return len(results), err
}

type dbtx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type queries struct{ db dbtx }

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func mapErr(err error, what string) error {
	switch {
	case errors.Is(err, pgx.ErrNoRows), pgCode(err) == "23503": // foreign_key_violation
		return store.NotFound(what)
	case pgCode(err) == "23505": // unique_violation
		return domain.Errorf(domain.CodeConflict, "%s already exists", what)
	}
	return err
}

// ---- tenants and quotas

const tenantCols = `id, slug, name, tier, created_at`

func scanTenant(row pgx.Row) (domain.Tenant, error) {
	var t domain.Tenant
	var tier string
	err := row.Scan(&t.ID, &t.Slug, &t.Name, &tier, &t.CreatedAt)
	t.Tier = domain.IsolationTier(tier)
	return t, err
}

func (q *queries) CreateTenant(ctx context.Context, t domain.Tenant) error {
	_, err := q.db.Exec(ctx, `INSERT INTO tenants (`+tenantCols+`) VALUES ($1, $2, $3, $4, $5)`,
		t.ID, t.Slug, t.Name, string(t.Tier), t.CreatedAt)
	return mapErr(err, "tenant")
}

func (q *queries) TenantBySlug(ctx context.Context, slug string) (domain.Tenant, error) {
	t, err := scanTenant(q.db.QueryRow(ctx, `SELECT `+tenantCols+` FROM tenants WHERE slug = $1`, slug))
	return t, mapErr(err, "tenant")
}

func (q *queries) TenantByID(ctx context.Context, id uuid.UUID) (domain.Tenant, error) {
	t, err := scanTenant(q.db.QueryRow(ctx, `SELECT `+tenantCols+` FROM tenants WHERE id = $1`, id))
	return t, mapErr(err, "tenant")
}

func (q *queries) SetQuota(ctx context.Context, quota domain.Quota) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO quotas (tenant_id, gpu_class, max_gpus, max_gpus_per_person) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, gpu_class) DO UPDATE SET max_gpus = EXCLUDED.max_gpus, max_gpus_per_person = EXCLUDED.max_gpus_per_person`,
		quota.TenantID, quota.GPUClass, quota.MaxGPUs, quota.MaxPerPerson)
	return mapErr(err, "tenant")
}

func (q *queries) AddQuota(ctx context.Context, quota domain.Quota) (bool, error) {
	tag, err := q.db.Exec(ctx, `
		INSERT INTO quotas (tenant_id, gpu_class, max_gpus, max_gpus_per_person) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, gpu_class) DO NOTHING`,
		quota.TenantID, quota.GPUClass, quota.MaxGPUs, quota.MaxPerPerson)
	if err != nil {
		return false, mapErr(err, "tenant")
	}
	return tag.RowsAffected() == 1, nil
}

func (q *queries) Quotas(ctx context.Context, tenantID uuid.UUID) ([]domain.Quota, error) {
	rows, err := q.db.Query(ctx,
		`SELECT `+quotaCols+` FROM quotas WHERE tenant_id = $1 ORDER BY gpu_class`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Quota, error) { return scanQuota(r) })
}

const quotaCols = `tenant_id, gpu_class, max_gpus, max_gpus_per_person`

func scanQuota(r pgx.Row) (domain.Quota, error) {
	var x domain.Quota
	err := r.Scan(&x.TenantID, &x.GPUClass, &x.MaxGPUs, &x.MaxPerPerson)
	return x, err
}

func (q *queries) LockQuota(ctx context.Context, tenantID uuid.UUID, gpuClass string) (domain.Quota, error) {
	x, err := scanQuota(q.db.QueryRow(ctx,
		`SELECT `+quotaCols+` FROM quotas WHERE tenant_id = $1 AND gpu_class = $2 FOR UPDATE`, tenantID, gpuClass))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Quota{TenantID: tenantID, GPUClass: gpuClass}, nil
	}
	return x, err
}

func (q *queries) GPUsHeld(ctx context.Context, tenantID uuid.UUID, gpuClass string) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(gpu_count), 0) FROM workloads
		WHERE tenant_id = $1 AND state = ANY($3)
		  AND (CASE WHEN state = ANY($4) THEN COALESCE(placed_class, gpu_class) ELSE gpu_class END) = $2`,
		tenantID, gpuClass, store.StatesAsStrings(domain.StatesWhere(domain.State.HoldsQuota)),
		store.StatesAsStrings(domain.StatesWhere(domain.State.HoldsCapacity))).Scan(&n)
	return n, err
}

// nullID stores uuid.Nil as NULL, for optional references such as a workload's machine.
func nullID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// nilUUID reads a NULL reference back as uuid.Nil.
const nilUUID = `'00000000-0000-0000-0000-000000000000'`

// ---- local accounts

// nullTime stores a zero time as NULL; optionalTime reads NULL back as zero.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func optionalTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

const userCols = `id, tenant_id, email, password_hash, created_at, disabled_at, role`

func scanUser(row pgx.Row) (domain.User, error) {
	var u domain.User
	var disabled *time.Time
	var role string
	err := row.Scan(&u.ID, &u.TenantID, &u.Email, &u.PasswordHash, &u.CreatedAt, &disabled, &role)
	u.DisabledAt, u.Role = optionalTime(disabled), domain.Role(role)
	return u, err
}

func (q *queries) LockUsers(ctx context.Context) error {
	_, err := q.db.Exec(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

func (q *queries) LockUser(ctx context.Context, id uuid.UUID) error {
	var one int
	err := q.db.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&one)
	return mapErr(err, "user")
}

func (q *queries) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

func (q *queries) CreateUser(ctx context.Context, u domain.User) error {
	_, err := q.db.Exec(ctx, `INSERT INTO users (`+userCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		u.ID, u.TenantID, u.Email, u.PasswordHash, u.CreatedAt, nullTime(u.DisabledAt), string(store.RoleOrMember(u.Role)))
	return mapErr(err, "user")
}

func (q *queries) UserByEmail(ctx context.Context, email string) (domain.User, error) {
	u, err := scanUser(q.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE email = $1`, email))
	return u, mapErr(err, "user")
}

func (q *queries) UserByID(ctx context.Context, id uuid.UUID) (domain.User, error) {
	u, err := scanUser(q.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1`, id))
	return u, mapErr(err, "user")
}

func (q *queries) SetPasswordHash(ctx context.Context, userID uuid.UUID, hash string) error {
	tag, err := q.db.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, userID, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound("user")
	}
	return nil
}

func (q *queries) CreateSession(ctx context.Context, s domain.Session) error {
	_, err := q.db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES ($1, $2, $3, $4)`,
		s.TokenHash, s.UserID, s.CreatedAt, s.ExpiresAt)
	return mapErr(err, "session")
}

func (q *queries) SessionByTokenHash(ctx context.Context, hash string) (domain.Session, error) {
	var s domain.Session
	err := q.db.QueryRow(ctx, `SELECT token_hash, user_id, created_at, expires_at FROM sessions WHERE token_hash = $1`, hash).
		Scan(&s.TokenHash, &s.UserID, &s.CreatedAt, &s.ExpiresAt)
	return s, mapErr(err, "session")
}

func (q *queries) DeleteSession(ctx context.Context, hash string) error {
	_, err := q.db.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, hash)
	return err
}

func (q *queries) DeleteOtherSessions(ctx context.Context, userID uuid.UUID, keepHash string) error {
	_, err := q.db.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND token_hash <> $2`, userID, keepHash)
	return err
}

func (q *queries) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	_, err := q.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, now)
	return err
}

const tokenCols = `id, user_id, name, prefix, token_hash, created_at, expires_at, last_used_at, revoked_at` //nolint:gosec // column names, not a credential

func scanToken(row pgx.Row) (domain.APIToken, error) {
	var t domain.APIToken
	var expires, lastUsed, revoked *time.Time
	err := row.Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.TokenHash, &t.CreatedAt, &expires, &lastUsed, &revoked)
	t.ExpiresAt, t.LastUsedAt, t.RevokedAt = optionalTime(expires), optionalTime(lastUsed), optionalTime(revoked)
	return t, err
}

func (q *queries) CreateAPIToken(ctx context.Context, t domain.APIToken) error {
	_, err := q.db.Exec(ctx, `INSERT INTO api_tokens (`+tokenCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		t.ID, t.UserID, t.Name, t.Prefix, t.TokenHash, t.CreatedAt, nullTime(t.ExpiresAt), nullTime(t.LastUsedAt), nullTime(t.RevokedAt))
	return mapErr(err, "token")
}

func (q *queries) APITokenByHash(ctx context.Context, hash string) (domain.APIToken, error) {
	t, err := scanToken(q.db.QueryRow(ctx, `SELECT `+tokenCols+` FROM api_tokens WHERE token_hash = $1`, hash))
	return t, mapErr(err, "token")
}

func (q *queries) TouchAPIToken(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := q.db.Exec(ctx, `UPDATE api_tokens SET last_used_at = $2 WHERE id = $1`, id, at)
	return err
}

func (q *queries) ListAPITokens(ctx context.Context, userID uuid.UUID) ([]domain.APIToken, error) {
	rows, err := q.db.Query(ctx, `SELECT `+tokenCols+` FROM api_tokens WHERE user_id = $1 ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.APIToken, error) { return scanToken(r) })
}

func (q *queries) RevokeAPIToken(ctx context.Context, userID, id uuid.UUID, at time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, $3) WHERE id = $1 AND user_id = $2`, id, userID, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound("token")
	}
	return nil
}

// ---- machines

const machineCols = `id, tenant_id, name, region, os, arch, cpus, memory_mib, accelerators, sharing, last_seen_at, created_at`

func scanMachine(row pgx.Row) (domain.Machine, error) {
	var m domain.Machine
	var region, sharing string
	var lastSeen *time.Time
	err := row.Scan(&m.ID, &m.TenantID, &m.Name, &region, &m.OS, &m.Arch, &m.CPUs, &m.MemoryMiB, &m.Accelerators, &sharing, &lastSeen, &m.CreatedAt)
	m.Region, m.Sharing = domain.Region(region), domain.SharingLevel(sharing)
	if lastSeen != nil {
		m.LastSeenAt = *lastSeen
	}
	return m, err
}

func (q *queries) CreateMachine(ctx context.Context, m domain.Machine) error {
	accelerators := m.Accelerators
	if accelerators == nil {
		accelerators = []domain.Accelerator{}
	}
	var lastSeen any
	if !m.LastSeenAt.IsZero() {
		lastSeen = m.LastSeenAt
	}
	_, err := q.db.Exec(ctx, `INSERT INTO machines (`+machineCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		m.ID, m.TenantID, m.Name, string(m.Region), m.OS, m.Arch, m.CPUs, m.MemoryMiB, accelerators, string(m.Sharing), lastSeen, m.CreatedAt)
	return mapErr(err, "machine")
}

func (q *queries) MachinesInRegion(ctx context.Context, region domain.Region) ([]domain.Machine, error) {
	rows, err := q.db.Query(ctx, `SELECT `+machineCols+` FROM machines WHERE region = $1 ORDER BY name, id`, string(region))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Machine, error) { return scanMachine(r) })
}

func (q *queries) TakeLease(ctx context.Context, name, holder string, now time.Time, ttl time.Duration) (bool, error) {
	var got string
	err := q.db.QueryRow(ctx, `INSERT INTO leases (name, holder, expires_at) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, expires_at = EXCLUDED.expires_at
		WHERE leases.holder = EXCLUDED.holder OR leases.expires_at <= $4
		RETURNING holder`, name, holder, now.Add(ttl), now).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (q *queries) CreateAccessTicket(ctx context.Context, t domain.AccessTicket) error {
	tag, err := q.db.Exec(ctx, `INSERT INTO access_tickets (ticket_hash, tenant_id, workload_id, subject, expires_at, user_id)
		SELECT $1, $2, $3, $4, $5, $6 WHERE EXISTS (SELECT 1 FROM workloads WHERE id = $3 AND tenant_id = $2)`,
		t.Hash, t.TenantID, t.WorkloadID, t.Subject, t.ExpiresAt, nullID(t.UserID))
	if err != nil {
		return mapErr(err, "access ticket")
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound("workload")
	}
	return nil
}

func (q *queries) UseAccessTicket(ctx context.Context, hash string, now time.Time) (domain.AccessTicket, error) {
	t := domain.AccessTicket{Hash: hash, UsedAt: now}
	err := q.db.QueryRow(ctx, `UPDATE access_tickets SET used_at = $2
		WHERE ticket_hash = $1 AND used_at IS NULL AND expires_at > $2
		RETURNING tenant_id, workload_id, subject, expires_at, COALESCE(user_id, `+nilUUID+`)`, hash, now).Scan(&t.TenantID, &t.WorkloadID, &t.Subject, &t.ExpiresAt, &t.UserID)
	return t, mapErr(err, "access ticket")
}

func (q *queries) GetIdempotencyKey(ctx context.Context, tenantID uuid.UUID, subject, key string) (domain.IdempotencyRecord, error) {
	r := domain.IdempotencyRecord{TenantID: tenantID, Subject: subject, Key: key}
	err := q.db.QueryRow(ctx, `SELECT request_hash, response_status, response_body, created_at FROM idempotency_keys
		WHERE tenant_id = $1 AND subject = $2 AND idempotency_key = $3`, tenantID, subject, key).
		Scan(&r.RequestHash, &r.Status, &r.Body, &r.CreatedAt)
	return r, mapErr(err, "idempotency key")
}

func (q *queries) InsertIdempotencyKey(ctx context.Context, r domain.IdempotencyRecord) error {
	body := r.Body
	if body == nil {
		body = []byte{} // NOT NULL
	}
	_, err := q.db.Exec(ctx, `INSERT INTO idempotency_keys
		(tenant_id, subject, idempotency_key, request_hash, response_status, response_body, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		r.TenantID, r.Subject, r.Key, r.RequestHash, r.Status, body, r.CreatedAt)
	return mapErr(err, "idempotency key")
}

func (q *queries) CompleteIdempotencyKey(ctx context.Context, tenantID uuid.UUID, subject, key string, createdAt time.Time, status int, body []byte) error {
	if body == nil {
		body = []byte{}
	}
	tag, err := q.db.Exec(ctx, `UPDATE idempotency_keys SET response_status = $4, response_body = $5
		WHERE tenant_id = $1 AND subject = $2 AND idempotency_key = $3 AND response_status = 0 AND created_at = $6`,
		tenantID, subject, key, status, body, createdAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound("idempotency key")
	}
	return nil
}

func (q *queries) DeleteIdempotencyKey(ctx context.Context, tenantID uuid.UUID, subject, key string, createdAt time.Time) error {
	_, err := q.db.Exec(ctx, `DELETE FROM idempotency_keys WHERE tenant_id = $1 AND subject = $2 AND idempotency_key = $3 AND created_at = $4`,
		tenantID, subject, key, createdAt)
	return err
}

func (q *queries) DeleteIdempotencyKeysBefore(ctx context.Context, before time.Time) (int, error) {
	tag, err := q.db.Exec(ctx, `DELETE FROM idempotency_keys WHERE created_at < $1`, before)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (q *queries) DeleteExpiredAccessTickets(ctx context.Context, now time.Time) error {
	_, err := q.db.Exec(ctx, `DELETE FROM access_tickets WHERE expires_at <= $1`, now)
	return err
}

func (q *queries) ReleaseLease(ctx context.Context, name, holder string) error {
	_, err := q.db.Exec(ctx, `DELETE FROM leases WHERE name = $1 AND holder = $2`, name, holder)
	return err
}

func (q *queries) MachineByID(ctx context.Context, id uuid.UUID) (domain.Machine, error) {
	m, err := scanMachine(q.db.QueryRow(ctx, `SELECT `+machineCols+` FROM machines WHERE id = $1`, id))
	return m, mapErr(err, "machine")
}

func (q *queries) UpdateMachineInventory(ctx context.Context, m domain.Machine) error {
	accelerators := m.Accelerators
	if accelerators == nil {
		accelerators = []domain.Accelerator{}
	}
	var lastSeen any
	if !m.LastSeenAt.IsZero() {
		lastSeen = m.LastSeenAt
	}
	tag, err := q.db.Exec(ctx, `UPDATE machines SET os = $2, arch = $3, cpus = $4, memory_mib = $5, accelerators = $6,
		last_seen_at = $7 WHERE id = $1`, m.ID, m.OS, m.Arch, m.CPUs, m.MemoryMiB, accelerators, lastSeen)
	if err != nil {
		return mapErr(err, "machine")
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound("machine")
	}
	return nil
}

func (q *queries) WorkloadsOnMachine(ctx context.Context, machineID uuid.UUID) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE machine_id = $1 AND state <> 'deleted' ORDER BY created_at, id`, machineID)
}

func (q *queries) GetMachine(ctx context.Context, tenantID, id uuid.UUID) (domain.Machine, error) {
	m, err := scanMachine(q.db.QueryRow(ctx, `SELECT `+machineCols+` FROM machines WHERE id = $1 AND tenant_id = $2`, id, tenantID))
	return m, mapErr(err, "machine")
}

func (q *queries) ListMachines(ctx context.Context, tenantID uuid.UUID) ([]domain.Machine, error) {
	rows, err := q.db.Query(ctx, `SELECT `+machineCols+` FROM machines WHERE tenant_id = $1 ORDER BY name`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Machine, error) { return scanMachine(r) })
}

// ---- workloads

const workloadCols = `id, tenant_id, name, kind, state, image_id, gpu_class, gpu_count, params, created_by, created_at, updated_at,
	region, machine_id, placed_class, driver, attempt, fallback, fallback_after_s, user_id, replica_of, replica, replaces, restarting,
	restarts, restart_at`

// workloadSelect reads workloadCols, with NULL placement read back as "not placed", and a NULL
// creator as none.
const workloadSelect = `id, tenant_id, name, kind, state, image_id, gpu_class, gpu_count, params, created_by, created_at, updated_at,
	region, COALESCE(machine_id, ` + nilUUID + `), COALESCE(placed_class, ''), COALESCE(driver, ''), attempt, fallback, fallback_after_s,
	COALESCE(user_id, ` + nilUUID + `), COALESCE(replica_of, ` + nilUUID + `), replica, COALESCE(replaces, ` + nilUUID + `), restarting,
	restarts, restart_at`

func scanWorkload(row pgx.Row) (domain.Workload, error) {
	var w domain.Workload
	var kind, state, region string
	var fallbackAfter int64
	var restartAt *time.Time
	err := row.Scan(&w.ID, &w.TenantID, &w.Name, &kind, &state, &w.ImageID, &w.GPUClass,
		&w.GPUCount, &w.Params, &w.CreatedBy, &w.CreatedAt, &w.UpdatedAt,
		&region, &w.MachineID, &w.PlacedClass, &w.Driver, &w.Attempt, &w.Fallback, &fallbackAfter, &w.UserID,
		&w.ReplicaOf, &w.Replica, &w.Replaces, &w.Restarting, &w.Restarts, &restartAt)
	w.Kind, w.State, w.Region = domain.WorkloadKind(kind), domain.State(state), domain.Region(region)
	w.FallbackAfter, w.RestartAt = time.Duration(fallbackAfter)*time.Second, optionalTime(restartAt)
	return w, err
}

func (q *queries) collectWorkloads(ctx context.Context, sql string, args ...any) ([]domain.Workload, error) {
	rows, err := q.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Workload, error) { return scanWorkload(r) })
}

func (q *queries) CreateWorkload(ctx context.Context, w domain.Workload) error {
	if !w.Region.Valid() {
		return store.InvalidRegion("workload", w.Region)
	}
	if w.IsReplica() {
		// Of an endpoint in its own team, which isn't a replica itself (ADR-0038): the foreign key
		// alone would take any workload's ID.
		var one int
		err := q.db.QueryRow(ctx, `SELECT 1 FROM workloads WHERE id = $1 AND tenant_id = $2 AND kind = $3 AND replica_of IS NULL`,
			w.ReplicaOf, w.TenantID, domain.KindEndpoint).Scan(&one)
		if err != nil {
			return mapErr(err, "endpoint")
		}
	}
	if w.TakingPlace() {
		// Another of the same endpoint's replicas, or the endpoint itself (ADR-0039).
		var one int
		err := q.db.QueryRow(ctx, `SELECT 1 FROM workloads WHERE id = $1 AND tenant_id = $2 AND (id = $3 OR replica_of = $3)`,
			w.Replaces, w.TenantID, w.ReplicaOf).Scan(&one)
		if err != nil {
			return mapErr(err, "replica")
		}
	}
	params, fallback := w.Params, w.Fallback
	if params == nil {
		params = map[string]string{}
	}
	if fallback == nil {
		fallback = []string{}
	}
	_, err := q.db.Exec(ctx, `INSERT INTO workloads (`+workloadCols+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, NULLIF($15, ''), NULLIF($16, ''), $17, $18, $19, $20, $21, $22, $23, $24, $25, $26)`,
		w.ID, w.TenantID, w.Name, string(w.Kind), string(w.State), w.ImageID, w.GPUClass,
		w.GPUCount, params, w.CreatedBy, w.CreatedAt, w.UpdatedAt,
		string(w.Region), nullID(w.MachineID), w.PlacedClass, w.Driver, w.Attempt, fallback, int64(w.FallbackAfter/time.Second),
		nullID(w.UserID), nullID(w.ReplicaOf), max(w.Replica, 1), nullID(w.Replaces), w.Restarting, w.Restarts, nullTime(w.RestartAt))
	return mapErr(err, "workload")
}

func (q *queries) ListReplicas(ctx context.Context, tenantID, endpointID uuid.UUID) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE tenant_id = $1 AND replica_of = $2 AND state <> 'deleted' ORDER BY replica`, tenantID, endpointID)
}

func (q *queries) GetWorkloadAndReplicas(ctx context.Context, tenantID, id uuid.UUID) (domain.Workload, []domain.Workload, error) {
	ws, err := q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads WHERE id = $1 AND tenant_id = $2 AND state <> 'deleted'
		UNION ALL SELECT `+workloadSelect+` FROM workloads WHERE replica_of = $1 AND tenant_id = $2 AND state <> 'deleted'
		ORDER BY replica`, id, tenantID)
	switch {
	case err != nil:
		return domain.Workload{}, nil, err
	case len(ws) == 0 || ws[0].ID != id:
		return domain.Workload{}, nil, store.NotFound("workload")
	}
	return ws[0], ws[1:], nil
}

func (q *queries) GetWorkload(ctx context.Context, tenantID, id uuid.UUID) (domain.Workload, error) {
	w, err := scanWorkload(q.db.QueryRow(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE id = $1 AND tenant_id = $2 AND state <> 'deleted'`, id, tenantID))
	return w, mapErr(err, "workload")
}

func (q *queries) GetWorkloadHistory(ctx context.Context, tenantID, id uuid.UUID) (domain.Workload, error) {
	w, err := scanWorkload(q.db.QueryRow(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE id = $1 AND tenant_id = $2`, id, tenantID))
	return w, mapErr(err, "workload")
}

func (q *queries) ListWorkloads(ctx context.Context, tenantID uuid.UUID) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE tenant_id = $1 AND state <> 'deleted' ORDER BY created_at, id`, tenantID)
}

func (q *queries) ListWorkloadHistory(ctx context.Context, tenantID uuid.UUID) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
}

func (q *queries) UpdateWorkloadState(ctx context.Context, id uuid.UUID, from, to domain.State, at time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE workloads SET state = $3, updated_at = $4,
		restart_at = CASE WHEN $3 = 'failed' THEN restart_at END WHERE id = $1 AND state = $2`,
		id, string(from), string(to), at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.StaleState(id, from)
	}
	return nil
}

func (q *queries) WorkloadsInStates(ctx context.Context, region domain.Region, states ...domain.State) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE region = $1 AND state = ANY($2) ORDER BY created_at, id`, string(region), store.StatesAsStrings(states))
}

func (q *queries) SetPlacement(ctx context.Context, id uuid.UUID, placedClass string, machineID uuid.UUID, driver string) error {
	var w domain.Workload
	var region string
	err := q.db.QueryRow(ctx, `SELECT id, tenant_id, region, gpu_class, fallback FROM workloads WHERE id = $1`, id).
		Scan(&w.ID, &w.TenantID, &region, &w.GPUClass, &w.Fallback)
	if err != nil {
		return mapErr(err, "workload")
	}
	w.Region = domain.Region(region)
	if err := w.CheckClass(placedClass); err != nil {
		return err
	}
	if machineID == uuid.Nil && driver != "" {
		return domain.ErrDriverWithoutMachine
	}
	if machineID != uuid.Nil {
		// Locked until the transaction ends, so its sharing level can't change between check and use.
		m, err := scanMachine(q.db.QueryRow(ctx, `SELECT `+machineCols+` FROM machines WHERE id = $1 FOR SHARE`, machineID))
		if err != nil {
			return mapErr(err, "machine")
		}
		if err := m.CheckPlacement(w, driver); err != nil {
			return err
		}
	}
	_, err = q.db.Exec(ctx, `UPDATE workloads SET placed_class = NULLIF($2, ''), machine_id = $3, driver = NULLIF($4, ''), attempt = attempt + 1 WHERE id = $1`,
		id, placedClass, nullID(machineID), driver)
	return mapErr(err, "machine")
}

func (q *queries) ClearReplaces(ctx context.Context, tenantID, id uuid.UUID) error {
	return q.updateWorkload(ctx, `UPDATE workloads SET replaces = NULL WHERE id = $1 AND tenant_id = $2`, id, tenantID)
}

func (q *queries) SetRestarting(ctx context.Context, tenantID, id uuid.UUID, state domain.State, restarting bool) error {
	err := q.updateWorkload(ctx, `UPDATE workloads SET restarting = $4 WHERE id = $1 AND tenant_id = $2 AND state = $3`,
		id, tenantID, string(state), restarting)
	return q.missed(ctx, err, tenantID, id, store.StaleState(id, state))
}

func (q *queries) SetRestart(ctx context.Context, tenantID, id uuid.UUID, state domain.State, restarts int, at time.Time) error {
	if err := store.CheckRestart(state, at); err != nil {
		return err
	}
	err := q.updateWorkload(ctx, `UPDATE workloads SET restarts = $4, restart_at = $5 WHERE id = $1 AND tenant_id = $2 AND state = $3`,
		id, tenantID, string(state), restarts, nullTime(at))
	return q.missed(ctx, err, tenantID, id, store.StaleState(id, state))
}

func (q *queries) ClaimRestart(ctx context.Context, tenantID, id uuid.UUID) error {
	err := q.updateWorkload(ctx, `UPDATE workloads SET restart_at = NULL
		WHERE id = $1 AND tenant_id = $2 AND state = 'failed' AND restart_at IS NOT NULL`, id, tenantID)
	return q.missed(ctx, err, tenantID, id, store.NoRestart(id))
}

func (q *queries) WorkloadsToRestart(ctx context.Context, region domain.Region, now time.Time) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads
		WHERE region = $1 AND restart_at IS NOT NULL AND restart_at <= $2 AND state = 'failed' ORDER BY restart_at, id`, string(region), now)
}

// missed explains a compare-and-swap update of one workload, by its ID and tenant, that updated
// nothing: not found for an unknown workload or another tenant's, and conflict otherwise.
func (q *queries) missed(ctx context.Context, err error, tenantID, id uuid.UUID, conflict error) error {
	if !domain.IsNotFound(err) {
		return err
	}
	var one int
	switch err := q.db.QueryRow(ctx, `SELECT 1 FROM workloads WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&one); {
	case errors.Is(err, pgx.ErrNoRows):
		return store.NotFound("workload")
	case err != nil:
		return err
	}
	return conflict
}

// updateWorkload runs an update of one workload, by its ID and tenant; none updated is not found.
func (q *queries) updateWorkload(ctx context.Context, sql string, args ...any) error {
	tag, err := q.db.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound("workload")
	}
	return nil
}

func (q *queries) GPUsAllocated(ctx context.Context, region domain.Region) (map[string]int, error) {
	rows, err := q.db.Query(ctx, `SELECT COALESCE(placed_class, gpu_class), SUM(gpu_count) FROM workloads
		WHERE region = $1 AND state = ANY($2) GROUP BY COALESCE(placed_class, gpu_class)`,
		string(region), store.StatesAsStrings(domain.StatesWhere(domain.State.HoldsCapacity)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var class string
		var n int
		if err := rows.Scan(&class, &n); err != nil {
			return nil, err
		}
		out[class] = n
	}
	return out, rows.Err()
}

func (q *queries) WorkloadsForMetering(ctx context.Context, since time.Time) ([]domain.Workload, error) {
	return q.collectWorkloads(ctx, `SELECT `+workloadSelect+` FROM workloads w
		WHERE state = ANY($1)
		   OR EXISTS (SELECT 1 FROM workload_events e WHERE e.workload_id = w.id AND e.at >= $2)
		ORDER BY created_at, id`,
		store.StatesAsStrings(domain.StatesWhere(domain.State.Metered)), since)
}

// ---- events and usage

func (q *queries) AppendEvent(ctx context.Context, e domain.Event) error {
	_, err := q.db.Exec(ctx, `INSERT INTO workload_events (workload_id, from_state, to_state, reason, at, attempt, placed_class, machine_id)
		VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6, NULLIF($7, ''), $8)`,
		e.WorkloadID, string(e.From), string(e.To), e.Reason, e.At, e.Attempt, e.PlacedClass, nullID(e.MachineID))
	return mapErr(err, "workload")
}

func (q *queries) Events(ctx context.Context, workloadID uuid.UUID) ([]domain.Event, error) {
	return q.collectEvents(ctx, `SELECT `+eventCols+`
		FROM workload_events e WHERE e.workload_id = $1 ORDER BY e.at, e.id`, workloadID)
}

func (q *queries) EventsForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.Event, error) {
	return q.collectEvents(ctx, `SELECT `+eventCols+`
		FROM workload_events e JOIN workloads w ON w.id = e.workload_id AND w.tenant_id = $2
		WHERE e.workload_id = $1 ORDER BY e.at, e.id`, workloadID, tenantID)
}

const eventCols = `e.id, e.workload_id, COALESCE(e.from_state, ''), e.to_state, e.reason, e.at,
	COALESCE(e.attempt, 0), COALESCE(e.placed_class, ''), COALESCE(e.machine_id, ` + nilUUID + `)`

func (q *queries) collectEvents(ctx context.Context, sql string, args ...any) ([]domain.Event, error) {
	rows, err := q.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Event, error) {
		var e domain.Event
		var from, to string
		err := r.Scan(&e.ID, &e.WorkloadID, &from, &to, &e.Reason, &e.At, &e.Attempt, &e.PlacedClass, &e.MachineID)
		e.From, e.To = domain.State(from), domain.State(to)
		return e, err
	})
}

func (q *queries) InsertUsageIfAbsent(ctx context.Context, r domain.UsageRecord) (bool, error) {
	if !r.Region.Valid() {
		return false, store.InvalidRegion("usage record", r.Region)
	}
	tag, err := q.db.Exec(ctx, `INSERT INTO usage_records (`+usageCols+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (workload_id, period_start, attempt) DO NOTHING`,
		r.WorkloadID, r.PeriodStart, r.TenantID, r.GPUClass, r.GPUCount, r.Seconds, string(r.Region), nullID(r.MachineID), r.Attempt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

const usageCols = `workload_id, period_start, tenant_id, gpu_class, gpu_count, seconds, region, machine_id, attempt`

const usageSelect = `workload_id, period_start, tenant_id, gpu_class, gpu_count, seconds, region, COALESCE(machine_id, ` + nilUUID + `), attempt`

func (q *queries) collectUsage(ctx context.Context, sql string, args ...any) ([]domain.UsageRecord, error) {
	rows, err := q.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.UsageRecord, error) {
		var u domain.UsageRecord
		var region string
		err := r.Scan(&u.WorkloadID, &u.PeriodStart, &u.TenantID, &u.GPUClass, &u.GPUCount, &u.Seconds, &region, &u.MachineID, &u.Attempt)
		u.Region = domain.Region(region)
		return u, err
	})
}

func (q *queries) Usage(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.UsageRecord, error) {
	return q.collectUsage(ctx, `SELECT `+usageSelect+` FROM usage_records
		WHERE tenant_id = $1 AND period_start >= $2 AND period_start < $3
		ORDER BY period_start, workload_id, attempt`, tenantID, from, to)
}

func (q *queries) UsageForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.UsageRecord, error) {
	return q.collectUsage(ctx, `SELECT `+usageSelect+` FROM usage_records
		WHERE tenant_id = $1 AND workload_id = $2 ORDER BY period_start, attempt`, tenantID, workloadID)
}

// ---- workload output (ADR-0024)

const outputStateCols = `workload_id, stream, source, next_offset, stored_bytes, lost_bytes, trimmed_bytes, expired_bytes`

func scanOutputState(row pgx.Row) (domain.OutputState, error) {
	var s domain.OutputState
	var stream string
	err := row.Scan(&s.WorkloadID, &stream, &s.Source, &s.Next, &s.StoredBytes, &s.LostBytes, &s.TrimmedBytes, &s.ExpiredBytes)
	s.Stream = domain.OutputStream(stream)
	return s, err
}

func (q *queries) OutputState(ctx context.Context, workloadID uuid.UUID, stream domain.OutputStream) (domain.OutputState, error) {
	s, err := scanOutputState(q.db.QueryRow(ctx, `SELECT `+outputStateCols+` FROM workload_output_state
		WHERE workload_id = $1 AND stream = $2`, workloadID, string(stream)))
	return s, mapErr(err, "output stream")
}

func (q *queries) PutOutputState(ctx context.Context, s domain.OutputState) error {
	_, err := q.db.Exec(ctx, `INSERT INTO workload_output_state (`+outputStateCols+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (workload_id, stream) DO UPDATE SET source = excluded.source, next_offset = excluded.next_offset,
			stored_bytes = excluded.stored_bytes, lost_bytes = excluded.lost_bytes,
			trimmed_bytes = excluded.trimmed_bytes, expired_bytes = excluded.expired_bytes`,
		s.WorkloadID, string(s.Stream), s.Source, s.Next, s.StoredBytes, s.LostBytes, s.TrimmedBytes, s.ExpiredBytes)
	return mapErr(err, "workload")
}

func (q *queries) AppendOutput(ctx context.Context, c domain.OutputChunk) (int64, error) {
	var seq int64
	err := q.db.QueryRow(ctx, `INSERT INTO workload_output_seq (workload_id, last_seq) VALUES ($1, 1)
		ON CONFLICT (workload_id) DO UPDATE SET last_seq = workload_output_seq.last_seq + 1 RETURNING last_seq`, c.WorkloadID).Scan(&seq)
	if err != nil {
		return 0, mapErr(err, "workload")
	}
	_, err = q.db.Exec(ctx, `INSERT INTO workload_output (workload_id, seq, stream, at, content, redactions)
		VALUES ($1, $2, $3, $4, $5, $6)`, c.WorkloadID, seq, string(c.Stream), c.At, c.Text, c.Redactions)
	return seq, mapErr(err, "workload")
}

const outputCols = `o.id, o.seq, o.workload_id, o.stream, o.at, o.content, o.redactions`

func (q *queries) collectOutput(ctx context.Context, sql string, args ...any) ([]domain.OutputChunk, error) {
	rows, err := q.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.OutputChunk, error) {
		var c domain.OutputChunk
		var stream string
		err := r.Scan(&c.ID, &c.Seq, &c.WorkloadID, &stream, &c.At, &c.Text, &c.Redactions)
		c.Stream, c.At = domain.OutputStream(stream), c.At.UTC()
		return c, err
	})
}

func (q *queries) OldestOutput(ctx context.Context, workloadID uuid.UUID, limit int) ([]domain.OutputChunk, error) {
	return q.collectOutput(ctx, `SELECT `+outputCols+` FROM workload_output o
		WHERE o.workload_id = $1 ORDER BY o.seq LIMIT $2`, workloadID, limit)
}

func (q *queries) ExpiredOutput(ctx context.Context, region domain.Region, before time.Time, limit int) ([]domain.OutputChunk, error) {
	return q.collectOutput(ctx, `SELECT `+outputCols+` FROM workload_output o
		JOIN workloads w ON w.id = o.workload_id AND w.region = $1
		WHERE o.at < $2 ORDER BY o.id LIMIT $3`, string(region), before, limit)
}

func (q *queries) DeleteOutput(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := q.db.Exec(ctx, `DELETE FROM workload_output WHERE id = ANY($1)`, ids)
	return err
}

func (q *queries) OutputForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID, after int64, limit int) ([]domain.OutputChunk, error) {
	return q.collectOutput(ctx, `SELECT `+outputCols+` FROM workload_output o
		JOIN workloads w ON w.id = o.workload_id AND w.tenant_id = $1
		WHERE o.workload_id = $2 AND o.seq > $3 ORDER BY o.seq LIMIT $4`, tenantID, workloadID, after, limit)
}

func (q *queries) OutputStatesForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.OutputState, error) {
	rows, err := q.db.Query(ctx, `SELECT s.workload_id, s.stream, s.source, s.next_offset, s.stored_bytes,
			s.lost_bytes, s.trimmed_bytes, s.expired_bytes
		FROM workload_output_state s JOIN workloads w ON w.id = s.workload_id AND w.tenant_id = $1
		WHERE s.workload_id = $2 ORDER BY s.stream`, tenantID, workloadID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.OutputState, error) { return scanOutputState(r) })
}
