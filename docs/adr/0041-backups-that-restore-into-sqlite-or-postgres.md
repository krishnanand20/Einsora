# 0041. Backups that restore into SQLite or Postgres

- **Status:** Proposed (roadmap Phase 2, "`einsora backup` and `restore`, portable between SQLite and Postgres": built)
- **Date:** 2026-12-19
- **Deciders:** Krishnanand
- **Builds on:** ADR-0012 (profiles: moving up is a backup and restore), ADR-0015 (`einsora backup` and `restore` replace export and import), ADR-0027 (the agent CA)

## Context

Everything Einsora knows is in its store: teams, accounts, workloads and their timelines, usage, the
activity log, and workload output. For Solo and Lab, that's one SQLite file, or a Postgres database
for a larger Lab. A disk that fails takes all of it. The product spec lists `einsora backup` for
Solo, and ADR-0012 and ADR-0015 promise that moving up a profile, from SQLite to Postgres, is a
backup and a restore, not a rebuild. Neither existed.

Copying the SQLite file while Einsora runs can catch it halfway through a write, and works only for
SQLite. `pg_dump` works only for Postgres, and needs its own tools installed. Neither moves data
between the two.

## Decision

**`einsora backup` writes everything in the store to one file, and `einsora restore` loads it into
an empty SQLite or Postgres database**, whichever the backup came from.

- **While Einsora runs:** a backup reads one consistent snapshot, the standard way for each store.
  SQLite uses a read transaction on a connection of its own, which in WAL mode doesn't block the
  server's writes. Postgres uses a repeatable-read, read-only transaction, as `pg_dump` does.
- **One file:** a zip, readable by its owner only, created new and never over another file
  (`einsora-backup-<time>.zip`, or `-o file`, or `-o -` for stdout, to pipe into encryption or
  another machine). It holds one JSON Lines file per table, and a manifest: the format
  (`einsora-backup/1`), the Einsora version and schema version that made it, the store it came
  from, each table's columns and their types, and each table's row count and SHA-256. A zip's
  directory comes last, so a backup cut short can't be read at all, rather than restored in part.
- **Values in one form for both databases:** text, UUIDs, times in RFC 3339 UTC, JSON as its compact
  text, bytes in base64, integers and booleans as JSON. Text that isn't valid UTF-8 is refused, not
  changed: JSON would replace it, and Postgres can't hold it.
- **Left out, and listed in the manifest:** sessions (everyone signs in again), one-time access
  tickets, idempotency keys (a day's replay cache), and leases (which controller leads). So is the
  agent CA's private key ([ADR-0027](0027-agent-enrollment-and-credentials.md)). Keys stay out of
  data backups, as Kubernetes' certificates and GitLab's secrets file do. The command says where the
  CA is and that it must be copied separately, or machines enrolled over the network enroll again.
- **Restoring only into an empty database:** one with any data, or a newer schema, is refused. In order, a restore:
  1. checks every table's file against the manifest, and that the manifest restores none of the
     tables backups leave out, claims to leave out no other, and gives each column this version's
     type. A checksum shows a file is whole, not who made it, so a backup edited and resealed
     can't plant a session this way;
  2. checks the database holds no data, before anything changes it, migrations' own table included;
  3. migrates it to the backup's schema version, and checks that the backup's tables, with those
     it left out, are exactly that version's, each with exactly its columns;
  4. loads every table in **one transaction**, checking each file again. It first keeps anyone
     else from writing (SQLite's transaction holds its write lock; Postgres's locks every table it
     loads in `EXCLUSIVE` mode, which lets others read, waiting at most 15 seconds for writers to
     finish, as SQLite does) and counts every table again, so nothing a server wrote meanwhile can
     mix with the restore;
  5. migrates up to this Einsora's version. Migrations repair data as they go (00002 and 00003
     do), so an older backup is upgraded exactly as an older database is.

  A backup from a newer Einsora is refused. One that fails a check writes no data: at most, an
  empty database is left at the backup's schema version. `einsora restore` checks the file before
  it opens the database, so a bad file doesn't even create a SQLite file.
- **Order:** tables load after those they refer to. A replica refers to its endpoint, and one
  taking another's place to that one, in the same table, so those references are checked at the
  commit: Postgres's two become `DEFERRABLE INITIALLY IMMEDIATE` (migration 00021; every other write
  still checks them at once), and SQLite uses `PRAGMA defer_foreign_keys`. Postgres's serial ids
  move on past the largest restored.
- **Only the machine's operator:** both commands run on the server, with its database settings (or
  Solo's, as `einsora setup` does). There's no API for them: a backup holds every team's data.

## Consequences

- New package `internal/store/backup` holds the format; each store has a source and a target for it.
  `backup.Tables` lists every table a backup holds, with its columns' types; `backup.Skips` those it
  leaves out, and why. Tests fail if a table or column is in neither, if a type doesn't match how
  SQLite declares the column, or if a table loads before one it refers to.
- A fixture fills every column of every table, including text that needs escaping, bytes, a count
  of 2⁴⁰, gaps in serial ids, and replicas whose ids sort before their endpoint's. Backing up what
  was restored gives the same files, byte for byte: through SQLite, and in CI from SQLite to
  Postgres and back. Damaged, cut-short, tampered, and newer backups are refused before the
  database is touched, and so is a database that isn't empty, even one on an older schema a restore
  would otherwise migrate. Backups edited and resealed to restore sessions, to leave out a table or
  a column, or to change a column's type are refused with no data written.
- A backup holds every team's workloads, logs, and usage, and password hashes (argon2id) and token
  hashes (SHA-256 of random tokens). It's as sensitive as the machine, as ADR-0014's host already is.
  Nothing records in a team's activity log that a backup was made: it isn't a team's action.
- **Regions** ([ADR-0009](0009-regions-global-control-plane-regional-cells.md)): the store is already
  shared by every region, and a backup copies it whole. Workloads' own data, which stays in its
  region, isn't in it. Where the file goes is the operator's choice, as with the store itself.
- Restoring an older backup brings back what was true then: tokens, keys, and invites revoked
  since work again, and usage since is missing. The command says so.
- Workloads running when the backup was made are accounted as running until the controller finds
  out otherwise, as after any time the control plane was down (correcting that is on the roadmap).
- New rows are numbered after the largest id restored, in both databases. Output trimmed before the
  backup may leave lower ids than its old counter, so a client following output across a restore
  should start again.
- Moving to Postgres keeps times to the microsecond (SQLite keeps nanoseconds) and stores JSON as
  `jsonb`, which orders keys its own way; neither changes what Einsora reads. Text holding a NUL
  character can't go into Postgres, and the restore fails rather than change it.
- Workloads that were running when the backup was made are reconciled as usual once Einsora starts
  on the restored database: their machines' agents report what actually runs, and one whose machine
  doesn't come back waits, then fails as any does on a machine offline too long, saying so.
- Backups aren't scheduled or encrypted by Einsora. A timer (launchd, systemd, cron) and `-o -`
  into an encryption tool do both; the runbook shows how.

## Alternatives considered

- **Copying the SQLite file, or `VACUUM INTO`:** consistent, but SQLite only, so it can't move a
  Solo install to Postgres.
- **`pg_dump` and `sqlite3 .dump`:** SQL for one database each, and they need those tools installed.
- **A backup that refuses any other schema version (as GitLab's does):** simpler, but an upgrade
  would orphan every backup made before it.
- **Including the agent CA, or encrypting the backup with a passphrase:** keeps everything in one
  file, but a backup handled carelessly would then hand out the key that lets machines join, and
  passphrases need managing. Both can be added later if users ask.
- **A backup endpoint in the API:** convenient from the dashboard, but it would put every team's
  data behind one HTTP request. The operator has the machine.
