# 0031. The activity log: who did what in a team

- **Status:** Proposed (roadmap Phase 2, "activity log per team"; built)
- **Date:** 2026-12-03
- **Deciders:** Krishnanand
- **Builds on:** ADR-0015 (nothing hidden from its owner), ADR-0029 (teams and roles), ADR-0030
  (limits)

> **Phases renumbered 2026-12-20 ([roadmap](../roadmap.md)):** Windows is now Phase 3, so the Datacenter, which this record calls Phase 3, is Phase 5; Postgres for larger Labs is built ([ADR-0043](0043-a-lab-on-postgres.md)), and retention isn't yet.

## Context

ADR-0015 promised an activity log: every API action by every person in a team, each with its request
ID, for the team's admins. A workload's timeline says what happened to a workload; nothing said who
invited whom, who disabled an account, who changed a limit, or who tried something and was refused.
With teams (ADR-0029), an admin needs that, and so does an owner acting in another team, whose actions
there must be visible to it.

## Decision

**Every request that changes something is recorded, whether it succeeded or was refused,** in the
team it acted in, after its handler has run: launches, stops, deletes, opening a workload, invites,
role changes, disabled accounts, limits, tokens, machine enrollment, password changes, sign-outs,
and creating teams. So are the reads that hand out a whole record (a workload's export, and an export
of this log), successful sign-ins, and accepting an invite. A request that named another team and was
refused is recorded in the caller's own team, saying which team it named.

**An entry is:** when; who (the account's email, or a dev or OIDC subject, and the account); how (the
credential: "browser session", or an API token's name and prefix); the action, from a fixed
vocabulary (`workload.create`, `member.change`, …; a changing route missing from it is still recorded,
under its route, so nothing is dropped); the target (a workload's ID, an email, a class); a short
detail, built only from checked values; the HTTP status; the error code if it was refused; and the
request ID, which finds the operator's log lines for it.

**Never in it:** request bodies, passwords, tokens, or invite links. Fields pass through the same
cleaning as timeline reasons (control characters removed, credentials in text redacted) and are
bounded at 512 bytes, cut between characters (never inside one, which Postgres would refuse) and
marked "… [cut]". A path value that isn't an ID is recorded as "(not an ID)", and an unchecked name
(a kind or class that didn't validate) is quoted.

**Refusals are bounded.** A refused request costs its sender nothing, so one account's refusals are
recorded at most 30 a minute in each team; the one that goes over is recorded with an
`activity.limited` entry saying the rest of that minute's are in the server's log only, which has
every request. Successful actions are always recorded: each is already bounded by what it does. The caller's network address isn't in it either: the request ID leads an operator to it in
the server's log, where it already is, so a team's admins don't see their members' addresses.

**Who reads it:** a team's admins read all of it, and the instance's owner reads any team's by acting
in it; a member reads their own actions. It's paged newest first (`GET /v1/activity`, `einsora
activity`, the dashboard's **Activity**), and exported whole for a period as one JSON file
(`einsora.activity-export/v1`: `GET /v1/activity/export`, `einsora activity export`, **Download
log**). Exporting it is recorded too.

**It can't be changed.** The `activity` table is append-only: a trigger refuses updates and deletes
in both databases, as for workload timelines.

## Consequences

- An admin can answer "who disabled Bob?", "who raised the limit?", or "did anyone try to delete my
  workload?" from the dashboard, and hand an operator a request ID for the rest.
- An owner's actions in a team appear in that team's log, under their name: acting in a team is never
  invisible to it.
- Recording happens after the action, in its own transaction. If it fails (the database went away in
  between), the operator's log says "activity not recorded" with the request ID; the action isn't
  undone. Recording in the same transaction as every action would need every service method to carry
  the request's context, for a failure that's already loud.
- Failed sign-ins aren't in a team's log: an unknown email has no team, and recording guesses against
  a known account would tell anyone who can read the log which emails exist. The operator's log has
  them, with their addresses.
- The log grows until retention is configurable (Phase 3, with Postgres for larger Labs), and until
  then rows can't be pruned. An entry is a few hundred bytes; a busy class makes thousands a day, so
  years fit in SQLite. A member trying to fill the disk with refused requests is held to 30 entries a
  minute; one with real actions also spends their quota and their team's machines doing it.

## Alternatives considered

- **Recording reads too:** every page view and poll would bury the actions, for little gain; the
  reads that copy a whole record out are recorded.
- **Recording request bodies, redacted:** redaction would have to be right for every field of every
  route, forever; a missed one leaks a password into a log admins read. Handlers note what matters
  from checked values instead.
- **Workload timelines only:** they don't cover people, limits, tokens, or machines, and a member's
  refused attempt at someone else's workload must not appear in that workload's timeline (it would
  tell its owner about a workload the member can't see, and the member about nothing).
