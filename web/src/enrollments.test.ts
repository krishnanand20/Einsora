import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "./api/client";
import type { AgentEnrollment } from "./api/types";
import { enrollmentCommand, enrollmentPath, enrollmentStatus } from "./enrollments";

const now = new Date("2026-11-05T06:00:00Z");
const enrollment: AgentEnrollment = {
  id: "enrollment-id", machine_id: "machine-id", name: "worker", region: "local",
  created_at: now.toISOString(), expires_at: new Date(now.getTime() + 900_000).toISOString(),
};

describe("agent enrollment", () => {
  it("distinguishes pending, used, expired, and revoked tokens at their deadlines", () => {
    expect(enrollmentStatus(enrollment, now)).toBe("pending");
    expect(enrollmentStatus({ ...enrollment, used_at: now.toISOString() }, now)).toBe("used");
    expect(enrollmentStatus(enrollment, new Date(enrollment.expires_at))).toBe("expired");
    expect(enrollmentStatus({ ...enrollment, revoked_at: now.toISOString() }, new Date(enrollment.expires_at))).toBe("revoked");
  });

  it("keeps tokens out of commands and binds renewal to the intended machine", () => {
    const command = enrollmentCommand({ server_url: "https://lab.example:8443", ca_sha256: "a".repeat(64), machine_id: "worker-id" }, true);
    expect(command).toContain("read -r -s EINSORA_ENROLLMENT_TOKEN");
    expect(command).toContain("-machine-id 'worker-id' -reenroll");
    expect(command).not.toContain("eet_");
    const quoted = enrollmentCommand({ server_url: "https://host/'$(printf bad)", ca_sha256: "fingerprint", machine_id: "id" }, false);
    expect(quoted).toContain("'https://host/'\\''$(printf bad)'");
    expect(quoted).not.toContain("-reenroll");
    expect(enrollmentPath("../other?x=1")).toBe("/machines/enroll?machine=..%2Fother%3Fx%3D1");
  });
});

afterEach(() => vi.unstubAllGlobals());

it("uses scoped, encoded API routes with CSRF protection and preserves request IDs", async () => {
  const send = vi.fn().mockImplementation(async () => new Response("{}", { status: 200 }));
  vi.stubGlobal("fetch", send);
  await api.revokeAgentEnrollment("../other?x=1");
  expect(send.mock.calls[0]?.[0]).toBe("/v1/agent-enrollments/..%2Fother%3Fx%3D1");
  await api.revokeAgentCertificate("../other?x=1");
  expect(send.mock.calls[1]?.[0]).toBe("/v1/machines/..%2Fother%3Fx%3D1/revoke-agent");
  const abort = new AbortController();
  send.mockResolvedValueOnce(new Response(JSON.stringify({ error: { code: "forbidden", message: "Current password is wrong", request_id: "request-123" } }), { status: 403 }));
  await expect(api.createAgentEnrollment({ name: "worker", password: "test-password" }, abort.signal)).rejects.toThrow("Current password is wrong (request ID request-123)");
  const options = send.mock.calls[2]?.[1] as RequestInit;
  expect(options.signal).toBe(abort.signal);
  expect((options.headers as Record<string, string>)["X-Einsora-CSRF"]).toBe("1");
});
