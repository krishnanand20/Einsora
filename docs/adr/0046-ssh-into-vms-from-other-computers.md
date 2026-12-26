# 0046. SSH into VMs from other computers through the access proxy

- **Status:** Proposed (roadmap Phase 2, "VM SSH, through the same relay": built)
- **Date:** 2026-12-26
- **Deciders:** Krishnanand
- **Builds on:** ADR-0017 (the access proxy), ADR-0035 (the relay), ADR-0036 (workloads' own hosts), ADR-0045 (VMs with libvirt)

## Context

A VM's `sshd` is served over vsock to a private Unix socket on its machine (ADR-0045): no port opens, and
nothing but its machine reaches it. So its user could log in only from that machine's own terminal, as
the account that runs Einsora, which an invited user doesn't have. The access proxy already reaches
workloads on any machine, behind NAT, through their agents' relays, whose streams are plain bytes
(ADR-0035). SSH needs a way in from the user's computer to that proxy.

What matters: people use `ssh` with their own keys, agents, port forwarding, `scp`, `rsync`, and editors, so
those must work unchanged. A Lab may sit behind a reverse proxy or a tunnel service that passes only HTTP
and WebSockets. And a connection may last for days.

## Decision

**`einsora ssh <vm>` runs the user's own `ssh`, whose connection goes through a WebSocket to the VM's host on
the access proxy, opened with a one-time ticket, and on through the relay to its `sshd`.**

- **The command.** `einsora ssh [-l user] <vm> [ssh arguments]` runs `ssh` with a `ProxyCommand` that is `einsora`
  itself, so everything after the VM's name is `ssh`'s: a command, `-L 8888:localhost:8888`, `-i key`.
  `einsora ssh -config <vm>` prints an `ssh_config` entry, for `scp`, `rsync`, `git`, and editors. The user
  name comes from the image (`ssh_user` in the catalog; `ubuntu`), unless `-l` gives one.
- **The ticket.** `POST /v1/workloads/{id}/access`, which opens notebooks, now takes a running VM: it returns the
  address and a one-time ticket, for one minute and one VM, to be sent in a header, never in a URL that
  logs keep. The access proxy never sees the API token. The same rules decide who may: the VM's
  creator, its team's admins, and the owner; anyone else gets a 404. A ticket gets no further than
  `sshd`, which asks for the VM's key: an admin without it can't log in.
- **The connection.** `GET /_einsora/ssh` on the VM's own host, `w-<id>.<domain>`, upgraded to a WebSocket whose
  binary messages carry the bytes. The proxy refuses it over a connection that isn't private
  (ADR-0036), and from any browser page (`Origin` or Fetch Metadata), before the ticket is used. A ticket
  for a notebook doesn't open a VM, nor the other way round, and none opens anything once its account is
  disabled or may no longer see the workload.
- **How long.** As long as its user may see the VM, and it stays on its machine: the proxy checks again at
  least every 10 seconds, as for notebooks, and closes the connection otherwise. There's no 12-hour limit,
  as a notebook's cookie has: nothing is kept that could be used again. Without an account to check (OIDC,
  development) the 12 hours apply. Each side sends an empty message every 30 seconds, so proxies and NAT don't
  take an idle connection for unused. They aren't WebSocket pings: an answer waits behind the data already on its way,
  so a slow link, a stalled VM disk, or a terminal paused with Ctrl-S would look dead, and lose its session.
  TCP ends the dead ones, within minutes.
- **A VM that won't let go.** Its owner decides what its `sshd` does. A closed connection ends at the proxy and in
  the relay even if the VM never closes or reads its end, so a VM can't use up its machine's relay. The VM's
  own socket on its machine does wait for it, with room for 64 connections: a VM that holds them all can't be
  reached by SSH until it lets go or stops, and no other VM notices.
- **How many.** At most 32 at once to one VM and 128 to one machine's VMs, which leaves half of its relay's 256
  streams to notebooks and endpoints; 500 to one team's VMs, and 1,000 through one proxy. Past that, the
  answer is `503` with a reason.
- **The agent and the hub.** The `libvirt` driver reports a ready VM's socket, with no token: `sshd` checks the
  key itself. The hub hands a workload without a token to the SSH path only, and one with a token to the
  web path only, so neither can be opened as the other.
- **Host keys.** SSH is encrypted from the user's computer to the VM: the proxy, the relay, and any reverse
  proxy see only ciphertext. The VM is known to `ssh` as `einsora-<id>`, an ID never used again, and its host key,
  which stays with its disk, is accepted the first time and checked from then on
  (`StrictHostKeyChecking=accept-new`).
- **Records.** Each request for access goes in the VM's timeline and the team's activity log, with who asked
  (rule 14). When each connection opens and closes goes in the server's log.

## Consequences

- VMs, invited teams' too, are usable from anywhere the access proxy is reachable. Nothing new listens.
- One new dependency, `github.com/coder/websocket` (ISC, no dependencies of its own). The standard library has
  no WebSocket, and `golang.org/x/net/websocket`'s own documentation recommends this one or gorilla's.
- Each connection is a request of its own, so a script that runs `ssh` in a loop fills the timeline; `ssh`'s
  `ControlMaster` shares one connection.
- The first connection trusts the host key it's shown. Someone who controls the control plane or the VM's
  machine could stand in for the VM then, and could read the VM's disk anyway (ADR-0014). Publishing host
  keys through the API would narrow that to the machine; it's left for community pools.
- `ssh` must be installed, as it is on macOS, Linux, and Windows.
- Restarting Einsora, or the agent on the VM's machine, ends open connections; the VM carries on, and the next
  login works as soon as they're back. `tmux` in the VM keeps a session through that.
- **Checked live** (2026-12-26): from a Mac to a VM on a Linux machine, on one control plane and through a
  relay: a login in about a second, exit statuses, port forwarding, `scp`, and `rsync`; 200 MB each way in
  about 1.6 seconds; an idle session; the limit of 32; a VM stopped, and an agent restarted, under an open session.

## Alternatives considered

- **A port per VM, or a jump host (`ssh -J`) on the control plane:** a second listener with its own
  accounts, keys, and firewall rules, which most HTTP tunnels can't carry.
- **An HTTP upgrade of our own, as the relay uses:** no dependency, but Cloudflare and other HTTP
  proxies pass only WebSockets. The relay's other end is always Einsora's own listener; this one often isn't.
- **An SSH client built into `einsora`:** loses the user's agent, settings, and tools.
- **A terminal in the dashboard:** useful later, but it's an SSH client in the control plane, holding
  users' keys or adding its own to their VMs.
- **The API token on the WebSocket itself:** one request fewer, but it sends a token that opens everything to a
  second server, and leaves no record in the API's activity log.
