# 0025. Collect Docker output and reclaim old local log blocks with durable offsets

- **Status:** Proposed (roadmap step 14b)
- **Date:** 2026-11-04
- **Deciders:** Krishnanand
- **Amends:** ADR-0024 (driver files, Docker collection, deletion)

## Context

The output pipeline already accepts agent chunks and serves tenant-scoped logs and exports from the
store. Docker still needs a reader, and native processes append to files that can fill a host disk.
Processes survive control-plane restarts, so replacing a pathname does not move their open stdout
and stderr descriptors. Copy-and-truncate can lose writes or confuse acknowledged offsets.

## Decision

Collect Docker stdout and stderr through the local Engine logs API, checking instance, workload,
and current spec ownership first. Decode bounded non-TTY frames and daemon timestamps. Fetch at
most 4096 recent records in one bounded response. Persist resume anchors per container identity,
including the occurrence count of repeated records; admission numbers are compared for equality,
never assumed to increase. Mirror new bytes outside writable container mounts, with file fsyncs
before the atomic cursor update. After a crash, overwrite an uncommitted tail; a missing or short
committed spool is an error, never expanded into fabricated output. Mirror the previous attempt
before removing its container. New containers use blocking `json-file` logging with four 16 MiB
files, checked in their effective configuration. Existing containers stop for a policy upgrade.

Docker can rotate history while the agent is away or a workload produces a burst. If a saved anchor
is missing, mark the next output with a fixed system note: earlier output may be missing and its
original byte count is unknown. The first collection has the same uncertainty. Discard through the
next newline in each stream after such a gap, even across successive snapshots, so a credential
fragment is never presented without its identifying URI prefix. This may omit the first complete
line too; every Docker logs response and export says so. Gap metadata is bounded: when its index
fills, retire an older local prefix and report that prefix's absolute byte offset as unavailable.

For native files and Docker spools, retain about 64 MiB per stream on the machine while the agent
reads them. Write a durable logical floor before deallocating old filesystem blocks with hole
punching (APFS on macOS, supporting Linux filesystems). Keep the file's inode and logical length:
existing writers continue appending and stream offsets remain valid. Advance the logical floor
through the next newline; if it has no newline yet, keep dropping that incomplete line until it
ends. The agent reports the actual retained offset, and the hub counts the exact skipped bytes as
lost. Preserve native's existing external source IDs across upgrades. Readers reject symlinks,
non-regular files, shared hard links, and non-private output files.

Deletion waits for asynchronous stop to finish before flushing the last output. A read error keeps
its output and workload for retry, with a redacted operator warning, rather than treating the error
as EOF. Only an attempt that provably never started may report absent native files as empty.

## Consequences

- The API, CLI, dashboard, redaction, tenant/region checks, and export use the existing store path;
  no dependency or migration is added. Unknown Docker loss is a note, not a fabricated byte count.
- Docker's daemon buffer and each local stream have bounds. Native reclamation happens during
  agent reads: bursts can exceed the target between polls, and processes surviving an agent outage
  can grow logs until it resumes. Logical file size stays large even after disk blocks are freed;
  `du` shows allocation, while `ls -l` shows logical length.
- Filesystems that cannot punch holes report an operator error and retain the workload on deletion;
  there is no unsafe copy/truncate fallback. Large incomplete retained lines can be discarded to
  protect credential boundaries; their local byte counts are reported as lost.
- Docker's snapshot limit can lose output during sustained bursts. First or missing-anchor snapshots
  intentionally omit their initial line; logs and exports explain this. Live Linux daemon validation
  remains pending on the macOS development host.
- Missing/corrupt committed spools require operator recovery. Keeping data for retry is preferable
  to acknowledging zeros or deleting unreadable output.

## Alternatives considered

- **Read Docker's private log files:** requires daemon-internal host paths and root permissions;
  use the supported Engine API instead.
- **Timestamp-only resume:** repeated timestamps and records require occurrence counts and stable
  container identities; bounded-history gaps still need explicit disclosure.
- **Rename or copy/truncate native files:** surviving writers retain the old descriptor, and writes
  can race truncation. Hole punching preserves descriptor identity and absolute offsets.
- **Pipe output through the agent:** breaks workloads when the agent restarts. A separate durable
  logging supervisor could provide a harder bound later, but adds another process lifecycle.
