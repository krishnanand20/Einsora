# 0043. Run a Lab on Postgres, with one control plane

- **Status:** Proposed (roadmap Phase 2, "Postgres option for larger Labs": built)
- **Date:** 2026-12-20
- **Deciders:** Krishnanand
- **Builds on:** ADR-0012 (profiles: a Lab on SQLite or Postgres), ADR-0016 (one controller leads a region), ADR-0027 (agent enrollment), ADR-0041 (moving up to Postgres by backup and restore)
- **Amends:** ADR-0027 (networked agents ran only with SQLite) and ADR-0016 (the agent backend ran only with SQLite)

## Context

ADR-0012 says a larger Lab, or one with many people working at once, should use Postgres: SQLite
writes one transaction at a time. But the agent backend refused Postgres, because a second control
plane on another host would see only its own machine's agent, and ADR-0027 kept machines that join over the
network on SQLite "until routing to the regional leader is implemented and verified". `einsora up`
runs the agent backend, so a Lab could not run on Postgres at all, and the backup runbook's "move up to
Postgres" step (ADR-0041) was refused at startup. Two more gaps: `einsora up` and `einsora setup` never
migrated Postgres (SQLite migrates itself when it opens), and a machine's files (its `machine-id`, its
drivers' state, the agent CA) were found only beside a SQLite database.

## Decision

- **A Lab runs on Postgres, with one control plane.** The agent backend and network enrollment accept
  Postgres. Nothing else changes: the agent listener runs only while its process leads the region, and
  a leader that loses its lease stops. The agent CA stays in a private local directory, so once
  machines have joined, a control plane with the listener on another host, without it, refuses to
  start. Machines reach the control plane at `EINSORA_AGENT_URL` alone, so a Lab has one
  control-plane machine; failover between hosts is the Datacenter profile's.
- **`einsora up` and `einsora setup` migrate Postgres when they start**, under goose's Postgres advisory
  lock, so processes that start together migrate it once between them. The Datacenter keeps its
  separate `einsora migrate` job.
- **A database from a newer einsora is refused**, not run on: by `up` and `setup` on Postgres, and by
  anything that opens a SQLite file to use it (one machine owns it). `einsora backup` already refused
  a schema it doesn't know. The Datacenter's migrate job doesn't refuse, so a rollback isn't blocked;
  its rollout decides.
- **A machine's files go where they were.** With Postgres, `machine-id`, the drivers' state, and
  `agent-ca/<region>` default to `einsora up`'s data directory (`EINSORA_DATA_DIR`, or this OS's usual
  place), where a Solo install that moved up already has them. `EINSORA_AGENT_STATE_DIR` and
  `EINSORA_AGENT_CA_DIR` still override.
- **Native workloads can't read a Postgres password**: `~/.pgpass`, `~/.pg_service.conf`, and the
  launchd definition (which holds `einsora service -env` values) join the sandbox's denied files.

## Consequences

- Moving up is backup, restore into Postgres, and `einsora up` with `EINSORA_DATABASE_URL`; nothing
  else to set when the SQLite database was in the data directory.
- The Postgres tests cover migrating together, the newer-database refusal, `einsora setup`, and
  network enrollment end to end; `make load-test-pg` runs the load tests on Postgres, and CI runs both
  on every push.
- Pool size comes from the URL (`pool_max_conns`); pgx's default is the larger of 4 and the CPU count.
- Revisit for a highly available Lab: agents would need a URL that follows the leader, and every
  control plane the same CA from before the first machine joins (before then, each makes its own).

## Alternatives considered

- **Route agents to the leader from every control plane:** high availability for a Lab, at the cost of
  a proxy between control planes; the Datacenter profile already has a way to run several.
- **Keep Labs on SQLite:** simpler, but ADR-0012's advice for larger Labs could not be followed.
- **Migrate Postgres at every start, Datacenter included:** a rollback would run an older migrate job
  against a newer schema; its rollout, not the binary, should decide.
