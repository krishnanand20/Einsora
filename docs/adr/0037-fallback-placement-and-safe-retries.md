# 0037. Fallback placement, and requests that are safe to send again

- **Status:** Proposed (roadmap Phase 2, "fallback placement … `Idempotency-Key` on POST; `Retry-After` on 503": built)
- **Date:** 2026-12-06
- **Deciders:** Krishnanand
- **Builds on:** ADR-0010 (fallbacks), ADR-0016 (placement in the controller), ADR-0030 (GPU limits),
  ADR-0015 (nothing hidden)

## Context

ADR-0010 decided that a workload may run on another class when its own has no room, but only on terms
the user chose, and always said. Its data model was built (`fallback`, `fallback_after_s`, `placed_class`),
but the controller placed only on the requested class, and the launch form had no opt-in: an option the
controller ignored would have been a silent fallback (rule 10). Building it raises questions ADR-0010
left open.

- **Limits.** Quotas are per class (ADR-0030). If a waiting workload held its requested class's quota
  and then ran on a fallback, a team could use classes past their limits by listing them as fallbacks.
- **Usage.** Metering accounted every hour of a workload under its current placement. Once a restart
  can put it on another class or machine, an hour split between two placements, or accounted after it
  moved, would be counted against the wrong class, and would tell the wrong machine's owner about it.
- **Starvation.** ADR-0010 requires that freed GPUs go to workloads that asked for them first.
- **What "cpu" means.** CPU classes now exist (`cpu-2c-8g`, `cpu-4c-16g`, …), with their own sizes.

ADR-0010's part C also asked for `Idempotency-Key` on `POST`, and `Retry-After` on every 503, so the
CLI and SDKs can retry safely. The `idempotency_keys` table has existed, unused, since migration 00003.

## Decision

**Fallbacks are a list of classes the user names.** `fallback` is up to 4 classes, in order, none the
requested one; CPU classes are named like any other (there's no bare `cpu`). Each must be visible to the
team and launchable with the workload's image, kind, and region; an endpoint's fallbacks must load the
same model format, since it has one model. `fallback_after` is a duration from 0 to 24 hours, in whole
seconds, and needs a fallback. The launch form's **If it's busy** section, `einsora launch -fallback
a,b -fallback-after 10m`, and the API all take them, and every workload shows them.

**Admission has two rounds.** First, every waiting workload tries its own class, first in, first out,
with backfill, as before. Then those that didn't fit, in the same order, try their fallbacks, if
they've waited `fallback_after` since they began waiting. So a fallback only gets room no workload
asked for in that pass. Each fallback is tried in order: the launch rules again, then **the team's and
the creator's limits for that class**, then room. The limits are checked again in the transaction that
places it. The first that passes is used, and its admission says so, with why:
`admitted: 1 × a100-80gb; on a fallback it accepted, as l40s-48gb had no room for 10m0s`. If none
passes, the timeline notes each one's reason from a fixed vocabulary (`a100-80gb has no room`,
`cpu-4c-16g would take the team or its creator past their cpu-4c-16g limit`), once until it changes,
never with counts. A workload that waits for its fallbacks says when it will use them.

**Quota follows what runs.** A workload holding capacity counts against the limits of its placed
class; a waiting one, against its requested class. The stores' `SetPlacement` refuses any class the
workload neither asked for nor listed.

**Usage follows each placement.** Every timeline event records the attempt, placed class, and machine
the workload had then. Metering takes each metered interval's placement from the event that opened it,
and writes a record per hour **and attempt** (the key is now `(workload_id, period_start, attempt)`).
Events and records from before migration 00017 count as attempt 0, as their records were, so nothing
is counted twice; their hours are on the class the workload asked for (nothing ran on another before
fallbacks) and its current machine, as before.

**`Idempotency-Key`**, as in the IETF's draft (and Stripe): `POST /v1/workloads`, `/stop`, and `/start`
take one; their answers hold no secrets, so they can be kept. Any other route refuses it with 400,
rather than ignore it and let a client think it's safe to send again. A key belongs to its team and the
person who sent it. The same key and request get the first answer, with `Idempotent-Replayed: true`,
and nothing runs again (the activity log records the replay as one). The same key on a different
request is `422 idempotency_key_reused`; one still running is `409 idempotency_key_in_use` with
`Retry-After: 1`. A kept answer goes only to someone who can still see its workload: after a change of
role or account, it's refused as for any workload they can't see. Only answers below 400 are kept, so a
failed request can be sent again with its key. Keys last 24 hours; one claimed by a request that never
answered is taken over after 2 minutes, and a claim is identified by when it was made, so the first
request, if it ends late, neither answers for nor releases the one that took it over.

**`Retry-After` on every 503:** `readyz`, the access proxy, endpoints, and the agent listener. The CLI
sends a request again on 502, 503, 504, 429, or a lost connection, waiting a random time up to a
doubling bound (0.5 s to 8 s, 4 attempts) and never less than `Retry-After`; it gives up at once when
told to wait more than 10 seconds. It sends again only what's safe to: reads, `PUT`, `DELETE`, and
`POST`s with a key. `launch`, `stop`, and `start` send one.

## Consequences

- No class is used without the user listing it, and every use is in the timeline, the workload's
  `placed_class`, usage, and the `X-Einsora-Fallback` header on endpoint answers (rule 10).
- Limits can't be worked around with fallbacks. A team needs a quota for a class to fall back to it;
  without one, the timeline says the fallback would pass its limit.
- An hour split between placements is two usage records, each for what ran. Exports and the events
  API show each event's placement and each record's attempt.
- **Not moved back yet.** A workload on a fallback stays there until it stops. ADR-0010 wants an
  endpoint moved back automatically when its class frees, and the dashboard to offer "restart on GPU"
  for notebooks and VMs: that's a roadmap item of its own.
- **Not exactly once.** A key is claimed in one transaction and the request runs in its own. If the
  server dies after the request committed but before its answer was kept, a retry more than 2 minutes
  later runs it again. Stripe accepts the same gap; closing it would mean running every request in
  the claim's transaction.
- A replay is answered from the store; a key's answer is at most 64 KiB, or it isn't kept.
- Revisit if fallbacks need to span regions (then ADR-0009's opt-in applies) or machines owned by
  others (ADR-0014).

## Alternatives considered

- **A bare `cpu` entry, letting the controller pick the size:** a hidden choice of size, and so of
  limits and usage; naming the class keeps it the user's.
- **Fallbacks in the same round as requested classes:** simpler, but a fallback could take the last
  GPU from a workload that asked for that class, against ADR-0010.
- **Counting a fallback against the requested class's quota:** lets a team past a class's limit.
- **Ignoring `Idempotency-Key` where it isn't supported:** common, but a client would believe its
  request was safe to send again when it wasn't.
- **Keeping error answers too (as Stripe does):** a request refused for a limit could never be sent
  again with its key once the limit allows it; nothing worth replaying changed.
