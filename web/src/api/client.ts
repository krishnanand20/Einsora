import type {
  AccessGrant,
  ActivityPage,
  AgentEnrollmentList,
  ApiErrorBody,
  ApiToken,
  Catalog,
  CreatedAgentEnrollment,
  CreatedEndpointKey,
  EndpointKey,
  InferenceRow,
  CreatedApiToken,
  CreatedInvite,
  CreateAgentEnrollmentInput,
  CreateTeamInput,
  CreateWorkload,
  Invite,
  InvitePreview,
  List,
  Machine,
  Me,
  Member,
  MemberChange,
  QuotaChange,
  Quotas,
  Role,
  Team,
  TeamUsage,
  UsageReport,
  UsageRow,
  OutputPage,
  PasswordChanged,
  Workload,
  WorkloadEvent,
} from "./types";
import { currentTeam } from "../teams";

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly requestId?: string,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

export function toApiError(status: number, body: unknown, requestId?: string | null): ApiError {
  const err = (body as Partial<ApiErrorBody> | undefined)?.error;
  const id = err?.request_id ?? requestId ?? undefined;
  const message = err?.message ?? `Request failed (HTTP ${status})`;
  // Show the request ID so users can hand it to an operator to find the exact log lines.
  return new ApiError(status, err?.code ?? "unknown", id ? `${message} (request ID ${id})` : message, id);
}

/** Reads the file name from a Content-Disposition header; never returns a path. */
export function filenameFromDisposition(header: string | null, fallback: string): string {
  const match = header?.match(/filename\*?=(?:UTF-8'')?"?([^";]+)"?/i);
  let name = fallback;
  try {
    name = match?.[1] ? decodeURIComponent(match[1]) : fallback;
  } catch {
    // Malformed percent-encoding: keep the fallback.
  }
  return name.split(/[\\/]/).pop() || fallback;
}

/** Path to one workload. The ID is encoded, so it can never point at a different API path. */
export function workloadPath(id: string, suffix = ""): string {
  return `/v1/workloads/${encodeURIComponent(id)}${suffix}`;
}

function authHeaders(): Record<string, string> {
  // Local accounts sign in with a session cookie, which the browser sends by itself (same origin).
  // Every request also carries the CSRF header: another site can't add it, so the API knows the
  // request came from this dashboard. Dev mode adds X-Dev-Tenant. OIDC with PKCE arrives with the
  // Datacenter profile (Phase 5). Tokens never go in localStorage.
  const headers: Record<string, string> = { "X-Einsora-CSRF": "1" };
  const tenant = import.meta.env.VITE_DEV_TENANT ?? (import.meta.env.DEV ? "acme" : undefined);
  if (tenant) headers["X-Dev-Tenant"] = tenant;
  // The team the owner picked to act in (ADR-0029); the server refuses it for anyone else.
  const team = currentTeam();
  if (team) headers["X-Einsora-Team"] = team;
  return headers;
}

/** Where to go after signing in: only a path inside the dashboard, never another site. */
export function safeNext(next: string | null): string {
  return next && next.startsWith("/") && !next.startsWith("//") && !next.startsWith("/\\") ? next : "/";
}

async function send(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<Response> {
  const headers: Record<string, string> = authHeaders();
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(path, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
    signal,
  });
  if (!res.ok) {
    const text = await res.text();
    throw toApiError(res.status, text ? JSON.parse(text) : undefined, res.headers.get("X-Request-ID"));
  }
  return res;
}

async function request<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const text = await (await send(method, path, body, signal)).text();
  return (text ? JSON.parse(text) : undefined) as T;
}

/** Downloads everything Einsora records about a workload, exactly as the server sent it. */
async function exportWorkload(id: string): Promise<{ blob: Blob; filename: string }> {
  const res = await send("GET", workloadPath(id, "/export"));
  return {
    blob: await res.blob(),
    filename: filenameFromDisposition(res.headers.get("Content-Disposition"), `einsora-workload-${id}.json`),
  };
}

/** Downloads the team's activity log for a period, exactly as the server sent it. */
async function exportActivity(from: string, to: string): Promise<{ blob: Blob; filename: string }> {
  const res = await send("GET", `/v1/activity/export?${new URLSearchParams({ from, to })}`);
  return {
    blob: await res.blob(),
    filename: filenameFromDisposition(res.headers.get("Content-Disposition"), "einsora-activity.json"),
  };
}

export const api = {
  catalog: () => request<Catalog>("GET", "/v1/catalog"),
  /** includeDeleted adds deleted workloads, whose timeline and full log stay available (ADR-0015). */
  me: () => request<Me>("GET", "/v1/auth/me"),
  login: (email: string, password: string) => request<Me>("POST", "/v1/auth/login", { email, password }),
  logout: () => request<unknown>("POST", "/v1/auth/logout"),
  changePassword: (current_password: string, new_password: string) =>
    request<PasswordChanged>("POST", "/v1/auth/password", { current_password, new_password }),
  listTokens: () => request<List<ApiToken>>("GET", "/v1/tokens"),
  /** Needs the current password: a token outlives the session that makes it. */
  createToken: (name: string, expires_in_days: number, password: string) =>
    request<CreatedApiToken>("POST", "/v1/tokens", { name, expires_in_days, password }),
  revokeToken: (id: string) => request<unknown>("DELETE", `/v1/tokens/${encodeURIComponent(id)}`),
  listTeams: () => request<List<Team>>("GET", "/v1/teams"),
  createTeam: (input: CreateTeamInput) => request<Team>("POST", "/v1/teams", input),
  listMembers: () => request<List<Member>>("GET", "/v1/members"),
  changeMember: (id: string, change: MemberChange) =>
    request<Member>("PATCH", `/v1/members/${encodeURIComponent(id)}`, change),
  listInvites: () => request<List<Invite>>("GET", "/v1/invites"),
  createInvite: (email: string, role: Role) => request<CreatedInvite>("POST", "/v1/invites", { email, role }),
  revokeInvite: (id: string) => request<unknown>("DELETE", `/v1/invites/${encodeURIComponent(id)}`),
  /** For someone without an account yet: the token goes in the body, never a URL. */
  previewInvite: (token: string) => request<InvitePreview>("POST", "/v1/invites/preview", { token }),
  acceptInvite: (token: string, password: string) =>
    request<Me>("POST", "/v1/invites/accept", { token, password }),
  quotas: () => request<Quotas>("GET", "/v1/quotas"),
  changeQuota: (gpuClass: string, change: QuotaChange) =>
    request<unknown>("PATCH", `/v1/quotas/${encodeURIComponent(gpuClass)}`, change),
  /** null removes the account's own limit, so the cap per person applies again. */
  setAccountLimit: (memberId: string, gpuClass: string, max: number | null) =>
    request<unknown>(
      max === null ? "DELETE" : "PUT",
      `/v1/members/${encodeURIComponent(memberId)}/quotas/${encodeURIComponent(gpuClass)}`,
      max === null ? undefined : { max_gpus: max },
    ),
  /** from and to are dates (YYYY-MM-DD, UTC, both included). */
  usage: (from: string, to: string) =>
    request<UsageReport<UsageRow>>("GET", `/v1/usage?${new URLSearchParams({ from, to })}`),
  /** A page of the team's activity (a member's own), newest first; before asks for older entries. */
  activity: (before?: number) =>
    request<ActivityPage>("GET", before ? `/v1/activity?${new URLSearchParams({ before: String(before) })}` : "/v1/activity"),
  exportActivity,
  /** Model requests and tokens per endpoint and credential (ADR-0033). */
  inferenceUsage: (from: string, to: string) =>
    request<UsageReport<InferenceRow>>("GET", `/v1/usage/requests?${new URLSearchParams({ from, to })}`),
  teamsUsage: (from: string, to: string) =>
    request<UsageReport<TeamUsage>>("GET", `/v1/usage/teams?${new URLSearchParams({ from, to })}`),
  listWorkloads: (includeDeleted = false) =>
    request<List<Workload>>("GET", includeDeleted ? "/v1/workloads?include_deleted=true" : "/v1/workloads"),
  listMachines: () => request<List<Machine>>("GET", "/v1/machines"),
  listAgentEnrollments: () => request<AgentEnrollmentList>("GET", "/v1/agent-enrollments"),
  createAgentEnrollment: (input: CreateAgentEnrollmentInput, signal?: AbortSignal) =>
    request<CreatedAgentEnrollment>("POST", "/v1/agent-enrollments", input, signal),
  revokeAgentEnrollment: (id: string) =>
    request<unknown>("DELETE", `/v1/agent-enrollments/${encodeURIComponent(id)}`),
  revokeAgentCertificate: (id: string) =>
    request<unknown>("POST", `/v1/machines/${encodeURIComponent(id)}/revoke-agent`),
  getWorkload: (id: string, includeDeleted = false) =>
    request<Workload>("GET", workloadPath(id, includeDeleted ? "?include_deleted=true" : "")),
  workloadEvents: (id: string) => request<List<WorkloadEvent>>("GET", workloadPath(id, "/events")),
  /** Output after the chunk ID after (ADR-0024). */
  workloadOutput: (id: string, after: number) =>
    request<OutputPage>("GET", workloadPath(id, `/logs?after=${encodeURIComponent(String(after))}`)),
  exportWorkload,
  /** An endpoint's keys: each opens only that endpoint's API (ADR-0032). */
  endpointKeys: (id: string) => request<List<EndpointKey>>("GET", workloadPath(id, "/keys")),
  /** Shown once: the response is the only place the key appears. */
  createEndpointKey: (id: string, name: string, expires_in_days: number, requests_per_minute: number) =>
    request<CreatedEndpointKey>("POST", workloadPath(id, "/keys"), { name, expires_in_days, requests_per_minute }),
  /** A key's rate limit (ADR-0034), 0 for none. */
  setEndpointKeyLimit: (id: string, keyId: string, requests_per_minute: number) =>
    request<unknown>("PATCH", workloadPath(id, `/keys/${encodeURIComponent(keyId)}`), { requests_per_minute }),
  revokeEndpointKey: (id: string, keyId: string) =>
    request<unknown>("DELETE", workloadPath(id, `/keys/${encodeURIComponent(keyId)}`)),
  /** A notebook's one-time link or an endpoint's API base URL (ADR-0017). */
  openWorkload: (id: string) => request<AccessGrant>("POST", workloadPath(id, "/access")),
  createWorkload: (input: CreateWorkload) => request<Workload>("POST", "/v1/workloads", input),
  stopWorkload: (id: string) => request<Workload>("POST", workloadPath(id, "/stop")),
  startWorkload: (id: string) => request<Workload>("POST", workloadPath(id, "/start")),
  /** How many replicas an endpoint runs, itself included (ADR-0038). */
  scaleWorkload: (id: string, replicas: number) => request<Workload>("POST", workloadPath(id, "/scale"), { replicas }),
  moveBackWorkload: (id: string) => request<Workload>("POST", workloadPath(id, "/move-back")),
  deleteWorkload: (id: string) => request<Workload>("DELETE", workloadPath(id)),
};
