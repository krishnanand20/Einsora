import { describe, expect, it } from "vitest";

import type { Invite } from "./api/types";
import { assignableRoles, canInvite, inviteLink, inviteStatus, seesTeam, tokenFromHash } from "./teams";

const token = "tsi_" + "A1b2_-".repeat(7) + "z"; // 43 characters after the prefix

describe("invite links", () => {
  it("reads only a well-formed token from the fragment", () => {
    expect(tokenFromHash("#" + token)).toBe(token);
    expect(tokenFromHash(token)).toBe(token);
    expect(tokenFromHash("")).toBeNull();
    expect(tokenFromHash("#tsk_" + token.slice(4))).toBeNull(); // an API token isn't an invite
    expect(tokenFromHash("#" + token + "x")).toBeNull();
    expect(tokenFromHash("#" + token.slice(0, -1) + "/")).toBeNull();
  });

  it("puts the token in the fragment", () => {
    expect(inviteLink("https://gpu.example.com", token)).toBe(`https://gpu.example.com/invite#${token}`);
  });
});

describe("inviteStatus", () => {
  const now = new Date("2026-11-29T12:00:00Z");
  const base: Invite = {
    id: "1",
    email: "a@example.com",
    role: "member",
    created_at: "2026-11-28T12:00:00Z",
    expires_at: "2026-12-05T12:00:00Z",
  };
  it("says what became of it", () => {
    expect(inviteStatus(base, now)).toBe("open");
    expect(inviteStatus({ ...base, accepted_at: "2026-11-29T00:00:00Z" }, now)).toBe("accepted");
    expect(inviteStatus({ ...base, revoked_at: "2026-11-29T00:00:00Z" }, now)).toBe("revoked");
    expect(inviteStatus({ ...base, expires_at: "2026-11-29T12:00:00Z" }, now)).toBe("expired");
  });
});

describe("roles", () => {
  it("lets only admins and owners see the team", () => {
    expect(seesTeam("owner")).toBe(true);
    expect(seesTeam("admin")).toBe(true);
    expect(seesTeam("member")).toBe(false);
    expect(seesTeam(undefined)).toBe(false);
  });

  it("lets only the owner invite into a trusted team", () => {
    expect(canInvite("owner", { tier: "trusted" })).toBe(true);
    expect(canInvite("admin", { tier: "trusted" })).toBe(false);
    expect(canInvite("admin", { tier: "untrusted" })).toBe(true);
    expect(canInvite("admin", undefined)).toBe(false); // until the team's tier is known
    expect(canInvite("member", { tier: "untrusted" })).toBe(false);
  });

  it("offers owner only to an owner, in a trusted team", () => {
    expect(assignableRoles("owner", { tier: "trusted" })).toEqual(["member", "admin", "owner"]);
    expect(assignableRoles("owner", { tier: "untrusted" })).toEqual(["member", "admin"]);
    expect(assignableRoles("admin", { tier: "trusted" })).toEqual(["member", "admin"]);
    expect(assignableRoles("member", { tier: "trusted" })).toEqual([]);
  });
});
