# Storage

## Solo and Lab (node agents)

| Data | Where | Notes |
|---|---|---|
| Control plane store | SQLite file in the data directory, or Postgres for larger Labs | `einsora backup` takes a consistent copy while Einsora runs, and `einsora restore` loads it into SQLite or Postgres ([ADR-0041](../adr/0041-backups-that-restore-into-sqlite-or-postgres.md), [runbook](../runbooks/backup-and-restore.md)) |
| Data directory | macOS: `~/Library/Application Support/Einsora`. Linux: `$XDG_DATA_HOME/einsora`, or `~/.local/share/einsora`. `EINSORA_DATA_DIR` chooses another. | Built; `einsora service` runs as the user, so it uses the same one |
| Workload disks (VM disks, notebook workspaces) | Local disk on the machine that runs the workload; on Linux, VM disks are in libvirt's storage pool `einsora` ([ADR-0045](../adr/0045-linux-vms-with-libvirt.md)), and on a Mac in the data directory, cloned from their image ([ADR-0047](../adr/0047-linux-vms-on-macs.md)) | **No replication.** A workload is tied to its machine's disk. |
| Model cache | One per machine, deduplicated by sha256 and shared between workloads | Validated before first use |
| Disk caps | Per workload, and a total for guests on shared machines (ADR-0014) | Built for VMs, whose disks can't outgrow their image's size; planned for the rest |

**Durability:** a Solo or Lab machine's disk is as safe as the machine. Back up the store with
`einsora backup` and keep copies off the machine, copy the agent CA once, separately (a backup
leaves its private key out), and keep anything precious off community hosts. Workloads' own disks
aren't in a backup.

## Datacenter (Kubernetes)

| Need | Phase 5 start | Later | Referenced as |
|---|---|---|---|
| Block (VM disks, notebook dirs, Postgres, Prometheus) | Longhorn | Ceph RBD | StorageClass **`einsora-block`** (cluster-config) |
| Object (models, datasets, backups) | SeaweedFS or Garage ([object-store](../../deploy/platform/object-store/README.md)) | Ceph RGW | S3 endpoint in `einsora-models` |
| Shared filesystem | none | CephFS | future `einsora-shared` |
| Local scratch | `emptyDir` on NVMe | TopoLVM or local-path | future |

The control plane only knows `einsora-block` (`EINSORA_STORAGE_CLASS`), so switching backends changes `deploy/`, not code.

**VM images** are CDI `DataSource`s in `einsora-images`, imported per region. Each VM's root disk is a clone of one.

### Durability and backups

| Data | Protection |
|---|---|
| Postgres (tenants, workloads, events, usage) | WAL archiving plus daily base backups, with monthly restore tests |
| etcd | `k3s etcd-snapshot` to object storage |
| User volumes | Not backed up by default. Snapshots are a later feature. |

**Regions:** every region keeps its own block and object storage, and workload data stays in its
region (ADR-0009). Only the control plane's store is shared across regions.

**Encryption:** volumes aren't encrypted at rest yet, and freed blocks can hold earlier users' data.
The plan is encrypted StorageClasses with per-volume keys.
