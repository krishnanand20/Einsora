// Package store defines persistence for business state. Implementations: memstore (dev and
// tests), sqlitestore (Solo and Lab), and pgstore (Postgres). All must pass the storetest
// conformance suite.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

type Store interface {
	// InTx runs fn in a transaction: committed if fn returns nil, rolled back otherwise.
	InTx(ctx context.Context, fn func(q Queries) error) error
	Ping(ctx context.Context) error
	Close()
}

// Queries is every operation available inside a transaction.
//
// Tenant-scoped methods take a tenantID and must never return another tenant's rows.
// System-wide methods are for the controller and metering only — never call them from
// request handlers (AGENTS.md rule 8).
type Queries interface {
	// Agent enrollment (ADR-0027). Hash lookups are authentication-only exceptions to
	// tenant scoping, like session/token lookups. The enrollment row is locked until commit.
	CreateAgentEnrollment(ctx context.Context, e domain.AgentEnrollment) error
	ListAgentEnrollments(ctx context.Context, tenantID uuid.UUID) ([]domain.AgentEnrollment, error)
	AgentEnrollmentByHash(ctx context.Context, hash string) (domain.AgentEnrollment, error)
	UseAgentEnrollment(ctx context.Context, tenantID, id uuid.UUID, keyHash string, at time.Time) error
	RevokeAgentEnrollment(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error
	CreateAgentCertificate(ctx context.Context, c domain.AgentCertificate) error
	// ReplaceAgentCertificate is renewal with a token (ADR-0027), which also recovers a revoked
	// machine: it clears the revocation, and any previous fingerprint.
	ReplaceAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error
	// RenewAgentCertificate is a machine's own renewal (ADR-0028): it replaces the certificate only
	// while its fingerprint is expectedFingerprint and it isn't revoked, in the same statement, so a
	// revocation in between is never undone. Not found otherwise. It records the replaced
	// fingerprint as PreviousFingerprint.
	RenewAgentCertificate(ctx context.Context, c domain.AgentCertificate, expectedFingerprint string) error
	AgentCertificate(ctx context.Context, tenantID, machineID uuid.UUID) (domain.AgentCertificate, error)
	AgentCertificateByFingerprint(ctx context.Context, fingerprint string) (domain.AgentCertificate, error)
	RevokeAgentCertificate(ctx context.Context, tenantID, machineID uuid.UUID, at time.Time) error
	// Tenants and quotas
	CreateTenant(ctx context.Context, t domain.Tenant) error
	TenantBySlug(ctx context.Context, slug string) (domain.Tenant, error)
	TenantByID(ctx context.Context, id uuid.UUID) (domain.Tenant, error)
	SetQuota(ctx context.Context, q domain.Quota) error
	// AddQuota sets q only if the tenant has no quota for its class, and reports whether it did: a
	// quota that exists, even one changed at the same moment, is never replaced (ADR-0044).
	AddQuota(ctx context.Context, q domain.Quota) (bool, error)
	Quotas(ctx context.Context, tenantID uuid.UUID) ([]domain.Quota, error)
	// LockQuota returns the tenant's quota for a GPU class (MaxGPUs 0 if unset). Concurrent creates
	// must serialize on it (a row lock in Postgres; SQLite runs one transaction at a time), so two
	// launches can't both pass the team's or one person's check.
	LockQuota(ctx context.Context, tenantID uuid.UUID, gpuClass string) (domain.Quota, error)
	// GPUsHeld sums gpu_count over the tenant's workloads whose state HoldsQuota and whose QuotaClass is
	// gpuClass: the class they hold once admitted, which a fallback can make another than they asked for.
	GPUsHeld(ctx context.Context, tenantID uuid.UUID, gpuClass string) (int, error)
	// GPUsHeldBy is GPUsHeld for the workloads one account made (ADR-0030).
	GPUsHeldBy(ctx context.Context, tenantID, userID uuid.UUID, gpuClass string) (int, error)
	// Account quotas (ADR-0030), tenant-scoped. SetAccountQuota creates or replaces one; the account
	// must be in the tenant (not found otherwise). DeleteAccountQuota reports not found for none.
	AccountQuotas(ctx context.Context, tenantID uuid.UUID) ([]domain.AccountQuota, error)
	SetAccountQuota(ctx context.Context, a domain.AccountQuota) error
	DeleteAccountQuota(ctx context.Context, tenantID, userID uuid.UUID, gpuClass string) error

	// Machines, tenant-scoped: the owner's view (ADR-0013).
	CreateMachine(ctx context.Context, m domain.Machine) error
	GetMachine(ctx context.Context, tenantID, id uuid.UUID) (domain.Machine, error)
	ListMachines(ctx context.Context, tenantID uuid.UUID) ([]domain.Machine, error)
	// Machines, system-wide (the controller and the agent backend only, ADR-0016).
	// MachinesInRegion lists every machine in region, by name.
	MachinesInRegion(ctx context.Context, region domain.Region) ([]domain.Machine, error)
	// MachineByID returns one machine, whoever owns it.
	MachineByID(ctx context.Context, id uuid.UUID) (domain.Machine, error)
	// UpdateMachineInventory records what m's agent reports (OS, Arch, CPUs, MemoryMiB,
	// Accelerators) and LastSeenAt, for the machine m.ID. It never changes the owner, name, region,
	// or sharing, which no agent decides.
	UpdateMachineInventory(ctx context.Context, m domain.Machine) error
	// WorkloadsOnMachine returns every workload placed on the machine that isn't deleted: what its
	// agent should be running, parking, or removing.
	WorkloadsOnMachine(ctx context.Context, machineID uuid.UUID) ([]domain.Workload, error)

	// Local accounts (ADR-0012). Sign-in looks a user up before any tenant is known, so these are
	// system-wide: request handlers reach them only through the service's account methods.
	CountUsers(ctx context.Context) (int, error)
	// LockUsers makes "is this the first account?" and creating it atomic: Postgres locks the
	// users table until the transaction ends; SQLite and memstore run one transaction at a time.
	LockUsers(ctx context.Context) error
	CreateUser(ctx context.Context, u domain.User) error
	UserByEmail(ctx context.Context, email string) (domain.User, error)
	UserByID(ctx context.Context, id uuid.UUID) (domain.User, error)
	// LockUser holds one user's row until the transaction ends, so a password check and what
	// depends on it (a new session, a password change) can't interleave with another change:
	// Postgres locks the row; SQLite and memstore run one transaction at a time. Not found if absent.
	LockUser(ctx context.Context, id uuid.UUID) error
	SetPasswordHash(ctx context.Context, userID uuid.UUID, hash string) error

	// Teams and members (ADR-0029). ListTenants lists every team, for the instance's owner.
	ListTenants(ctx context.Context) ([]domain.Tenant, error)
	// ListUsers lists a team's accounts; SetUserRole and SetUserDisabled change one of them
	// (a zero time re-enables it). Another team's account is not found (rule 8).
	ListUsers(ctx context.Context, tenantID uuid.UUID) ([]domain.User, error)
	SetUserRole(ctx context.Context, tenantID, userID uuid.UUID, role domain.Role) error
	SetUserDisabled(ctx context.Context, tenantID, userID uuid.UUID, at time.Time) error
	// CountActiveOwners counts owner accounts that aren't disabled, so the last is never disabled
	// or demoted. Call LockUsers first, so two changes can't each leave the other to keep one.
	CountActiveOwners(ctx context.Context) (int, error)
	// Invites (ADR-0029), tenant-scoped, except InviteByHash: like sign-in, accepting one happens
	// before any team is known, so it's looked up by its token's hash only.
	CreateInvite(ctx context.Context, i domain.Invite) error
	ListInvites(ctx context.Context, tenantID uuid.UUID) ([]domain.Invite, error)
	InviteByHash(ctx context.Context, hash string) (domain.Invite, error)
	RevokeInvite(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error
	// AcceptInvite marks invite id used at time at, if it's still usable then; not found otherwise.
	AcceptInvite(ctx context.Context, id uuid.UUID, at time.Time) error
	CreateSession(ctx context.Context, s domain.Session) error
	SessionByTokenHash(ctx context.Context, hash string) (domain.Session, error)
	DeleteSession(ctx context.Context, hash string) error
	// DeleteOtherSessions signs a user out of every session except keepHash ("" means all of them).
	DeleteOtherSessions(ctx context.Context, userID uuid.UUID, keepHash string) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) error
	CreateAPIToken(ctx context.Context, t domain.APIToken) error
	APITokenByHash(ctx context.Context, hash string) (domain.APIToken, error)
	TouchAPIToken(ctx context.Context, id uuid.UUID, at time.Time) error
	// API tokens, user-scoped: a user lists and revokes only their own (rule 8). Revoking another
	// user's token, or one that doesn't exist, is not found; revoking a revoked one is a no-op.
	ListAPITokens(ctx context.Context, userID uuid.UUID) ([]domain.APIToken, error)
	RevokeAPIToken(ctx context.Context, userID, id uuid.UUID, at time.Time) error

	// Workloads, tenant-scoped. Deleted workloads are invisible.
	CreateWorkload(ctx context.Context, w domain.Workload) error
	GetWorkload(ctx context.Context, tenantID, id uuid.UUID) (domain.Workload, error)
	// GetWorkloadHistory is GetWorkload including deleted workloads, so users can still read and
	// export the full history of something they deleted (ADR-0015).
	GetWorkloadHistory(ctx context.Context, tenantID, id uuid.UUID) (domain.Workload, error)
	ListWorkloads(ctx context.Context, tenantID uuid.UUID) ([]domain.Workload, error)
	// ListReplicas returns endpoint endpointID's other replicas (ADR-0038), not deleted, by number.
	ListReplicas(ctx context.Context, tenantID, endpointID uuid.UUID) ([]domain.Workload, error)
	// GetWorkloadAndReplicas is GetWorkload and ListReplicas in one query: the gateway's, once a
	// request, where each statement counts on SQLite (ADR-0038).
	GetWorkloadAndReplicas(ctx context.Context, tenantID, id uuid.UUID) (domain.Workload, []domain.Workload, error)
	// ListWorkloadHistory is ListWorkloads including deleted workloads (ADR-0015).
	ListWorkloadHistory(ctx context.Context, tenantID uuid.UUID) ([]domain.Workload, error)
	// EventsForWorkload returns one workload's timeline, oldest first. Another tenant's workload
	// yields no events; callers still check the workload exists first, so they can return 404.
	EventsForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.Event, error)
	// UpdateWorkloadState is a compare-and-swap: it fails with CodeConflict unless the
	// workload is still in state from. Leaving failed clears a scheduled restart (ADR-0040), in the
	// same update. Use service.Transition, not this, directly.
	UpdateWorkloadState(ctx context.Context, id uuid.UUID, from, to domain.State, at time.Time) error

	// Workloads, system-wide and per region (controller / metering only). A controller handles one
	// region (ADR-0009), so it never sees, counts, or admits another region's workloads.

	// WorkloadsToRestart returns region's failed workloads whose restart on their own (ADR-0040) is
	// due at now, soonest first.
	WorkloadsToRestart(ctx context.Context, region domain.Region, now time.Time) ([]domain.Workload, error)
	WorkloadsInStates(ctx context.Context, region domain.Region, states ...domain.State) ([]domain.Workload, error)
	// GPUsAllocated sums gpu_count by class over the region's workloads whose state HoldsCapacity.
	// It counts the placed class, or the requested class for a workload that holds capacity without
	// a recorded placement, so capacity is never under-counted.
	GPUsAllocated(ctx context.Context, region domain.Region) (map[string]int, error)
	// SetPlacement records what a workload was admitted on: its class and, on agents, its machine
	// and driver (uuid.Nil and "" for none), and counts a new attempt. The machine must be allowed to host it with that driver
	// (domain.Machine.CanHost and Permits), and the class one the workload accepts: the class it asked
	// for, or one of its fallbacks (domain.Workload.CheckClass, rule 10). Call it in the transaction
	// that moves the workload to provisioning.
	SetPlacement(ctx context.Context, id uuid.UUID, placedClass string, machineID uuid.UUID, driver string) error
	// ClearReplaces says a replica's move is done (ADR-0039): from then on it's one of its endpoint's
	// replicas like any other. Another tenant's workload is not found.
	ClearReplaces(ctx context.Context, tenantID, id uuid.UUID) error
	// SetRestarting marks whether a workload is moving back by starting again, on the class it asked
	// for (ADR-0039), until it runs again. Like UpdateWorkloadState, it's a compare-and-swap: it fails
	// with CodeConflict unless the workload is still in state. Another tenant's workload is not found.
	SetRestarting(ctx context.Context, tenantID, id uuid.UUID, state domain.State, restarting bool) error
	// SetRestart records an endpoint replica's automatic restarts in a row, and when the controller
	// starts it again (ADR-0040): at is zero for never, and set only on a failed workload. A
	// compare-and-swap, as UpdateWorkloadState: CodeConflict unless the workload is still in state.
	// Another tenant's workload is not found.
	SetRestart(ctx context.Context, tenantID, id uuid.UUID, state domain.State, restarts int, at time.Time) error
	// ClaimRestart takes a failed workload's scheduled restart, for the controller to start it again:
	// CodeConflict unless it's still failed with one scheduled, since its user may have called it off.
	ClaimRestart(ctx context.Context, tenantID, id uuid.UUID) error
	// WorkloadsForMetering returns workloads that are metered now or had an event at or after since.
	WorkloadsForMetering(ctx context.Context, since time.Time) ([]domain.Workload, error)

	// Access tickets (ADR-0017). Creating one is tenant-scoped (its tenant must own the workload);
	// using one is system-wide, by its hash: the access proxy knows nothing else. UseAccessTicket
	// marks it used and returns it, or reports not found for an unknown, used, or expired ticket.
	CreateAccessTicket(ctx context.Context, t domain.AccessTicket) error
	UseAccessTicket(ctx context.Context, hash string, now time.Time) (domain.AccessTicket, error)
	DeleteExpiredAccessTickets(ctx context.Context, now time.Time) error

	// Idempotency keys (ADR-0037), scoped to a tenant and the person who sent them. GetIdempotencyKey
	// reports not found for an unknown key; InsertIdempotencyKey reports a conflict for one that
	// exists. CompleteIdempotencyKey stores the answer of a pending key (not found if it isn't one).
	// Complete and Delete act only on the claim made at createdAt, so a request whose claim was
	// taken over can't answer for, or release, the request that took it.
	GetIdempotencyKey(ctx context.Context, tenantID uuid.UUID, subject, key string) (domain.IdempotencyRecord, error)
	InsertIdempotencyKey(ctx context.Context, r domain.IdempotencyRecord) error
	CompleteIdempotencyKey(ctx context.Context, tenantID uuid.UUID, subject, key string, createdAt time.Time, status int, body []byte) error
	DeleteIdempotencyKey(ctx context.Context, tenantID uuid.UUID, subject, key string, createdAt time.Time) error
	// DeleteIdempotencyKeysBefore removes keys created before before, system-wide, and says how many.
	DeleteIdempotencyKeysBefore(ctx context.Context, before time.Time) (int, error)

	// Leases, system-wide (controllers only). TakeLease takes or renews the lease name for holder
	// until now+ttl, and reports whether holder has it: it's free, expired, or already holder's.
	TakeLease(ctx context.Context, name, holder string, now time.Time, ttl time.Duration) (bool, error)
	// ReleaseLease gives up holder's lease name, if holder has it, so a standby needn't wait for it
	// to expire.
	ReleaseLease(ctx context.Context, name, holder string) error

	// Events (append-only) and usage.
	AppendEvent(ctx context.Context, e domain.Event) error
	// Events is system-wide (controller / metering only); request paths use EventsForWorkload.
	Events(ctx context.Context, workloadID uuid.UUID) ([]domain.Event, error)
	// InsertUsageIfAbsent writes r unless a record for (workload, period) exists; reports whether it wrote.
	InsertUsageIfAbsent(ctx context.Context, r domain.UsageRecord) (bool, error)
	Usage(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.UsageRecord, error)
	// UsageTotals sums the tenant's usage records with period_start in [from, to) by the account
	// that made each workload, the class that ran, and the region (ADR-0030).
	UsageTotals(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.UsageTotal, error)
	// UsageForWorkload returns one workload's usage records, oldest first (tenant-scoped).
	UsageForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.UsageRecord, error)

	// Endpoint keys (ADR-0032). Creating, listing, and revoking are tenant-scoped, for one workload
	// (CreateEndpointKey reports not found unless the workload is the tenant's; RevokeEndpointKey
	// keeps the first revocation time). EndpointKeyByHash is system-wide, for the access proxy, which
	// has only the key.
	CreateEndpointKey(ctx context.Context, k domain.EndpointKey) error
	EndpointKeyByHash(ctx context.Context, hash string) (domain.EndpointKey, error)
	ListEndpointKeys(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.EndpointKey, error)
	RevokeEndpointKey(ctx context.Context, tenantID, workloadID, id uuid.UUID, at time.Time) error
	// SetEndpointKeyLimit sets a key's rate limit (ADR-0034); not found unless the key is the
	// tenant's, on that workload, and not revoked.
	SetEndpointKeyLimit(ctx context.Context, tenantID, workloadID, id uuid.UUID, requestsPerMinute int) error
	TouchEndpointKey(ctx context.Context, id uuid.UUID, at time.Time) error

	// Inference usage (ADR-0033). AddInferenceUsage adds u's counts to its row (endpoint, hour, and
	// credential), creating it. InferenceUsage sums the tenant's rows with period_start in [from, to)
	// per endpoint and credential.
	AddInferenceUsage(ctx context.Context, u domain.InferenceUsage) error
	InferenceUsage(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.InferenceUsage, error)

	// Activity (ADR-0031): tenant-scoped and append-only. ListActivity returns newest first.
	AppendActivity(ctx context.Context, a domain.Activity) error
	ListActivity(ctx context.Context, tenantID uuid.UUID, f domain.ActivityFilter) ([]domain.Activity, error)

	// Workload output (ADR-0024), system-wide: for the agent backend, which stores what agents
	// ship, and the controller, which removes expired output. OutputState is where one of a
	// workload's streams stands, or not found before its first output; PutOutputState records it.
	OutputState(ctx context.Context, workloadID uuid.UUID, stream domain.OutputStream) (domain.OutputState, error)
	PutOutputState(ctx context.Context, s domain.OutputState) error
	// AppendOutput stores a chunk with the workload's next Seq, which is higher than every Seq the
	// workload had before, even after its output is removed, and returns that Seq.
	AppendOutput(ctx context.Context, c domain.OutputChunk) (int64, error)
	// OldestOutput returns up to limit of a workload's chunks, oldest first.
	OldestOutput(ctx context.Context, workloadID uuid.UUID, limit int) ([]domain.OutputChunk, error)
	// ExpiredOutput returns up to limit chunks received before before, of workloads in region,
	// oldest first.
	ExpiredOutput(ctx context.Context, region domain.Region, before time.Time, limit int) ([]domain.OutputChunk, error)
	DeleteOutput(ctx context.Context, ids []int64) error
	// Workload output, tenant-scoped: up to limit of a workload's chunks with Seq above after,
	// oldest first, and its streams' states. Another tenant's workload yields none; callers check
	// the workload exists first, so they can return 404.
	OutputForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID, after int64, limit int) ([]domain.OutputChunk, error)
	OutputStatesForWorkload(ctx context.Context, tenantID, workloadID uuid.UUID) ([]domain.OutputState, error)
}

func NotFound(what string) error { return domain.Errorf(domain.CodeNotFound, "%s not found", what) }

// NewerSchemaError refuses a database a newer einsora has migrated past every migration this one
// has (ADR-0043): running on it could misread, or damage, what that one wrote.
type NewerSchemaError struct {
	Database int64 // the database's schema version
	Known    int64 // the newest this einsora has
}

func (e *NewerSchemaError) Error() string {
	return fmt.Sprintf("this database was last used by a newer einsora: its schema is at version %d, and this einsora "+
		"knows versions up to %d. Run that einsora or a newer one, or restore a backup made with this one", e.Database, e.Known)
}

// CheckSchema returns a *NewerSchemaError when database is past known, the newest migration.
func CheckSchema(database, known int64) error {
	if database > known {
		return &NewerSchemaError{Database: database, Known: known}
	}
	return nil
}

// InvalidRegion refuses a record without a valid region: every workload and usage record belongs
// to exactly one (rule 9).
func InvalidRegion(what string, r domain.Region) error {
	return domain.Errorf(domain.CodeInvalid, "%s needs a valid region, got %q", what, r)
}

func StaleState(id uuid.UUID, from domain.State) error {
	return domain.Errorf(domain.CodeConflict, "workload %s is no longer %s", id, from)
}

// NoRestart is ClaimRestart's conflict: the workload has no restart scheduled any more.
func NoRestart(id uuid.UUID) error {
	return domain.Errorf(domain.CodeConflict, "workload %s has no restart scheduled", id)
}

// CheckRestart refuses a restart time for a workload that isn't failed (ADR-0040), as the
// databases' CHECK constraint does.
func CheckRestart(state domain.State, at time.Time) error {
	if !at.IsZero() && state != domain.StateFailed {
		return fmt.Errorf("a restart can be scheduled only for a failed workload, not a %s one", state)
	}
	return nil
}

// StatesAsStrings converts states for SQL array parameters.
func StatesAsStrings(states []domain.State) []string {
	out := make([]string, len(states))
	for i, s := range states {
		out[i] = string(s)
	}
	return out
}

// RoleOrMember is the role an account is stored with: its own, or member, the least, when unset.
func RoleOrMember(r domain.Role) domain.Role {
	if r == "" {
		return domain.RoleMember
	}
	return r
}
