// Mirrors controlplane/internal/api/json.go. Change both together.

export type WorkloadKind = "vm" | "notebook" | "endpoint";

export type WorkloadState =
  | "pending"
  | "queued"
  | "provisioning"
  | "running"
  | "stopping"
  | "stopped"
  | "failed"
  | "deleting"
  | "deleted";

export interface Workload {
  id: string;
  name: string;
  kind: WorkloadKind;
  state: WorkloadState;
  image_id: string;
  /** The class requested. */
  gpu_class: string;
  gpu_count: number;
  created_at: string;
  updated_at: string;
  /** Who launched it, so a team's admins can tell their members' workloads apart (ADR-0029). */
  created_by?: string;
  /** Where it runs (ADR-0009). */
  region: string;
  /** What it was admitted on; absent until admitted, and different from gpu_class only after an opt-in fallback (ADR-0010). */
  placed_class?: string;
  /** On node agents: the machine that runs it, and the driver (ADR-0016). */
  machine_id?: string;
  driver?: string;
  /** Other classes it accepts, in order, once it has waited fallback_after (such as "10m0s") for gpu_class (ADR-0037). */
  fallback?: string[];
  fallback_after?: string;
  /** An endpoint's replicas, itself included (ADR-0038); absent on other workloads and on replicas. */
  replicas?: number;
  /** On one of an endpoint's other replicas: the endpoint's ID, and its number (2 to 8). */
  replica_of?: string;
  replica?: number;
  /** Moving back from a fallback (ADR-0039): the replica (or endpoint) a replica is taking the place of, on the class asked for. */
  replaces?: string;
  /** Stopping only to start again, on the class it asked for (ADR-0039). */
  restarting?: boolean;
  /** Restarting on its own (ADR-0040): an endpoint replica's restarts in a row, the one scheduled included. */
  restarts?: number;
  /** When a failed replica starts again on its own (ADR-0040). */
  restart_at?: string;
}

export interface CreateWorkload {
  name: string;
  kind: WorkloadKind;
  image_id: string;
  gpu_class: string;
  gpu_count: number;
  ssh_public_key?: string;
  model_uri?: string;
  /** Where it runs and its data stays (ADR-0009); omitted means the catalog's first region. */
  region?: string;
  /** Other classes it may run on if gpu_class has no room, in order (ADR-0037); at most 4. */
  fallback?: string[];
  /** How long to wait for gpu_class first, such as "10m"; omitted means at once. */
  fallback_after?: string;
  /** How many copies of an endpoint run, which fail over to each other (ADR-0038); omitted means 1. */
  replicas?: number;
}

export type Accelerator = "nvidia" | "apple" | "amd" | "cpu";

export interface Region {
  id: string;
  display_name: string;
}

export interface GpuClass {
  id: string;
  display_name: string;
  accelerator: Accelerator;
  vram_gb: number;
  supports_vm: boolean;
  /** Regions offering it. */
  regions: string[];
}

/** What serves an image on which accelerators, such as vLLM on NVIDIA or MLX on Apple Silicon. */
export interface ImageRuntime {
  accelerators: Accelerator[];
  server?: string;
  /** The model format an endpoint's server loads: "safetensors" or "gguf". */
  model_format?: string;
}

export interface CatalogImage {
  id: string;
  display_name: string;
  kind: WorkloadKind;
  description: string;
  /** The user a VM image logs in as. */
  ssh_user?: string;
  /** In order of preference; the first that supports a class's accelerator is used. */
  runtimes: ImageRuntime[];
}

export interface Catalog {
  /** The first is the default. */
  regions: Region[];
  gpu_classes: GpuClass[];
  images: CatalogImage[];
}

export interface List<T> {
  items: T[];
}

/** One entry in a workload's timeline: a state change, or a note when `from` equals `to` (ADR-0015). */
export interface WorkloadEvent {
  id: number;
  from?: WorkloadState;
  to: WorkloadState;
  reason: string;
  at: string;
  /** The attempt and placement it had then (ADR-0037); absent before its first admission. */
  attempt?: number;
  placed_class?: string;
  machine_id?: string;
}

/**
 * A piece of a workload's output (ADR-0024): from its stdout or stderr, or a note from Einsora
 * itself (stream "einsora"), such as output that was lost.
 */
export interface OutputChunk {
  id: number;
  stream: "stdout" | "stderr" | "einsora";
  at: string;
  text: string;
  /** How many values that may be credentials were replaced with REDACTED. */
  redactions?: number;
}

/** A page of a workload's output (GET /v1/workloads/{id}/logs). Read on with after=next. */
export interface OutputPage {
  items: OutputChunk[];
  next: number;
  /** False when this workload's output isn't collected; notes say why. */
  collected: boolean;
  /** What isn't collected, or was lost or removed: never left unsaid. */
  notes: string[];
}

/** Who's signed in (GET /v1/auth/me). */
export interface Me {
  subject: string;
  email?: string;
  /** The team this request acts in: for the owner, the one picked with X-Einsora-Team. */
  tenant: string;
  /** Dev and OIDC callers are admins (ADR-0029). */
  role: Role;
  auth_mode: "local" | "oidc" | "dev";
}

// Teams, members, and invites (ADR-0029). Mirrors controlplane/internal/api/teams.go.

/** owner: runs the instance and acts in every team; admin: runs their team; member: their own workloads. */
export type Role = "owner" | "admin" | "member";

export interface Team {
  slug: string;
  name: string;
  /** trusted: the owner's own people; untrusted: invited (the trust matrix). */
  tier: "trusted" | "untrusted";
  created_at: string;
}

export interface CreateTeamInput {
  slug: string;
  name?: string;
  trusted: boolean;
  /** GPUs of each class the team may hold at once; 0 means the default. */
  gpus?: number;
}

export interface Member {
  id: string;
  email: string;
  role: Role;
  created_at: string;
  disabled_at?: string;
}

export interface MemberChange {
  role?: Role;
  disabled?: boolean;
}

export interface Invite {
  id: string;
  email: string;
  role: Role;
  created_at: string;
  expires_at: string;
  accepted_at?: string;
  revoked_at?: string;
}

/** The only response with an invite's token. The link is /invite#<token>. */
export interface CreatedInvite extends Invite {
  token: string;
}

export interface InvitePreview {
  team: Team;
  email: string;
  role: Role;
  expires_at: string;
}

/** After a password change: other sessions are signed out, but API tokens keep working. */
export interface PasswordChanged {
  status: string;
  /** API tokens that still work; revoke them too if the password leaked. */
  api_tokens_active: number;
}

/** An API token, as listed. The token itself is shown only once, when it's created. */
export interface ApiToken {
  id: string;
  name: string;
  prefix: string;
  created_at: string;
  expires_at?: string;
  last_used_at?: string;
  revoked_at?: string;
}

export interface CreatedApiToken extends ApiToken {
  token: string;
}

export interface ApiErrorBody {
  /** request_id matches the X-Request-ID header and the operator's log lines. */
  error: { code: string; message: string; request_id?: string };
}

/**
 * Notebook links are one-time; endpoint base URLs require an API token on every request. A VM's is
 * where `einsora ssh` connects, with a one-time ticket beside it.
 */
export interface AccessGrant {
  url: string;
  ticket?: string;
  expires_at?: string;
}

/**
 * A GPU (or an Apple Silicon GPU) on a machine, as its agent reported it, and the class it runs as
 * there (ADR-0044), absent when none the team may launch takes it. Mirrors api.acceleratorView.
 */
export interface MachineAccelerator {
  kind: Accelerator;
  model: string;
  count: number;
  memory_mib: number; // per device; unified memory on Apple Silicon
  gpu_class?: string;
}

/**
 * One of your machines (GET /v1/machines). Mirrors api.machineView. Its status comes from when its
 * agent was last seen: online if within the last 3 minutes.
 */
export interface Machine {
  id: string;
  name: string;
  region: string;
  os: "darwin" | "linux";
  arch: "arm64" | "amd64";
  cpus: number;
  memory_mib: number;
  accelerators: MachineAccelerator[];
  sharing: "private" | "invite" | "community";
  status: "online" | "offline";
  last_seen_at?: string;
  workloads: number; // your workloads holding it now
  created_at: string;
  /** Absent for an in-process Solo agent. Only public certificate lifecycle metadata. */
  agent_certificate?: {
    status: "active" | "expired" | "revoked" | "not_yet_valid";
    expires_at: string;
    revoked_at?: string;
  };
}

// Network-agent enrollment. Only the create response includes a bootstrap secret.
export interface AgentEnrollment {
  id: string;
  machine_id: string;
  name: string;
  region: string;
  created_at: string;
  expires_at: string;
  used_at?: string;
  revoked_at?: string;
}

export interface AgentEnrollmentList extends List<AgentEnrollment> {
  enabled: boolean;
  /** The fixed region of this API's enrollment listener; absent when disabled. */
  region?: string;
}

export interface CreatedAgentEnrollment extends AgentEnrollment {
  token: string;
  server_url: string;
  ca_sha256: string;
}

export interface CreateAgentEnrollmentInput {
  name?: string;
  machine_id?: string;
  region?: string;
  password?: string; // required for local sessions; development authentication has no password
}

// GPU limits and usage reports (ADR-0030). Mirrors controlplane/internal/api/quotas.go. Every limit
// counts GPUs of one class held at once; reports are hours of what ran, never money.

export interface Quota {
  gpu_class: string;
  /** The team's quota, set by the instance's owner; in_use is everyone's total, never whose. */
  team: { max_gpus: number; in_use: number };
  /** What one person may hold at once; null: no cap beyond the team's. */
  per_person_max_gpus: number | null;
  /** The caller's own limit (own: set for them) or the cap per person; absent without an account. */
  you?: { max_gpus: number | null; own: boolean; in_use: number };
}

export interface AccountLimit {
  user_id: string;
  email: string;
  gpu_class: string;
  max_gpus: number;
  in_use: number;
}

export interface Quotas {
  items: Quota[];
  /** For the team's admins only. */
  accounts?: AccountLimit[];
}

/** A change to a team's limits on a class: max_gpus is the owner's; per_person_max_gpus null removes the cap. */
export interface QuotaChange {
  max_gpus?: number;
  per_person_max_gpus?: number | null;
}

export interface UsageRow {
  /** Absent: workloads made without a local account. */
  user_id?: string;
  email?: string;
  /** The class that ran. */
  gpu_class: string;
  region: string;
  workloads: number;
  seconds: number;
  gpu_seconds: number;
}

export interface TeamUsage {
  team: Team;
  gpu_class: string;
  workloads: number;
  seconds: number;
  gpu_seconds: number;
}

/** Usage over [from, to): to isn't included, and an hour counts once it has ended. */
export interface UsageReport<T> {
  from: string;
  to: string;
  items: T[];
}

// The activity log (ADR-0031). Mirrors controlplane/internal/api/activity.go.

export interface ActivityEntry {
  id: number;
  at: string;
  /** Finds the operator's log lines for the request. */
  request_id: string;
  actor: string;
  user_id?: string;
  /** How they authenticated: "browser session", an API token's name and prefix, … */
  credential: string;
  /** From a fixed vocabulary: workload.create, member.change, … */
  action: string;
  target?: string;
  detail?: string;
  status: number;
  /** Why it was refused; absent when it succeeded. */
  error?: string;
}

export interface ActivityPage {
  items: ActivityEntry[];
  /** Ask for the older page with ?before=; absent on the last page. */
  next_before?: number;
}

// Endpoint keys (ADR-0032). Mirrors controlplane/internal/api/endpoint_keys.go. A key opens one model
// endpoint's API, and nothing else.

export interface EndpointKey {
  id: string;
  name: string;
  /** The key's first characters, to recognize it. */
  prefix: string;
  /** The email of the account it acts for. */
  created_by: string;
  created_at: string;
  expires_at?: string;
  last_used_at?: string;
  revoked_at?: string;
  /** The key's rate limit (ADR-0034); 0 for none. */
  requests_per_minute: number;
}

/** The only response that contains a key. */
export interface CreatedEndpointKey extends EndpointKey {
  key: string;
}

// Model requests (ADR-0033). Mirrors controlplane/internal/api/inference.go.

export interface InferenceRow {
  workload_id: string;
  workload: string;
  via: "endpoint_key" | "token";
  key_id?: string;
  key_name?: string;
  key_prefix?: string;
  /** Whom the requests acted for. */
  account: string;
  requests: number;
  /** Answered 4xx or 5xx (such as busy), or not answered. */
  errors: number;
  /** Tokens as the model server reported them. */
  prompt_tokens: number;
  completion_tokens: number;
  /** Succeeded without reporting tokens: a stream that didn't ask for usage. */
  unreported: number;
  /** Refused for the key's rate limit (ADR-0034): never reached the model, not in requests. */
  limited: number;
}
