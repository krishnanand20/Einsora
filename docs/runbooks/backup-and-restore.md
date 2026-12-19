# Back up and restore (Solo and Lab)

> **Status: built** ([ADR-0041](../adr/0041-backups-that-restore-into-sqlite-or-postgres.md)). For the
> Datacenter profile's Postgres, use its own backups ([storage](../architecture/storage.md#durability-and-backups)).

`einsora backup` copies everything in Einsora's database into one file while Einsora runs.
`einsora restore` loads that file into an empty database: SQLite or Postgres, whichever it came
from. That's also how a Solo install moves up to Postgres for a larger Lab.

Run both on the machine that runs Einsora, as the user that runs it. Without
`EINSORA_DATABASE_URL`, they use the database `einsora up` uses, in its data directory
(`EINSORA_DATA_DIR`, or `~/Library/Application Support/Einsora` on a Mac and
`$XDG_DATA_HOME/einsora` or `~/.local/share/einsora` on Linux). Besides the database
(`einsora.db`), that directory holds this machine's identity (`machine-id`) and the agent CA
(`agent-ca/`), which a backup doesn't.

## What a backup holds

| In it | Not in it |
|---|---|
| Teams, accounts (with password hashes), API tokens and endpoint keys (as hashes), invites, limits | Sign-ins: everyone signs in again after a restore |
| Machines, their enrollments and certificates | The **agent CA's private key**: copy it separately (below) |
| Workloads, their timelines, output, usage, request counts, and the activity log | One-time access tickets, idempotency keys, which controller leads |
| | Workloads' own disks: notebook workspaces, VM disks, the model cache |

A backup holds every team's data: keep it as safe as the machine. Its `manifest.json` lists what
it left out and why.

## 1. Back up

```bash
einsora backup
```

Expected output, and a new file `einsora-backup-<UTC time>.zip` in this directory, readable by you only:

```
Backed up 12 rows from 18 tables to /Users/you/einsora-backup-20261219T161855Z.zip (sqlite, schema version 21).
Left out: sessions, access_tickets, idempotency_keys, leases (its manifest.json says why).
It holds every team's workloads, logs, and usage, and password and token hashes: keep it as safe as this machine.
```

`-o path` names the file. `einsora backup` never replaces a file that exists. `-o -` writes the
backup to stdout, to encrypt it on its way out:

```bash
einsora backup -o - | gpg --symmetric --cipher-algo AES256 -o einsora-backup.zip.gpg
```

To check a backup: `unzip -l einsora-backup-….zip` lists a `manifest.json` and one
`tables/<table>.jsonl` for each table, and `unzip -p einsora-backup-….zip manifest.json | head`
shows when and from what it was made. A file cut short won't open at all.

**On a schedule:** Einsora doesn't schedule backups. A cron line, for example, makes one every
night at 03:00 (`%` must be escaped in crontab), and nothing removes old ones:

```
0 3 * * * /usr/local/bin/einsora backup -o "$HOME/Backups/einsora-$(date +\%Y\%m\%d).zip"
```

Keep copies off the machine: a backup on the same disk is lost with it.

## 2. Copy the agent CA (Labs with machines enrolled over the network)

If the backup said `Not in it: the agent CA in <dir>`, copy that directory somewhere as safe as
the backup, once. It holds the private key that machines enrolled over the network trust
([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md)):

```bash
tar -C "<data dir>" -czf einsora-agent-ca.tar.gz agent-ca
```

Without it, a restored Einsora can't prove itself to those machines, and they must enroll again.

## 3. Restore

Restore **before** Einsora runs on the new database: a restore goes only into an empty one.

On a new machine, install Einsora ([quickstart](00-quickstart.md)) but don't run `einsora up`, then:

```bash
einsora restore einsora-backup-20261219T161855Z.zip
```

Expected output:

```
Restored 12 rows to 18 tables in /Users/you/Library/Application Support/Einsora/einsora.db, from a backup made 2026-12-19T16:18:55Z by einsora v0.1.0 (sqlite, schema version 21).
Everyone signs in again. API tokens, endpoint keys, and invites revoked after the backup was made work
again: review them. Changes, logs, and usage since the backup was made aren't in it.
```

If machines were enrolled over the network, it also says where the agent CA must go. Put it back
before Einsora starts (`tar -C "<data dir>" -xzf einsora-agent-ca.tar.gz`), then run `einsora up`.

A backup from an older Einsora is brought up to this one, as an upgrade would. One from a newer
Einsora is refused: restore it with that version or a newer one.

On a new machine, this machine gets an identity of its own. Workloads that ran on the old machine
wait for it, then fail once it has been offline too long, saying so; start them again here.

To restore over an install that's in use on the same machine, stop Einsora (`einsora service
uninstall`, or Ctrl-C), move only its database aside (`einsora.db`, and `einsora.db-wal` and
`einsora.db-shm` if they're there), and restore: the rest of the data directory, this machine's
identity and its workloads' files, stays as it is. Keep the old database until the restored
Einsora works.

## 4. Move up to Postgres (a larger Lab)

1. Back up the Solo install (step 1), and copy its agent CA if it has one (step 2).
2. Create an empty Postgres database and a user that owns it.
3. Restore into it:

   ```bash
   EINSORA_DATABASE_URL='postgres://einsora:…@db-host:5432/einsora' einsora restore einsora-backup-….zip
   ```

   Expected: the same output as step 3, saying `the Postgres database in EINSORA_DATABASE_URL`.
   Postgres keeps times to the microsecond, not the nanosecond, and orders JSON keys its own way;
   neither changes what Einsora shows.
4. Run `einsora up` with that `EINSORA_DATABASE_URL`, as in
   [a Lab on Postgres](lab-agents.md#on-postgres-a-larger-lab). It finds `machine-id` and the agent
   CA in the data directory, where they already are, so this machine keeps its identity and its
   workloads ([ADR-0043](../adr/0043-a-lab-on-postgres.md)). If the SQLite database was somewhere
   else, also set `EINSORA_AGENT_STATE_DIR` to its directory, and `EINSORA_AGENT_CA_DIR` to its
   `agent-ca/<region>`.

Moving back from Postgres to SQLite is the same, the other way round.

## If a restore is refused

No data is written when a restore is refused. At most, an empty database is left prepared at the
backup's schema version, ready for a good copy.

| It says | Meaning | Fix |
|---|---|---|
| `the database isn't empty: … already holds data` | Einsora has run on this database. It's left exactly as it was | Restore into a new database, or move this one aside (step 3) |
| `the database is newer than the backup: it's at schema version N` | A newer Einsora has set up this database, though it may hold nothing | Restore into a new database |
| `the backup doesn't match schema version N`, `which backups leave out`, `which backups don't leave out` | The backup was edited after it was made, even if its checksums match | Use another copy, and find out who changed this one |
| `the backup was made at schema version N by einsora …, newer than this one` | The backup came from a newer Einsora | Install that version or a newer one |
| `not an einsora backup, or one cut short` | The file isn't a backup, or its copy didn't finish | Use another copy |
| `the backup's <table> is damaged` | The file changed after it was made | Use another copy |
