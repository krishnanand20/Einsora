// Teams, roles, and invites (ADR-0029): what the dashboard decides without the server.

import type { Invite, Role, Team } from "./api/types";

/** An invite token: tsi_ and 32 random bytes in unpadded base64url. */
const inviteToken = /^tsi_[A-Za-z0-9_-]{43}$/;

/** The invite token in a link's fragment (#tsi_…), or null if there's none. */
export function tokenFromHash(hash: string): string | null {
  const token = hash.startsWith("#") ? hash.slice(1) : hash;
  return inviteToken.test(token) ? token : null;
}

/** The link to send an invited person. The token is in the fragment, which browsers never send to a server. */
export function inviteLink(origin: string, token: string): string {
  return `${origin}/invite#${token}`;
}

export type InviteStatus = "open" | "accepted" | "revoked" | "expired";

export function inviteStatus(invite: Invite, now: Date): InviteStatus {
  if (invite.accepted_at) return "accepted";
  if (invite.revoked_at) return "revoked";
  return new Date(invite.expires_at) <= now ? "expired" : "open";
}

/** Whether role sees and acts on every workload in its team; a member sees their own. */
export function seesTeam(role: Role | undefined): boolean {
  return role === "owner" || role === "admin";
}

/** The roles caller may give an account in team: only an owner makes owners, and only in a trusted team. */
export function assignableRoles(caller: Role, team: Pick<Team, "tier"> | undefined): Role[] {
  if (!seesTeam(caller)) return [];
  return caller === "owner" && team?.tier === "trusted" ? ["member", "admin", "owner"] : ["member", "admin"];
}

/** Whether caller may invite into team: only the owner invites into a trusted team, whose people run code natively. */
export function canInvite(caller: Role, team: Pick<Team, "tier"> | undefined): boolean {
  return caller === "owner" || (caller === "admin" && team?.tier === "untrusted");
}

const teamKey = "einsora.team";

/**
 * The team the owner picked to act in, sent as X-Einsora-Team. It's kept for this browser tab only,
 * and isn't a secret: the server decides who may act in which team.
 */
export function currentTeam(): string | null {
  try {
    return sessionStorage.getItem(teamKey);
  } catch {
    return null; // storage blocked: act in your own team
  }
}

export function setCurrentTeam(slug: string | null): void {
  try {
    if (slug) sessionStorage.setItem(teamKey, slug);
    else sessionStorage.removeItem(teamKey);
  } catch {
    // storage blocked: the switch lasts until the page reloads, at most
  }
}
