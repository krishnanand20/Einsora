# 0047. Run Linux VMs on Macs with Apple's Virtualization framework

- **Status:** Proposed (roadmap Phase 2; Linux VMs built, and booted on an M3 Pro; macOS guests are a later step)
- **Date:** 2026-12-27
- **Deciders:** Krishnanand
- **Builds on:** ADR-0013 (drivers), ADR-0014 (protecting hosts), ADR-0045 (VMs on Linux), ADR-0046 (SSH into VMs)

## Context

On a Mac, everything runs natively today (`macos-native`), which is weak isolation: only the machine's
owner may use it. An invited team can't run anything there, and nobody can launch a VM on a Mac.
ADR-0013 chose Apple's Virtualization framework for this, as the `macos-vz` driver. This ADR says how.

What's in the way:

- The framework has only Swift and Objective-C interfaces, and `einsora` is Go without CGO (rule 11).
- A program needs Apple's virtualization entitlement to use it. An ad hoc signature can carry that one,
  with no Apple developer account (checked on macOS 27.3: the same program is refused without it).
- The framework's own NAT puts a guest on a network with the Mac, from where it reaches the Mac's services and
  the LAN: a test guest connected to the Mac's AirPlay receiver and to the router's web page, with the Mac's
  firewall on. Only the system's packet filter could stop that, and changing it needs root, which Einsora never has.
- The framework reads raw disks, and Ubuntu publishes qcow2.

## Decision

**Linux guests first, on CPU classes.** The driver runs the catalog's `ubuntu-24.04` image, from the same
pinned file as on Linux (arm64), on Apple Silicon with macOS 14 or later. A Linux guest gets no GPU, so it
can share a Mac with a native workload, within the Mac's cores and memory. One on the Mac's GPU reserves nearly
all the memory that Einsora uses, so on most Macs a VM waits for it to stop. macOS guests, with Metal, are a
later step: each needs a 15 GB system image and Apple's setup. The limit of two per Mac is the macOS
licence's, so placement will count only macOS guests.

**A Swift helper, `einsora-vz`, inside the `einsora` binary.** It does what only Swift can: it has macOS build
and run the VM it's given on its standard input, and hands over connections to the guest's vsock port 22. It
decides nothing. It's compiled and signed when `einsora` is built for macOS, embedded like the dashboard, and
written to the driver's private directory, where it's checked by SHA-256 before each start. Installing
`einsora` stays one file. A build without the helper has no `macos-vz` driver, and says so in its log.

**Two processes per VM, which the agent starts and gives everything they need, already open.** The helper, and a
supervisor: `einsora` itself, which carries the guest's network, serves its `sshd`, and shuts it down. Both
outlive the agent, as native workloads do. The agent records them before the helper gets its VM, so a restarted
agent finds every VM. If either ends, so does the VM, and it's reported stopped or failed, never as running.
The helper holds a lock, and macOS one on the disk; the agent starts nothing until it can take both. So a disk
never has two VMs, whatever an agent that crashed forgot to write down.

**Each has a macOS sandbox of its own, which denies whatever it doesn't list.**

- The *supervisor* reads what the guest sends, so its sandbox is what's left if a guest breaks it. It confines
  itself before it reads anything: a process that `sandbox-exec` starts can't be kept from reading other
  processes' environments. After that it can open IPv4 connections, though none to the Mac itself, ask DNS servers
  anywhere, and read `/etc/resolv.conf`. It can open no other file, start no program, ask no system service,
  listen nowhere, and signal nobody. It asks for the Mac's networks on sockets it opened before.
- The *helper* gets nothing the guest sends. It may use macOS's virtualization service, read the seed, and write
  the VM's own directory, which has only its disk and boot settings. It has no network.
- The *VM* runs in a process of Apple's, in a sandbox of Apple's, as every program's VMs do. Ours don't cover it.

**The guest's network ends in the supervisor.** It gets the guest's Ethernet frames over a socket pair, and a
network stack in user space (gVisor's, in pure Go) answers them: ARP, DNS, and a new connection from the Mac for
each TCP or UDP one the guest opens. The guest's one address comes with its cloud-init seed, so there's no DHCP.
Frames from any other address are dropped, and so is all IPv6. Before connecting, the supervisor checks the
address by the same rules as on Linux: private, link-local, carrier, multicast, and reserved ranges are refused,
and so are loopback, the Mac's own addresses, the networks it's on, public ones too, and its gateways, as they are at
that moment. If those can't be listed, nothing connects. The guest can reach no vsock port on the Mac
either. There's no rule in the system's firewall to get wrong, and nothing needs root.

**DNS is asked and answered anew.** The Mac's resolvers get a fresh question with only the name and type the guest
asked for, and only lookups of ordinary types. The guest gets only the records it asked for. A name with a private
address doesn't exist for it, nor do names in zones meant for local networks (`.local`, `.lan`, `home.arpa`, and others).

**A guest can't use up the Mac.** It may have 1,024 connections open, 256 of them UDP (DNS aside). Data that one side
sends and the other doesn't take has to wait on the Mac: at most 384 KiB per connection in the supervisor, and the rest
in the memory that macOS sets aside for all programs' connections (512 MiB on a Mac with 32 GB or more, 128 MiB with 8).
All VMs together get half of that, each by its CPUs. The supervisor adds up what its connections really take up there,
since small packets take four times their size, and resets the ones with the most when it's past the VM's share. It
does so 10 times a second, or 50 with many connections, so for a moment there can be more, the more the faster the
link: with 600-byte packets arriving at 1 Gbit/s, a share of 46 MiB peaked at 73, and with no limit but the Mac's own
speed, at 313. A connection counts until its last data is delivered, or for two minutes. Not counted: the buffers of
the guest's network link (2 MiB of frames each way), and data that arrived ahead of a gap, which macOS's published
source drops when its network memory runs low.

**SSH, disks, and lifecycle as for `libvirt`.** The same cloud-init seed serves `sshd` on vsock, and the
supervisor serves it on a private Unix socket, so `einsora ssh` works unchanged and no port opens. An image is
converted to a raw file once (`go-qcow2reader`), and each VM's disk is a copy-on-write clone of it (APFS), no
larger than the image's `root_disk_gib`. Preparing runs in the background; stopping asks the guest first and
turns it off after a minute; a missing disk is reported, never replaced. The VM gets a disk, its seed, a network
card, vsock, and a random number source: no graphics, sound, USB, clipboard, or shared folders.

**Shared code moves, and isn't copied.** The seed, the pinned images, and the list of blocked networks leave the
`libvirt` package for one both drivers use.

## Consequences

- Invited teams can use a Mac, and a Mac owner gets Linux VMs with nothing else to install.
- Two new dependencies, for macOS builds only: gVisor's network stack (Apache 2.0; about 2.4 MB in the
  binary) and `go-qcow2reader` (Apache 2.0).
- Building `einsora` for macOS with this driver needs a Mac with Apple's command line tools. Releases get a
  macOS job that builds the helper for the rest of the release; Homebrew, which builds on a Mac, compiles it there.
- All the guest's traffic passes through a user-space process. On an M3 Pro it carries about 4 Gbit/s each way,
  where the system's NAT carries 33 into the guest and 92 out of it: enough for nearly any internet connection.
  `ping` to the internet doesn't work, since only TCP and UDP are carried.
- **What a guest still reaches:** the router's own address on the internet, which the Mac can't know. There it finds
  what anyone on the internet does, but some routers answer their own network more freely, and send a
  connection for a forwarded port back into it.
- **What a guest that broke its supervisor could do:** connect to the Mac's neighbours, since the sandbox can't tell
  them from the internet; send UDP to multicast and broadcast addresses, which may reach programs on the Mac that listen
  for it; and use memory and CPU time as any process can. The Mac's files, processes, and other ports, and the other
  VMs, stay out of its reach.
- One connection has at most a 32nd of the VM's share waiting each way (1.5 MiB for 2 CPUs of an M3 Pro), so from a server
  100 ms away it gets at most about 120 Mbit/s. Several at once get more.
- A guest can learn some names on the Mac's networks, and their IPv6 addresses, which it can't connect to, if the DNS
  server there also knows private names in public zones.
- VMs' disks take only the space they've written, so together they can promise more than the Mac has. No new one
  starts with less than 5 GiB free, but those that run can fill the disk.
- The helper can see which programs run on the Mac, and their environments. Nothing of the guest's reaches it.
- The guest's connections come from the Mac owner's account, so a firewall on the Mac applies to them, and so
  does a VPN: a guest reaches any public address that the VPN opens to the Mac.
- An idle VM's two processes use about 36 MB of memory between them, and no measurable CPU time. A guest that
  opens every connection it may and takes no data can bring its supervisor to about 600 MB.
- macOS has marked its sandbox functions deprecated for years, though its own programs rely on them.
  `macos-native` needs them too. If Apple removes them, VMs don't start; they never run without.
- macOS now and then breaks a socket that's passed between processes if the sender closes its copy before it
  arrives (7,039 of 1.2 million in a test). The helper keeps its copy until the supervisor says it has it.
- GitHub's Mac runners are VMs that can't start others, so CI tests the driver against a fake helper, and
  compiles the real one. Booting a VM, and attacking its isolation as on Linux, is a test run by hand on a Mac
  ([runbook](../runbooks/00-quickstart.md#run-a-vm-on-a-mac)).
- A sleeping Mac pauses its VMs, as it does everything else on it.

## Alternatives considered

- **The framework's NAT, with packet filter rules:** needs root, changes the owner's firewall, and a mistake or
  another program's rules would open the LAN without a sign.
- **Bridged networking:** puts the guest on the LAN itself, and its entitlement needs Apple's approval.
- **One process per VM, or the supervisor starting the helper:** simpler, but what reads the guest's packets could
  then also start programs and open files.
- **Go bindings to the framework (`Code-Hex/vz`):** well tested, but they need CGO, which ends cross-compiling.
- **QEMU with Apple's hypervisor:** another program to install and keep updated, and its user-mode network
  reaches the Mac and LAN too.
- **Lima, or Apple's `container`, underneath:** each brings its own network and lifecycle, made for the Mac's
  owner, not for guests they don't trust. `container` is the plan for notebooks and endpoints (`macos-container`).
- **The helper as a second installed file:** one more thing for each package to carry, and to be missing or out of date.
