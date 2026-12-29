# 0040. Replicas that restart on their own

- **Status:** Proposed (roadmap Phase 2, "Replicas that look after themselves": a failed replica restarted on its own, built)
- **Date:** 2026-12-19
- **Deciders:** Krishnanand
- **Builds on:** ADR-0038 (endpoint replicas), ADR-0039 (moving back from a fallback)

> **Amended by [ADR-0049](0049-downloads-dont-count-as-being-stuck.md) (2026-12-29):** a replica keeps what it downloaded while
> it waits to restart, and its first three restarts in a row go back to that machine if there's room.

## Context

Since [ADR-0038](0038-endpoint-replicas-and-request-failover.md), an endpoint runs up to 8 replicas,
and the gateway sends requests to those that run. A replica that fails stays failed until its user
presses **Start** on the endpoint. Meanwhile the endpoint serves with fewer replicas than asked for, or
with none. A machine that went away, a model server that ran out of memory, or a provisioning timeout
all need someone to notice.

Kubernetes restarts a failed container on its own (`restartPolicy: Always`), waiting longer each
time it fails again: 10 seconds, doubling up to 5 minutes, and starting over once it has run for 10
minutes (`CrashLoopBackOff`). It never gives up. Einsora's GPUs are shared, though, and often scarce.
A replica that can never run, because its model can't be loaded or its machine can't serve it, would
take a GPU from someone else every few minutes, forever.

## Decision

**A replica of an endpoint (the endpoint itself included) that fails while it starts or runs restarts
on its own**, as Kubernetes restarts a crashing container:

- **When:** 10 seconds after it fails, then twice as long after each failure in a row (20, 40, 80,
  and 160 seconds), never more than 5 minutes. One that ran for 10 minutes before failing counts
  from 0 again.
- **How many:** after 5 restarts in a row it stays failed. Its timeline says so, and **Start** tries
  again, counting from 0. This is where Einsora departs from Kubernetes, because the GPUs are shared.
- **What:** each restart is a new attempt, placed like any start: its own class first, then its
  fallbacks. It's checked against the launch rules again, as a start is (its class is still in the
  catalog, and its team's tier still allows it), and counts against the team's and its creator's
  limits. If a restart would break a rule or pass a limit, it isn't made, and the timeline says why.
- **Only failures while it ran:** a failure before it was placed (the class left the catalog, or the
  team's tier no longer allows it) isn't retried, since it would fail the same way. A replica taking
  another's place ([ADR-0039](0039-moving-back-from-a-fallback.md)) is removed when it fails, as before.
- **Calling it off:** stopping the endpoint calls off its replicas' restarts. Deleting or scaling
  removes replicas as before. A replica whose endpoint has stopped since it failed isn't restarted.
- **Visible:** every failure says in the timeline when the replica restarts and which restart in a row
  it is (`restarting on its own in 20s (restart 2 of 5 in a row)`). The workload's view and export carry
  `restarts` and `restart_at`; lists mark "restarts on its own"; and the dashboard polls until it's back.

**Notebooks and VMs don't restart on their own.** What's in memory is their user's to decide about,
as with moving back (ADR-0039).

## Consequences

- Migration 00020 adds `workloads.restarts` (restarts in a row, the one scheduled included) and
  `workloads.restart_at` (when a failed one starts again; allowed only on a failed endpoint, by a
  `CHECK`), with an index on the region and `restart_at` for the controller. The controller starts
  replicas whose time has come at the start of each pass, before admission, so they're placed in the
  same pass. Both columns are in the database, so a new controller leader carries on where the last left off.
- `restart_at` changes only as a compare-and-swap. Setting it needs the workload's state as it was
  read, and the controller takes a restart only while it's still scheduled. So a stop that races a
  restart either calls it off, or gets a conflict (409) and is tried again on the workload as it now is.
- Leaving failed by any path (a restart, a start, a delete) clears `restart_at` in the same update
  that changes the state (`UpdateWorkloadState`), so the `CHECK` holds whatever the caller read.
- An endpoint that fails while moving back (ADR-0039) keeps the replica that served meanwhile until
  it's restarted and back. Only if it isn't restarted again is that replica counted among its replicas.
- A replica that keeps failing holds a GPU for at most 6 attempts (the failure, then 5 restarts) before
  it waits for its user. Each attempt's hours are usage, as any attempt's are.
- **Stop** works on an endpoint whose replicas are only waiting to restart, to call that off.
- Restarts aren't tuned per endpoint. If users need that, a setting can come later.
- Every workload read carries the two new columns. On SQLite under load (`make load-test`) that costs
  2–6% of throughput on every path that reads workloads (agents syncing 4%, dashboards 6%, the
  gateway 2–4%), since SQLite prepares each statement afresh and longer statements cost more.

## Alternatives considered

- **Restarting forever, as Kubernetes does:** right for a cluster one team pays for, but here a
  replica that can't run would keep taking shared GPUs from others.
- **Restarting with no wait:** a replica that fails at once would restart in a tight loop, holding a
  GPU and filling its timeline.
- **Replacing a failed replica with a new workload, as a Deployment replaces a pod:** the endpoint is
  replica 1, and its ID is its URL, keys, and counts (ADR-0038), so it has to come back as itself.
  Restarting every replica in place keeps one rule for all of them.
- **Restarting notebooks and VMs too:** a restart loses what's in memory without asking (ADR-0010).
