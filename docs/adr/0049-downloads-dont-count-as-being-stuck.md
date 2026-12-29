# 0049. Fail a start when it's stuck, not when it's slow

- **Status:** Proposed (built; an endpoint's download and restart verified live on a Mac, Docker's image pulls against a simulated one so far)
- **Date:** 2026-12-29
- **Deciders:** Krishnanand
- **Builds on:** ADR-0016 (the agent protocol), ADR-0017 and ADR-0022 (model endpoints), ADR-0040 (restarts), ADR-0048 (images)

## Context

A workload that wasn't ready 30 minutes after it was placed failed (`EINSORA_PROVISION_TIMEOUT`), so that nothing holds a
GPU forever. Everything it downloads first counted: its container image, and its model.

- A 40 GB model takes 53 minutes at 100 Mbit/s. vLLM's image (12.5 GB) needs 55 Mbit/s to arrive in time, before any model.
- An endpoint that failed this way restarted on its own, but with its download deleted, so each try started from nothing.
  Such an endpoint never ran, on Macs or on Linux. One that crashed after loading its model downloaded it again, too.
- Meanwhile its timeline said nothing about the download, only, in the end, that it wasn't ready.

## Decision

**The 30 minutes count from the last progress, not from the start.** Progress is a step it hadn't been at (getting the
image, getting the model, checking it, loading it), or more bytes of one than it last said. This is what Kubernetes calls
a progress deadline. **A start still ends after 24 hours,** whatever is reported: an agent isn't trusted to hold a GPU's
place forever.

**Agents report how far a step has come,** in bytes, in a new optional field of each status. Docker says it for images.
For models, the worker passes on what the downloader says has arrived, or what's in its download directory if that's
more. Neither is enough alone: Hugging Face's current downloader keeps hundreds of megabytes in memory before it writes
any (118 MB in 80 seconds at 12 Mbit/s, with nothing on disk), and an older one, as in vLLM's image, doesn't say.

**Old and new versions keep working together.** Both sides refuse fields they don't know, so a control plane says in a
response header that it takes the new one, and an agent sends it only after seeing that.

**What's complete is kept for a restart, on the same machine.** The worker downloads into one directory per model and
revision, inside the workload's own data. While a failed endpoint waits to restart on its own (ADR-0040), its agent keeps
that data instead of deleting it, and its first three restarts in a row go back to that machine if there's room, even
beside another replica; the timeline says so. If it restarts elsewhere, the old machine is told to delete its copy. Every
model is validated again before it's served, and a finished one that no longer matches its checksums is downloaded again.
An endpoint that's stopped, deleted, moving back from a fallback, or out of restarts keeps nothing, as before.

**The timeline says each step that lasts, once:** "downloading its model to its own machine", and so on, from the fixed
reasons that exist already.

## Consequences

- Large models and images start on slow lines. A start that's stuck still fails 30 minutes after it last got further.
- A GPU is held for as long as its workload downloads, up to 24 hours. That isn't accounted as usage, which counts only
  while a workload runs, as today.
- The 24 hours are for each attempt. With five restarts in a row, an agent that only claims to get further could hold a
  GPU's place for about six days, where it could for about three hours before. It's a machine of the team's own, today.
- A download that starts over, as when Docker restarts, counts again from there, within the 24 hours.
- A single 40 GB file still starts over if its worker dies. Models split into parts lose at most the unfinished parts.
- A failed endpoint's model takes disk space while it waits to restart, also while it waits for a free GPU to do so.
- Restarting where the download is means a machine that's the problem is tried up to three times before another.
- After the control plane restarts, it knows no earlier progress, so the 30 minutes start again.
- VM images (600 MB) and the software for workloads on Macs still have to arrive within 30 minutes, which takes about
  3 Mbit/s. An agent from before this change is treated as before, but for each step on its own.

## Alternatives considered

- **A longer limit:** 3 hours would hold a GPU for 3 hours when something is really stuck, and still be too short for some.
- **Not counting downloads at all:** a download that hangs would hold a GPU forever.
- **Turning off the Hugging Face downloader's buffering:** simpler to measure, but slower on fast lines.
- **Downloading before a GPU is reserved:** better for shared machines, but the machine has to be chosen first, and by
  the time the model is there, its GPU may be taken. Worth its own ADR once people share machines (Phase 4).
- **A model cache shared between workloads:** saves more, but ADR-0017 never shares models between workloads, on purpose.
