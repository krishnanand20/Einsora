# 0044. Give each NVIDIA GPU and Mac an agent detects a class, matched by its memory

- **Status:** Proposed (roadmap Phase 1, step 15: built)
- **Date:** 2026-12-20
- **Deciders:** Krishnanand
- **Builds on:** ADR-0010 (classes, and CPU classes), ADR-0013 (Apple classes by unified memory), ADR-0016 (placement, and agents checking again), ADR-0030 (limits per class)

## Context

A GPU runs workloads only if a catalog class claims it. NVIDIA classes list exact model names, and the
Solo and Lab catalog lists three (L40S, A100 80GB PCIe, and RTX 4090), so every other NVIDIA card, most
GeForce cards among them, gets no class: its machine offers only CPU. Apple classes match by unified
memory, from 16 GB, so a Mac with 8 GB gets none. Windows PCs (Phase 3) mostly have GeForce cards.

Two more gaps stop a detected GPU from working. Class sizes were a server's: the RTX 4090 class asks
for 48 GiB of memory per GPU, and an agent offers three quarters of its machine's memory, so a 4090 in a
32 GB PC never runs. And a team gets a limit for each class only when it's made: for a class added to
the catalog later, every existing team's limit is 0, which refuses every launch.

## Decision

- **Classes by memory.** A class with `any_model: true` (NVIDIA or AMD) takes any device of its
  accelerator whose model no class offered in the region lists: the largest such class whose `vram_gb`
  the device's memory reaches, as a Mac's GPU matches the Apple classes. Memory is nominal, so a device
  reaches a class within 7% below it: nvidia-smi reports 8188 MiB for an 8 GB card, and ECC keeps a
  sixteenth of a datacenter card's (an L40S reports about 46068 MiB of 48 GB). These classes run only
  on node agents, so they take no Kubernetes fields, and no `models`.
- **The Solo and Lab catalog** has NVIDIA classes at 4, 6, 8, 12, 16, 24, 32, 48, 80, and 96 GB
  (`nvidia-12gb`), and `apple-silicon-8gb`. A workload gets the whole device, so a 10 GB card, in the
  8 GB class, gives all 10. Below 4 GB there's no class: nothing worth running fits.
- **For trusted teams** (`internal_only`), as the RTX 4090 and Apple classes are. An invited team
  needs strong isolation, which for a GPU on an agent means the VM drivers (Phase 2), and NVIDIA's
  GeForce driver licence has excluded datacenter use. Revisit with `libvirt`.
- **Sized for the machines that have them.** A unit's CPUs and memory fit in what an agent offers of a
  typical machine with that GPU: three quarters of the memory the OS reports, which on Linux is about
  4% under what's installed, so a 16 GB PC offers about 11.5 GiB and a 32 GB one about 23 GiB. So
  4 vCPUs and 8 GiB for 12 GB, 10 GiB for 16 GB, 6 vCPUs and 16 GiB for 24 GB, 20 GiB for 32 GB, and
  12 and 64 GiB for 80 GB (a server with 128 GB). A test pins each class to its machine. This catalog's
  RTX 4090, L40S, and A100 classes take the sizes of their memory's class. Running work keeps its size
  until it next starts. The Datacenter's catalog (`deploy/catalog.yaml`) doesn't change.
- **Agents told which GPUs.** For a class by memory, the hub sends the models of that machine's devices
  in the class as `device_models`, so the agent's check and the docker driver's choice of GPUs work
  unchanged. The protocol doesn't change.
- **Limits for classes added later.** When the API starts, a team without a limit for a class in the
  catalog gets one: its largest limit for a class like it, of the same accelerator and offered to the
  same teams (`internal_only` or not), with that limit's cap per person (the strictest, between equal
  limits); with no class like it, 0, for the owner to raise. A limit is never inferred from another
  kind of class: the new NVIDIA classes copy the RTX 4090's limit, not the L40S's, so a team refused
  the 4090 gets no other consumer card, and a team with only Apple limits gets no NVIDIA ones. A
  limit that exists never changes: a new store method, `AddQuota`, adds one only where there's none,
  so two API servers starting at once, or an owner changing a limit meanwhile, can't race it. A team with no limits is left alone. Teams made
  through the API already have a limit for every class; the dev seed's teams now get an explicit 0 for
  the classes they aren't given, so the fill leaves them as they are. The operator's log says what it
  added; `einsora quotas` shows it.

## Consequences

- Every NVIDIA GPU with 4 GB or more and every Apple Silicon Mac runs notebooks and endpoints, with
  nothing to configure. A workload's class names the memory, not the card; the Machines page shows the
  card.
- Cards of one name with different memory (an RTX 3060 has 8 and 12 GB versions) in one machine: the
  agent chooses GPUs by name, so a workload may get either. Telling them apart needs memory in
  `device_models`.
- A team's limits can now grow without anyone asking, but only for classes it had none for, and only
  to what it already allows for classes like them. It's not in the team's activity log, which records
  requests; this comes from none.
- AMD GPUs take the same classes once agents detect them (Phase 6).

## Alternatives considered

- **A class per model, made from what agents report:** the dashboard would name each card, but classes
  would come from the store instead of the catalog, at every place that reads a class, and each model
  would split capacity, fallbacks, and limits into classes of one or two GPUs.
- **Listing more models in the catalog:** never finished, and a new card does nothing until a release
  names it.
- **No limit for a class means no limit:** a team's limits would silently not apply to new classes.
  Refusing (0) stays the store's answer, and the API's start fills the gaps.
