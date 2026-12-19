// The activity log as shown (ADR-0031). The raw action name is always shown too: a label only helps.

import type { ActivityEntry } from "./api/types";

const labels: Record<string, string> = {
  "workload.create": "Launched a workload",
  "workload.stop": "Stopped a workload",
  "workload.start": "Started a workload",
  "workload.scale": "Scaled an endpoint's replicas",
  "workload.move_back": "Moved a workload back from a fallback",
  "workload.delete": "Deleted a workload",
  "workload.open": "Opened a workload",
  "workload.export": "Exported a workload's log",
  "session.sign_in": "Signed in",
  "session.sign_out": "Signed out",
  "password.change": "Changed their password",
  "token.create": "Made an API token",
  "token.revoke": "Revoked an API token",
  "team.create": "Created a team",
  "member.change": "Changed a member",
  "invite.create": "Invited someone",
  "invite.revoke": "Revoked an invite",
  "invite.accept": "Joined by invite",
  "quota.change": "Changed the team's GPU limits",
  "limit.set": "Set someone's own GPU limit",
  "limit.remove": "Removed someone's own GPU limit",
  "machine.enrollment_create": "Made a machine enrollment token",
  "machine.enrollment_revoke": "Revoked a machine enrollment token",
  "machine.revoke": "Revoked a machine",
  "activity.export": "Exported the activity log",
};

/** A readable name for an action; an unknown one is shown as it is. */
export function actionLabel(action: string): string {
  return labels[action] ?? action;
}

/** What happened: done, or refused and why, with the HTTP status. */
export function resultShown(e: Pick<ActivityEntry, "status" | "error">): string {
  return e.error ? `refused: ${e.error} (${e.status})` : `done (${e.status})`;
}
