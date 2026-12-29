# Logs and transparency

Einsora keeps detailed logs and lets the person entitled to them read or download all of it.
Nothing is hidden except secrets, and every redaction is reported ([ADR-0015](../adr/0015-logs-and-transparency.md)).

## What you can get, and how

| You are | You can see | CLI | Dashboard | API |
|---|---|---|---|---|
| **A member** | Your workloads, including deleted ones | `einsora workloads -all` | Workloads → **Show deleted** | `GET /v1/workloads?include_deleted=true` |
| **A member** | Your workloads' full timeline: every state change and note, when, why, and by whom | `einsora events <workload>` (`-json` for raw) | Workload page → Timeline | `GET /v1/workloads/{id}/events` |
| **A member** | A complete copy of everything recorded about one of your workloads, including deleted ones | `einsora export <workload> [-o file] [-f]` | Workload page → **Download full log** | `GET /v1/workloads/{id}/export` |
| **A member** | Your workloads' output: stdout and stderr, kept 14 days ([below](#workload-output)) | `einsora logs <workload> [-f]` | Workload page → Output | `GET /v1/workloads/{id}/logs` |
| **A member** | Your usage: hours and GPU-hours by class and region, requests and tokens to your model endpoints per key, and your GPU limits ([ADR-0030](../adr/0030-gpu-limits-and-usage-reports.md)) | `einsora usage [-requests]`, `einsora quotas` | **Usage** | `GET /v1/usage`, `GET /v1/usage/requests`, `GET /v1/quotas` |
| **A team admin** | All of the above for every workload in the team, with who launched each | The same commands | The same pages, with a **By** column | The same calls |
| **A member** | Your own actions: what you did through Einsora, refused ones too, with request IDs ([below](#the-activity-log)) | `einsora activity`, `einsora activity export` | **Activity** | `GET /v1/activity`, `GET /v1/activity/export` |
| **A team admin** | The activity log: everything anyone in the team did ([below](#the-activity-log)) | `einsora activity [-member …]`, `einsora activity export` | **Activity**, **Download log** | `GET /v1/activity`, `GET /v1/activity/export` |
| **An operator** | Every log line from the control plane and agents, at any detail level | `EINSORA_LOG_LEVEL=debug`, `EINSORA_LOG_FILE=/path` | — | — |
| **An operator** | Everything in the store, every team's: workloads, timelines, output, usage, and activity, in a backup ([ADR-0041](../adr/0041-backups-that-restore-into-sqlite-or-postgres.md)) | `einsora backup` on the server | — | — |
| **Anyone with an error** | A request ID that finds the exact log lines | Printed with every CLI error | Shown in error messages | `X-Request-ID` header, `request_id` in error bodies |

A member's view stops at their own workloads: another member's workload, like another team's, is not
found ([ADR-0029](../adr/0029-teams-roles-and-invites.md)). The instance's owner sees any team's, by
acting in it (`EINSORA_TEAM`, or the dashboard's team picker); what they do there is recorded as
theirs in its timelines.

## The activity log

Who did what in a team, through the API ([ADR-0031](../adr/0031-activity-log.md)). Every request
that changes something is recorded, whether it succeeded or was refused, and so are reads that copy a
whole record out (a workload's export, an export of the log), sign-ins, and accepted invites. An
entry says when, who (and with which credential: a browser session, or an API token's name and
prefix), the action (`workload.create`, `member.change`, `quota.change`, …), its target, a short
detail, the HTTP status and error code, and the **request ID**, which finds the operator's log lines
for it.

- **Never recorded:** request bodies, passwords, tokens, or invite links. Fields are cleaned like
  timeline reasons. The caller's address isn't in it: the operator's log has it, under the same
  request ID.
- **Who reads it:** the team's admins, all of it; the instance's owner, any team's, by acting in it
  (and their actions there are in that team's log); a member, their own.
- **Refused requests are bounded:** at most 30 a minute per account in a team; past that, one
  `activity.limited` entry says the rest of that minute's are in the server's log only. Successful
  actions are always recorded. Long fields are cut between characters and marked "… [cut]".
- **It can't be changed:** the table is append-only, like timelines. If recording fails, the
  operator's log says "activity not recorded" with the request ID.
- Failed sign-ins are only in the operator's log: recording them in a team would reveal which emails
  have accounts.
- **A request sent again** with the same `Idempotency-Key` ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md))
  is recorded too, as one: its detail says it was answered as the first time and nothing ran again.
- It's kept until retention is configurable (Phase 5).

## Workload output

What a notebook or model server prints, stdout and stderr, as it printed it
([ADR-0024](../adr/0024-workload-output.md)). The machine's agent sends it to the control plane within a
second or two, whole lines at a time, and the control plane keeps it in its store, for the workload's
owner only.

- **Credentials are removed on the way in**: a value in a URL that may be a credential, such as a
  notebook server's `?token=`, becomes `REDACTED`, as everywhere else. The export lists how many.
  Output is sent in whole lines, so a URL arrives whole; one in a line longer than 256 KiB, or in a
  line printed in parts more than two seconds apart, can be missed.
- **Kept 14 days** (`EINSORA_OUTPUT_RETENTION`), **and up to 64 MiB per workload**
  (`EINSORA_OUTPUT_MAX_MIB`, at most 256); past that, the oldest output goes. Whatever is removed, or never arrived
  from the machine, is said: the API's `notes`, the CLI, the dashboard, and the export all say how much,
  and a note in the output marks where output was lost.
- **Deleted workloads** keep their output until it expires. Deleting one waits until its last output
  has reached the control plane (its status says so meanwhile), so nothing it printed is lost unsaid.
- **Docker output is collected** through the local Engine API into a private spool. Each read covers
  up to 4096 recent records. Docker keeps four 16 MiB files for new workloads. History may already
  have rotated before collection begins, or during a burst/outage; a fixed note marks a missing
  resume anchor, whose original byte count Docker cannot provide. The first line after initial
  collection or a history gap is omitted, through its newline, so a credential suffix cannot leak.
  This can omit a complete first line too; Docker logs and exports always explain the limit.
- **Local files retain about 64 MiB per stream while the agent reads them** ([ADR-0025](../adr/0025-bounded-driver-output.md)).
  Old disk blocks are reclaimed without replacing a running process's open descriptor. The
  retained prefix begins on a line boundary, and exact skipped local bytes are counted as lost.
  Logical file lengths remain large; `du` shows actual disk allocation. Native files can exceed
  the target between polls and grow while the agent is offline. APFS or a Linux filesystem with
  hole-punch support is required; an unsupported filesystem produces an operator error and holds
  deletion for retry. Missing committed logs also block deletion instead of being treated as empty.
- **Not collected:** the inside of VMs (below), and Kubernetes output (Loki, Phase 5). Reading those says so.

```bash
einsora logs lab           # everything kept
einsora logs lab -f        # and new output as it comes, until Ctrl+C
einsora logs lab -json     # one JSON object per piece: id, stream, at, text, redactions
```

`einsora logs` removes terminal escape sequences (colours, titles, cursor movement) before printing,
so output can't control your terminal; `-json` keeps them, escaped. The dashboard shows the most recent
1 MiB and says when it leaves earlier output out; **Download full log** has all of it.

## What the timeline says

Each entry is a state change (`pending → queued`) or a **note**, which records a decision that leaves the
state as it was (`still pending`). Reasons are written for you, from a fixed vocabulary:

| Situation | Example reason |
|---|---|
| You acted, with a local account (the credential is named, never its secret) | `created by you@example.com (API token "laptop" (tsk_Ab3x…))`, `stop requested by you@example.com (browser session)`, `opening in the browser requested by you@example.com (browser session)`, `an SSH connection requested by you@example.com (API token "laptop" (tsk_Ab3x…))` (notes; the server's log has when each SSH connection opened and ended) |
| Waiting for GPUs (trusted tenant: a machine's owner and their team) | `waiting for l40s-48gb capacity: requested 2 GPU(s), 0 free` |
| Waiting for GPUs (invited or community user) | `waiting for l40s-48gb capacity: requested 2 GPU(s), not enough free right now` |
| The runtime refused an action and it's being retried (a note) | `couldn't start it on the runtime; retrying. The operator's log has the details under this workload's ID.` |
| The runtime can't be reached (a note) | `couldn't read its status from the runtime; retrying. …` or `couldn't check for free GPUs on the runtime; retrying. …` |
| Something retrying can't fix | `can't start: GPU class "x" is no longer offered by this installation` |
| A model server that isn't ready | `model server not ready (RevisionFailed)` |
| Placed on a machine (node agents) | `admitted: 1 × apple-silicon-32gb on studio with macos-native`: the class, the machine, and the driver |
| Waiting, with fallbacks it accepts later ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)) | `waiting for l40s-48gb capacity: …; it accepts a100-80gb or cpu-4c-16g after waiting 10m0s` |
| Placed on a fallback you listed | `admitted: 1 × a100-80gb; on a fallback it accepted, as l40s-48gb had no room for 10m0s`, naming any earlier fallback it skipped and why |
| No fallback could be used yet (a note, once until the reasons change) | `none of its fallbacks can be used yet: a100-80gb has no room; cpu-4c-16g would take the team or its creator past their cpu-4c-16g limit; still waiting for l40s-48gb or one of them`. Limits are named, never how much of them others use. |
| Waiting for a machine | `waiting for a machine that can run apple-silicon-32gb to come online`; when the tenant's machines are online but none has a driver for it, `waiting for a machine with a driver that runs notebooks on cpu-4c-16g: none here has one yet`; when one has it but it can't run anything now, such as while libvirt or Docker is stopped, `waiting for a machine that can run VMs on cpu-2c-4g: none here can right now; their logs say why`; or for a VM or notebook that ran before, `waiting for its machine to come online: its disk is there` |
| What it waits for changes while it waits (a note, once per change, after a restart too; new numbers for the same thing, such as how many are free, aren't noted) | `waiting for a machine with a driver that runs notebooks on cpu-2c-4g: none here has one yet`, then, once its machine's Docker driver is ready but full, `waiting for cpu-2c-4g capacity: requested 1 unit(s), 0 free` (invited and community users see `not enough free right now`) |
| The machine is offline (a note, once while it stays offline, whatever else the timeline says in between; again for a stop or delete waiting on it, for a later outage, and at most once more after the controller restarts) | `its machine is offline; waiting for it to reconnect` |
| A running workload on another machine can't be reached, because that machine's relay has been down for 20 seconds; then it's back (notes, once each per outage; a shorter drop, the usual reconnect, isn't noted) | `can't be opened or called right now: its machine's relay connection is down; waiting for it to reconnect`, then `can be opened and called again: its machine's relay connection is back` |
| An endpoint's replica made, or removed by scaling ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)); stop, start, and delete on the endpoint are in each replica's timeline too | `created by you@example.com (browser session), as replica 2 of its endpoint`, `added as replica 3: you@example.com (…) scaled the endpoint to 3 replica(s)`, `removed: you@example.com (…) scaled the endpoint to 1 replica(s)` |
| Restarting on its own ([ADR-0040](../adr/0040-replicas-that-restart-on-their-own.md)): when a failed replica restarts and which restart in a row it is, the restart, one not made (and why), one called off, and one that won't come again | `restarting on its own in 20s (restart 2 of 5 in a row)`, `restarting on its own after it failed (restart 2 of 5 in a row)`, `it isn't restarted on its own: its endpoint is stopped`, `stop requested by you@example.com (…): it won't restart on its own`, `it isn't restarted on its own again: it failed after 5 restarts in a row. Start it to try again` |
| Moving back from a fallback ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)): a replica added to take another's place, the one it replaced removed, the endpoint restarting while another serves, a class with room that a notebook, VM, or lone endpoint isn't moved to on its own (once), a move that would pass a limit (without counts), a move that ended without moving (the endpoint landed on a fallback again, or failed), and a move asked for | `added as replica 3, to take the place of replica 2, which runs on its fallback, cpu-4c-16g: l40s-48gb has room again`, `removed: replica 3 took its place on l40s-48gb, moving it back from its fallback, cpu-4c-16g`, `l40s-48gb has room again: move it back to run there. It isn't moved on its own: it would restart, losing what's in memory`, `move back to l40s-48gb requested by you@example.com (…): it stops on cpu-4c-16g, then starts again, on l40s-48gb if it has room`, `starting again, to run on l40s-48gb`, `removed: the endpoint started again on its fallback, cpu-4c-16g, so its move back is over for now; it's tried again in 10m0s`, `counted among its endpoint's replicas now: the endpoint failed while moving back, so this replica goes on serving` |
| A running workload isn't running normally for 20 seconds or more, such as a VM paused because its machine's disk is full, or that its machine can't check on (its usage is accounted meanwhile, since it holds its machine's memory); then it's over (notes, once each) | `it isn't running normally: its machine's disk is full; it needs space freed there`, `it isn't running normally: it's paused on its machine`, `it isn't running normally: its machine can't check on it right now; the machine's log says why`, then `it's running normally again` |
| What a start is doing, once it takes 10 seconds or more (a note for each step, once an attempt; [ADR-0049](../adr/0049-downloads-dont-count-as-being-stuck.md)) | `preparing its container image on its machine; the first time, this downloads the image`, then `downloading its model to its own machine`, and `loading its validated model on its machine` |
| A restart that goes back to the machine with its download | `admitted: 1 × apple-silicon-32gb on studio with macos-native, served by mlx; it ran there before, so it goes on with what it downloaded` |
| A start that's stuck, or takes more than a day | `it got no further for 30m0s: downloading its model to its own machine`, `not ready after 24h0m0s: downloading its model to its own machine` |
| What the machine's agent reports | A fixed reason for each code it sends, such as `waiting for its machine's GPU to be free` or `it ran out of memory`. An agent's own words never appear; a code the control plane doesn't know reads `its machine reported a problem`. |

A model request that moves from one replica to another isn't in a timeline, which would grow by a line per
request: the operator's log has each failover with its request ID, the replica, and why, and the answer
says which replica gave it (`X-Einsora-Replica`).

Raw runtime messages from Kubernetes, KServe, or agents never appear in a timeline. They can name internal
objects and machines, describe other people's use of the cluster, or echo credentials. The operator's log
keeps them, with credentials redacted, under the workload's ID. Invited and community users don't see free-GPU
counts, because a count would show when other people use the machines.

## The export file

`einsora export <id>` writes a single JSON file (`einsora.workload-export/v1`). The CLI creates it readable by
the owner only (`0600`), never replaces an existing file unless you pass `-f`, and uses the server's suggested
name only if it has the expected shape (`einsora-<name>-<id>.json`). A dashboard download is saved by your
browser, with whatever permissions it uses.

| Field | Contents |
|---|---|
| `format`, `exported_at`, `exported_by` | What this file is, when it was made, and by whom |
| `workload` | The workload as the API shows it, including its state (even `deleted`); while it moves back from a fallback, `replaces` or `restarting`; and an endpoint replica's `restarts` on its own, with `restart_at` while one is scheduled |
| `last_placed_class` | The stored placement. A workload that's waiting again hides it in `workload` (it isn't where the next run will go), so it's kept here. |
| `created_by`, `params` | Who created it, and every input it was created with |
| `events` | The complete timeline, oldest first, each with the `attempt`, `placed_class`, and `machine_id` the workload had then |
| `usage` | Every hourly usage record: seconds, GPU-seconds, the class that actually ran, region, machine, and `attempt` (an hour split between two placements is two records; usage accounting, never money) |
| `output_logs` | All of the workload's kept output: `items` (id, stream, time received, text, and redactions), each stream's `stored_bytes`, `lost_bytes`, `trimmed_bytes`, and `expired_bytes`, `available` (whether its output is collected), and `notes` saying what isn't collected or was removed |
| `replicas` | An endpoint's other replicas, as the API shows them ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)). Each has its own timeline, usage, and export; this lists them, so the endpoint's export says what else ran for it. |
| `redactions` | Every value that was removed, and why. Empty when nothing was redacted. |

## What's redacted, and only that

- **Credentials:** `user:password@` inside URIs, and query or fragment parameters that look like credentials (names containing token, secret, password, signature, credential, auth, session, or key). Each value is replaced with `REDACTED` and listed in `redactions` with the reason. The rest of the value is kept byte for byte, and SSH public keys are kept because they're public.
- **Anything that can't be read reliably** where credentials could be is redacted too, and listed. When a URI's host part has an `@` or a colon, everything between `://` and the last `@` is removed, because an unescaped password can contain `/`, `?`, or `#`. A malformed host or parameter name is removed too. New model URIs that could carry credentials (an `@` anywhere, or a port) are refused when the workload is created.
- **Other tenants' data:** never part of your logs (tenant scoping, 404).
- **Internal error details** in API responses: replaced with a request ID. The operator's log keeps the full error.

Everything else is included.

## What's never collected (and said so)

For privacy, some things are never collected, so they can't be in any log. The product says so wherever it applies, rather than showing nothing:

- **The inside of your VMs.** You have root, so read their logs over SSH. The timeline still shows every step the platform took.
- **Guest workloads on community hosts:** only the driver's own status lines ([observability](observability.md#user-data-in-logs)).
- **Output from runtimes that don't send it yet** (Kubernetes): the export's `output_logs` says so.

## Examples

```bash
$ einsora events 01a16a2a-d622-7d69-94ec-23b0f3327338
TIME (UTC)            CHANGE                  REASON
2026-10-23T19:09:14Z  ∅ → pending             created by dev@acme
2026-10-23T19:09:15Z  pending → provisioning  admitted: 2 × l40s-48gb
2026-10-23T19:09:15Z  provisioning → running  ready

$ einsora export 01a16a2a-d622-7d69-94ec-23b0f3327338
wrote einsora-llm-01a16a2a-d622-7d69-94ec-23b0f3327338.json (1008 bytes)

$ einsora workloads -all       # includes deleted workloads, whose history stays available

$ make dev EINSORA_LOG_LEVEL=debug EINSORA_LOG_FILE=$PWD/einsora.log   # operators: everything, also to a file
```

The CLI reads `EINSORA_API_URL`, `EINSORA_TOKEN`, and `EINSORA_DEV_TENANT`. It refuses to send a token over
plain `http://` to another machine. Use `https://`, or set `EINSORA_INSECURE_HTTP=true` if you trust every
network in between. It never follows redirects, so a token can't be carried somewhere else, and it shows
server error text with control characters removed.

## Request IDs

The server generates an ID for every request and returns it in `X-Request-ID` and in every error body. Give it
to an operator and they can find every log line for that request. Each request's log line also names the tenant
and the person who made it, so an operator can check the ID belongs to you before sharing details. If you send
your own `X-Request-ID`, it's logged as `client_request_id` for correlation and never replaces the server's.

## Where logs live (by profile)

| Stream | Solo and Lab | Datacenter |
|---|---|---|
| Timeline, usage | The store (SQLite or Postgres) | Postgres |
| Workload output | Agents send it to the control plane, which keeps it in the store (built for macos-native and Docker) | Loki (Alloy ships pod logs), read by the API through the log store (planned) |
| System logs | stderr and `EINSORA_LOG_FILE` | stderr, collected by Loki |

The API reads output logs from the log store, never from the runtime directly (rule 1).
