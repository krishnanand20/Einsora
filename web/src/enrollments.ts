import type { AgentEnrollment, CreatedAgentEnrollment } from "./api/types";

/** A used token can still recover its original certificate until expiry or revocation. */
export function enrollmentStatus(e: AgentEnrollment, now: Date): "pending" | "used" | "expired" | "revoked" {
  if (e.revoked_at) return "revoked";
  if (new Date(e.expires_at).getTime() <= now.getTime()) return "expired";
  return e.used_at ? "used" : "pending";
}

export function enrollmentPath(machineId?: string): string {
  return machineId ? `/machines/enroll?machine=${encodeURIComponent(machineId)}` : "/machines/enroll";
}

function shellQuote(value: string): string {
  return `'${value.replaceAll("'", "'\\''")}'`;
}

/** The token is read privately at the terminal, never put in arguments, URLs or shell history. */
export function enrollmentCommand(e: Pick<CreatedAgentEnrollment, "server_url" | "ca_sha256" | "machine_id">, renewal: boolean): string {
  return [
    "printf 'Enrollment token: '",
    "read -r -s EINSORA_ENROLLMENT_TOKEN",
    "printf '\\n'",
    "export EINSORA_ENROLLMENT_TOKEN",
    `einsora agent -server ${shellQuote(e.server_url)} -ca-sha256 ${shellQuote(e.ca_sha256)} -machine-id ${shellQuote(e.machine_id)}${renewal ? " -reenroll" : ""}`,
    "unset EINSORA_ENROLLMENT_TOKEN",
  ].join("\n");
}
