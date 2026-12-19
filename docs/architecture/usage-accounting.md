# Usage accounting

Einsora is free ([ADR-0011](../adr/0011-free-for-everyone.md)). Usage accounting records **who used how
much compute, where, and for how long**, and that's all. It's never converted into money.

## What it's for

| Use | Example |
|---|---|
| **Quotas** | A team gets 8 GPUs of a class at once, and each student 1 ([limits](#limits-and-reports)) |
| **Fair share** | On a busy Lab or community pool, people who've used less get admitted first (planned) |
| **Reports** | "This class used 340 GPU-hours this month": hours per person, per team, per class ([reports](#limits-and-reports)) |
| **Recognizing hosts** | Owners who share machines see the hours they've contributed ([ADR-0014](../adr/0014-sharing-idle-compute.md)) |
| **Capacity planning** | Which classes are always queued, and how often fallbacks kick in |

## Principle: account for allocation, not utilization

Usage is the time a resource is **reserved** for a workload (a `Metered` state), whether or not the
workload keeps it busy. The mechanism comes from ADR-0006.

- A reserved GPU is unavailable to everyone else, so allocation is what matters for fairness.
- Passthrough GPUs and macOS guests are invisible to host metrics, so utilization can't be measured reliably anyway.
- Utilization metrics (DCGM, macOS IOKit) are used for dashboards and idle hints only.

## Pipeline

```mermaid
flowchart LR
  T[service.Transition] -->|append| E[(workload_events<br/>append-only)]
  E --> M[einsora metering<br/>every 5 min]
  M -->|insert if absent| U[(usage_records<br/>workload × UTC hour<br/>placed class · region · machine)]
  G[inference gateway<br/>per request] -->|requests, tokens| TU[(inference_usage<br/>endpoint × credential × UTC hour)]
  U --> R[quotas · fair share · reports]
  TU --> R
```

## Rules (as implemented in `controlplane/internal/metering`)

- **Metered state:** `running` only (`State.Metered`). Time spent provisioning, downloading, or booting isn't counted.
- **Granularity:** per second, rounded down within each hour segment, stored as one row per workload per UTC hour. GPU-seconds equal `seconds × gpu_count`.
- **Closed hours only:** an hour is recorded once `now − 5 min` has passed its end, to let in-flight transitions settle.
- **Idempotent:** rows are insert-if-absent on `(workload_id, period_start, attempt)` and never updated, so re-running is safe.
- **Lookback:** each pass re-examines the last 48 h. Older hours are final.
- **Immutable inputs:** `workload_events` rejects `UPDATE` and `DELETE` with a trigger.
- **Account for what ran** (ADR-0010, rule 9): each usage record holds the class the workload actually ran on (its `placed_class`, stored in `usage_records.gpu_class`), its region, and its machine, so a CPU fallback counts as CPU time. A workload can't reach `running` before it's placed. A workload without a recorded placement is never accounted with an empty class: metering skips it and retries once the controller records one.
- **Each replica on its own** ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)): an endpoint's replicas are workloads of their own, so each one's hours are its own records, on the class and machine it ran on. Two replicas hold twice the GPUs against the limits, and reports add them up by person and class like any workloads. Model requests are counted once each, under the endpoint, whichever replica answered.
- **Restarting on its own** ([ADR-0040](../adr/0040-replicas-that-restart-on-their-own.md)): each restart of a failed replica is a new attempt with its own records. A failed replica holds nothing and isn't metered while it waits to restart, and a restart counts against the limits as a start does.
- **Moving back** ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)): while an endpoint moves back from a fallback, the replica taking another's place runs beside it, so for a while both are accounted, each for what it ran on, and both count against the limits. A workload restarted to move back is a new attempt, so its hours on the fallback and on the class it asked for are separate records.
- **Each placement on its own** ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)): every timeline event records the workload's attempt, placed class, and machine then, and each metered interval is accounted under those of the event that opened it, in a record per hour and attempt. So an hour split between a fallback and the class it asked for is two records, each for what ran, and hours are never moved to a machine they didn't run on. Events and records from before migration 00017 count as attempt 0, as their records were, so nothing is counted twice; their hours are on the class the workload asked for (nothing ran on another before fallbacks) and its current machine, as before.

## Limits and reports

Limits and reports come from [ADR-0030](../adr/0030-gpu-limits-and-usage-reports.md). Limits count
**GPUs of a class held at once** by workloads in a quota-holding state (pending, queued,
provisioning, running, stopping), not hours. The strictest of three applies:

| Limit | Set by | Stored in |
|---|---|---|
| The team's quota | The instance's owner | `quotas.max_gpus` |
| The cap per person (none by default) | The team's admins | `quotas.max_gpus_per_person` |
| An account's own limit, instead of the cap | The team's admins (never their own) | `account_quotas` |

A launch is checked under the team's quota lock (`LockQuota`), so concurrent launches can't both pass.
Starting a stopped workload counts against the account that made it (`workloads.user_id`). Workloads
without an account count only toward the team's quota. A workload counts under the class it asked for
while it waits, and under the class it runs on once placed: a fallback is used only if that class's
limits allow it, checked under the same lock ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)).

**Reports** sum `usage_records` over whole UTC days, by the account that made each workload, the class
that ran, and the region: workloads, hours, and GPU-hours (`UsageTotals`). A member sees their own
(`einsora usage`, the dashboard's **Usage**, `GET /v1/usage`); a team's admins see everyone's in the
team; the instance's owner also sees every team's totals (`einsora usage -teams`, `GET
/v1/usage/teams`). The current hour isn't in a report until it has ended and been recorded (a few
minutes later). Reports never show money.

## Model requests

Hours say how long an endpoint held its GPU; requests say how it was used. The inference gateway
counts every model request it forwards, per endpoint, credential (endpoint key or API token), and
UTC hour ([ADR-0033](../adr/0033-request-and-token-counts.md)): requests, errors (4xx and 5xx,
including busy), and prompt and completion tokens **as the model server reported them**. A stream
reports tokens only when the client asks (`stream_options.include_usage`); a successful request that
reported none (or whose response was compressed, over 256 KiB, or closed early) is counted as
*unreported*, never estimated. Requests the gateway refuses before forwarding them (an invalid key,
an endpoint that isn't running) aren't in these counts: they're in the operator's log, with their
request IDs. The one exception is a request over its key's rate limit
([ADR-0034](../adr/0034-rate-limits-per-endpoint-key.md)), counted as *limited*, apart from requests. Unlike hours, request counts include the current hour. Reports: `einsora usage -requests`, the
dashboard's **Usage**, `GET /v1/usage/requests`; a member sees their own endpoints', admins the team's.
Quotas still come from allocation (rule 5).

## Known gaps

- **Controller downtime:** a workload that dies while the controller is down stays `running` until it's noticed. The fix is to reconcile against runtime condition timestamps.
- **Clock skew:** timestamps come from the controller's clock. The Datacenter profile runs chrony on every node (the base Ansible role does), and agents report their clock offset (planned).
- **Fair-share policy:** the weighting (decay window, per-team shares) is still to be designed (Phase 4).
