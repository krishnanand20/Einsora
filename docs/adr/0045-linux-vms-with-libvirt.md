# 0045. Run VMs on Linux machines with libvirt

- **Status:** Proposed (roadmap Phase 2; CPU VMs built, and booted on arm64 and x86-64)
- **Date:** 2026-12-25
- **Deciders:** Krishnanand
- **Builds on:** ADR-0013 (drivers), ADR-0014 (protecting hosts), ADR-0016 (the agent), ADR-0018 (the Docker driver)

> **Extended 2026-12-26 ([ADR-0046](0046-ssh-into-vms-from-other-computers.md)):** `einsora ssh` logs in to a VM from
> any computer, through the access proxy and the relay: the next step named below.

> **Extended 2026-12-27 ([ADR-0047](0047-linux-vms-on-macs.md)):** Macs run the same VMs, from the same image. The code
> both drivers need moved to `controlplane/internal/agent/drivers/vmguest`.

## Context

An invited team's code may run only behind strong isolation (rule 4), and the Linux agent's one driver,
`docker`, shares the host's kernel. So an invited team can't run anything on a Linux machine, and nobody
can launch a VM outside a datacenter. ADR-0013 chose KVM through libvirt for this. This ADR says how.

A VM alone isn't enough. A guest has root and can send any packet, and the machine is someone's PC on
their home network. By default a libvirt guest reaches the whole LAN and every service on its host.

## Decision

**The system libvirt daemon, over its local socket.** The `libvirt` driver talks to
`/run/libvirt/libvirt-sock` (`EINSORA_LIBVIRT_SOCKET`) with
[go-libvirt](https://github.com/digitalocean/go-libvirt), a pure-Go client. libvirt runs QEMU as a
user of its own, confined per VM by AppArmor or SELinux, so a guest that breaks out of QEMU isn't the
person who runs Einsora. The operator installs libvirt and adds the agent's user to the `libvirt` group.
The driver needs `/dev/kvm`, and refuses to run guests under emulation.

**Everything a VM has is its own:** a libvirt domain, a disk, a cloud-init seed, and a network. They're
named after this installation and the workload, so they can be found again without the driver's state.
The VM gets virtio devices, a serial console for the machine's owner, and nothing else: no graphics, USB,
sound, or shared folders, and no nested virtualization.

**A guest reaches the internet and nothing nearer.** Each VM has a NAT network of its own (a /30), and a
libvirt filter on its interface, applied to every frame before the host's IP stack sees it:

- only ARP and IPv4 pass, and only from the VM's own MAC and IP addresses; all IPv6 is dropped
- DHCP, and DNS to the network's own resolver, which doesn't answer from the host's `/etc/hosts` and
  refuses names that resolve to private addresses
- everything else to private, link-local (cloud metadata), carrier, multicast, and reserved ranges is
  dropped, and so is everything to the networks the host is on and its gateways when their addresses are
  public, as at a university or in a hosting company, followed as they change

This is the same for owners' VMs: one rule to test, and nobody has to remember which VMs are safe.

**SSH goes over vsock, not the network.** cloud-init adds a socket unit to the guest that serves `sshd`
on vsock port 22, and the agent joins it to a private Unix socket on the machine, as the other drivers
do for web servers. No port opens on the host, it works for a VM with no network at all (community
workloads, ADR-0014), and `macos-vz` can do the same. A VM is ready when `sshd` answers there. Reaching
it from other machines, through the relay, is the next step.

**Images are pinned.** A runtime ref names an image in the driver's table: a dated Ubuntu cloud image
per architecture, with its SHA-256. The agent downloads it, checks it, and only then hands it to
libvirt. VMs share it as a read-only base, and each writes to its own qcow2 disk, no larger than the
image's `root_disk_gib` (sent in the desired state). It's the first driver to enforce a disk limit. If
the machine's own disk fills up, QEMU pauses the guest instead of corrupting it, and the driver resumes
it once there's room.

**CPU VMs first.** CPU classes now take VMs, with a new catalog image, `ubuntu-24.04`. GPU passthrough
is its own step: a GPU bound to `vfio-pci` disappears from `nvidia-smi`, and placement counts a
machine's GPUs without knowing which driver can use each one. Until inventory says so, the driver offers
only CPU, rather than a GPU that a container may be holding. It also needs an NVIDIA machine to test on.

**Lifecycle, as for `docker`.** Preparing runs in the background and can be cancelled; state is kept on
disk; a restarted agent finds its running VMs; an attempt never starts twice. Stopping asks the guest to
shut down and turns it off after a minute. A VM shut down from inside has stopped by itself. A missing
disk is reported, never replaced by an empty one.

**When libvirt is away** (stopped, updated, or broken), VMs carry on without it, so they're never reported
gone: their status is that the machine can't check on them, what was asked of them waits, and the machine's
other workloads aren't affected. An agent that starts without a working libvirt still has the driver if
there are VMs here. Until libvirt answers and passes the KVM check again, the driver offers nothing, so no
new VM is placed there; one placed just before waits, for as long as any VM may take to start. A running
VM's timeline says when it isn't running normally (its machine's disk is full, someone paused it there, or
it can't be checked) once that has lasted 20 seconds, and when it's over. Its usage is accounted meanwhile,
since it holds its machine's memory (rule 5).

## Consequences

- An invited team can run VMs on Linux machines enrolled into it. Notebooks and endpoints for invited
  teams still need `macos-container` or a sandboxed container runtime.
- One new dependency, `go-libvirt` (Apache-2.0). libvirt's protocol is large and versioned, and the client
  is generated from libvirt's own definitions.
- Membership of the `libvirt` group is close to root on that machine, as Docker's is. Guests never get it.
- The host can still read a guest's disk and memory, as ADR-0014 says.
- A guest can connect to services that listen on vsock on the host. Linux has no filter for that. Few
  programs do so, mostly guest agents where the host is itself a VM; the runbook says to check.
- A guest can still open enough connections to the internet to fill its host's connection table, which
  slows the whole host's network. libvirt's filters can't limit that on the frame, so the owner stops the
  VM. A limit is needed before community pools (Phase 4).
- The filter knows the networks its host is on, not every one it has a route to: a public range reached
  through a VPN is reachable from guests too. So is the home router at its public address, as from
  anywhere on the internet, and some routers trust it more when it comes from inside.
- Disks are thin, so a machine can promise more than it has. The driver refuses to create a disk with
  under 5 GiB free.

## Alternatives considered

- **`qemu:///session`** (no daemon, no group): QEMU runs as the agent's own user, so an escape reaches
  Einsora's files, and its user-mode network can't be filtered.
- **Running `virsh`:** no dependency, but output meant for people, and no good way to stream an image.
- **The official Go bindings:** need CGO (rule 11).
- **Cloud Hypervisor or Firecracker:** smaller, but we'd build networking, confinement, and storage
  ourselves, and Firecracker has no GPU passthrough.
- **One network for all VMs:** guests could reach each other, or answer for each other's addresses.
- **SSH over the guest's network:** needs a route from the host to every guest, and none to give a
  guest without one.
