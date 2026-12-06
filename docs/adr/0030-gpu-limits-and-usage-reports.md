# 0030. GPU limits per person, usage reports, and access that ends with the account

- **Status:** Proposed (roadmap Phase 2, step "users, invites, teams": part 2b; built)
- **Date:** 2026-11-29
- **Deciders:** Krishnanand
- **Builds on:** ADR-0006 (account for allocation), ADR-0011 (free for everyone), ADR-0017 (the
  access proxy), ADR-0029 (teams, roles, and invites)

> **Updated 2026-12-06 ([ADR-0037](0037-fallback-placement-and-safe-retries.md)):** with fallbacks, a
> workload holding capacity counts against the limits of the class it runs on, and a waiting one against
> the class it asked for. A fallback is used only if those limits allow it.

## Context

ADR-0029 put many people in one team, but left its quota shared: in a class, one student could hold
every GPU the class has. The usage-accounting design promised "a student may hold at most 1 GPU at a
time; a team gets 8", and per-person and per-team reports, and the usage records to build them from
already exist (hourly, per workload, with the class that ran).

ADR-0029 also left a gap: a notebook already open through the access proxy kept working after its
account was disabled, until the workload stopped or 12 hours passed.

## Decision

**Limits count GPUs of a class held at once**, as quotas always have (a workload holds them while
pending, queued, starting, running, or stopping). There are three, and the strictest applies:

| Limit | Set by | Example |
|---|---|---|
| **The team's quota**, per class | The instance's owner only: it divides the owner's machines between teams | "CS 101 may hold 8 L40S" |
| **The cap per person**, per class (none by default) | The team's admins | "each student 1" |
| **An account's own limit**, per class, instead of the cap per person | The team's admins, but never their own: another admin or the owner sets an admin's | "the TAs 2", or "only the TAs may use the H100": a cap of 0, and the TAs' own 2 |

- A launch checks the team's quota, then the launching account's limit, under the team's quota lock,
  so concurrent launches can't both pass. **Starting** a stopped workload counts against the account
  that made it, whoever starts it, and says so ("its creator's own limit"). Workloads made without a
  local account (dev, OIDC) count only toward the team's quota.
- An admin who raises the team's cap per person raises their own with everyone's: that's a change for
  the whole team, made openly and recorded in its activity log (ADR-0031), not a way around an own
  limit someone else set.
- Everyone can read their team's limits, what the whole team holds (a total, never whose), and their
  own use against their own limit: a refused launch says the same. Admins also see every account's own
  limit and what that account holds.

**Usage reports are hours of what ran**, summed from the usage records by the account that made each
workload, the class that ran (after any fallback, rule 10), and the region: workloads, hours, and
GPU-hours over a period of whole UTC days (this month so far by default; at most 366 days). A member
sees their own; a team's admins see everyone's in the team; the instance's owner also sees every
team's totals. There is no money in them, and never will be (ADR-0011).

**Access ends with the account.** An access ticket records the account that asked for it, and the
access proxy checks that account again while the session is open: on requests, at most every 10
seconds, and for every session every 10 seconds in the background. A session ends when its account is
disabled, or may no longer see the workload (a role change, or a team change), or it expires; ending
it closes its upgraded connections, a notebook's kernel WebSockets, too. An ended session doesn't come
back if the account is restored: it opens again from the dashboard. Sessions opened without a local
account (dev, OIDC) have nothing to check, and end when they expire. Model endpoints already check
their API token, and its account, on every request.

- API: `GET /v1/quotas`, `PATCH /v1/quotas/{class}` (`max_gpus` for the owner;
  `per_person_max_gpus`, or `null` to remove it, for admins), `PUT` and `DELETE
  /v1/members/{id}/quotas/{class}`, `GET /v1/usage?from=&to=`, and `GET /v1/usage/teams` (owner).
- CLI: `einsora quotas [set]` and `einsora usage [-teams]`. Dashboard: **Usage** for everyone, and
  **GPU limits** on the Team page.
- Store: `quotas.max_gpus_per_person`, `account_quotas`, and `access_tickets.user_id` (migration
  00012).

## Consequences

- A class can run on one shared quota fairly: a cap per person, the TAs given more, and a report of
  who used what, in hours.
- The team's total in use is visible to its members. It names no one, and a refusal has to explain
  itself (rule 14); per-person limits make it matter less.
- Disabling an account, or demoting an admin, ends their open notebooks within about 10 seconds. A
  store outage doesn't: a session whose check fails keeps working, and the next check tries again,
  rather than cutting everyone off.
- Fair share (admitting people who've used less first) can be built on these reports; its policy is
  still open (Phase 4).

## Alternatives considered

- **Limits in hours** ("10 GPU-hours a week"): a budget is what a cloud sells; a Lab needs to stop one
  person holding every GPU at once, which concurrent limits do directly. Reports show hours anyway.
- **Only per-account limits, no cap per person:** a class would need one entry per student.
- **Admins exempt from the cap per person:** simpler for a TA, but then promoting anyone to admin
  lifts their limit silently; an own limit says it.
- **Telling the proxy when an account changes** instead of checking: the proxy and the API may run in
  different processes (Lab, Datacenter), and a missed message would leave access open; checking the
  store needs no new channel and can't miss.
