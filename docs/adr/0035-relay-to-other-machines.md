# 0035. A relay to workloads on other machines

- **Status:** Proposed (roadmap Phase 2, "access to workloads through the control plane": the relay
  built, with its timeline notes and the limit on reconnects, and verified live both ways between a
  Mac and a Linux machine on 2026-12-20; serving the access proxy to other computers is built too, in
  [ADR-0036](0036-opening-workloads-from-other-computers.md))
- **Date:** 2026-12-06
- **Deciders:** Krishnanand
- **Builds on:** ADR-0016 (the agent protocol), ADR-0017 (the access proxy), ADR-0026 (the agent
  HTTPS transport), ADR-0027 (enrollment and machine certificates)

## Context

In a Lab, most workloads run on machines other than the control plane's. Their agents dial out to it
(ADR-0016, ADR-0026), so they work behind home routers, NAT, and CGNAT, and nothing listens on those
machines: native workloads serve on Unix sockets only (ADR-0017). The access proxy, on the control
plane's machine, could reach only workloads on its own machine. A notebook or endpoint anywhere else
showed its timeline and output, but couldn't be opened or called.

The control plane needs to open connections to a workload on a machine it can't dial, without
opening ports on that machine, and without giving the control plane (or anyone who takes it over) a
way to reach anything else there.

## Decision

**Each remote agent keeps a second outbound connection, its relay, and the control plane opens
connections to that machine's workloads through it.**

- **Set up like the agent's other calls.** Over the same mutual TLS to the regional agent listener
  (ADR-0026, ADR-0027), the agent sends `POST /agent/v1/relay`, asking to upgrade to
  `einsora-relay/1`. The listener checks its certificate, registration, region, and revocation as for
  a sync, and answers `101 Switching Protocols`.
- **Then the roles reverse, with HTTP/2 inside.** The agent becomes the server and the control plane
  the client, speaking HTTP/2 from Go's standard library. There's no second TLS layer: the connection
  is already mutual TLS. Each connection the access proxy makes to a workload is one stream,
  `POST /relay/v1/workloads/{id}`, carrying bytes both ways until either side closes. A machine has
  at most 256 open at once. Pings after 30 quiet seconds find a dead connection within 45.
- **The control plane names a workload, and the agent decides what that reaches.** The agent
  connects a stream to the workload's own Unix socket only if it runs that workload and it's ready,
  and answers 404 otherwise. A stream can't name a socket, port, or host, so it reaches nothing else
  on the machine.
- **The control plane decides what it asks for.** The hub gives the access proxy a connection to a
  workload only when all of these hold:
  - the store placed it on that machine, and the hub told that machine to run it;
  - its agent reports it ready;
  - that machine's relay is connected.

  Another machine's agent claiming the same workload is ignored. A notebook's session is for the
  machine it opened on: once the store places the workload elsewhere, the session ends at its next
  check, within 10 seconds. Everything else the proxy does
  (tickets, sessions, API tokens, endpoint keys, rate limits, request counts) works as it does for a
  workload on its own machine.
- **The workload's token comes from its agent.** The agent reports the token its workload's server
  expects in its sync, over mutual TLS, as the in-process agent already did. The hub keeps it in
  memory only: never in the store, a log, or an export. It drops the socket path a remote agent
  reports, which means nothing on the control plane's machine. The proxy adds the token to each
  request it forwards, as before.
- **Checked again while it's open.** Every 10 seconds the listener checks the machine's certificate,
  registration, and revocation again; if any fails, the relay closes, and every stream through it.
  A machine has one relay: a new one replaces the old. An agent whose relay drops connects again
  after a second, doubling up to a minute, with jitter.
- **At most one set-up every 5 seconds per machine.** A sooner one is refused (`429`, with
  `Retry-After`) before the listener asks the store anything, so an agent that keeps dropping its
  relay can't keep the listener busy, or keep replacing its own relay. Only a set-up that passed
  authorization counts, so a revoked certificate for the machine can't hold its relay off. The agent
  never connects sooner than that after its last connection, and waits as long as it's told (up to
  a minute).
- **The owner hears when a workload is cut off** (rule 14). Once a machine's relay has been gone for
  20 seconds while the machine is online, each of its running workloads that can be opened or called
  gets a note in its timeline, `can't be opened or called right now: its machine's relay connection
  is down; waiting for it to reconnect`, and another when the relay is back, `can be opened and
  called again: its machine's relay connection is back`: once each per outage, whatever else the
  timeline says in between. A drop shorter than that, the usual reconnect, isn't noted. The hub
  reports whether a workload can be reached (`cluster.Reachability`); the controller writes the
  notes, as it writes every other, and reads what it last noted from each timeline when it starts
  leading, so a new leader neither repeats a note nor misses that an outage ended. Nothing is said
  while machines reconnect after the control plane starts, or for a machine that's offline: its
  workloads already say so.
- **The proxy still listens only on the control plane's loopback address** (ADR-0017). A workload on
  any machine opens from a browser on the control plane's machine. Serving the proxy to browsers on
  other computers, with real host names and TLS, is the next step.

## Consequences

- In a Lab, a notebook or endpoint on any machine opens from the dashboard, and endpoints answer API
  tokens and endpoint keys, as they do on the control plane's machine. Nothing listens on the other
  machines, and it works behind NAT.
- Every byte to and from a remote workload passes through the control plane, whose network carries
  it twice. That's fine for notebooks and model APIs; bulk data belongs in the workload's own
  downloads.
- The control plane now relies on a token a remote agent reports. A wrong token breaks only access to
  that agent's own workload, since a stream reaches only what that agent serves. The control plane
  already trusts an agent to run its workloads (ADR-0016); which machine to ask is still decided from
  the store.
- The token crosses only the agent's mutual TLS connection and lives only in the control plane's
  memory. After a restart, it's back with the agent's next sync.
- A remote workload stops answering at once when its relay drops, and within 10 seconds of its
  machine being revoked (20 if the database is slow to answer the check). An open notebook page
  reconnects when the relay is back.
- An owner whose notebook won't open can see why in its timeline, and when it came back. A relay that
  keeps dropping gets a pair of notes per outage that lasts 20 seconds or more, and is set up at most
  once every 5 seconds; a workload's timeline isn't filled with every short drop.
- A Kubernetes region (the Datacenter profile) has no agents. Its workloads will enter through its own
  Gateway (ADR-0007), and opening them is still refused.
- The same streams can carry VM SSH later: a stream is a plain byte stream, not HTTP to the workload.

## Alternatives considered

- **A multiplexing library** (yamux, or SSH channels): proven, but a new dependency (yamux is
  MPL-2.0) for what HTTP/2 in Go's standard library already does, with flow control, stream limits,
  and pings.
- **The control plane dialing the machine, or a port per workload:** needs an address the control
  plane can reach and open ports on the machine. Agents behind NAT have neither (ADR-0016).
- **A new outbound connection per stream** (the control plane asks in a sync; the agent dials back):
  nothing long-lived to keep, but a TLS handshake and a sync round trip before every connection, and
  opening a notebook makes dozens.
- **The agent adding the token, or an HTTP proxy on the agent:** the token would stay on the machine,
  but who may reach a workload would then be decided on the machine too. Keeping tickets, sessions,
  and keys in one proxy, on the control plane, leaves one place to check them, and keeps the relay a
  plain byte stream.
- **WebSockets:** a library, or hand-written framing, plus multiplexing of our own on top.
