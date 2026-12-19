# 0038. Endpoint replicas, and request failover between them

- **Status:** Proposed (roadmap Phase 2, the inference gateway's "failover to another replica or CPU": built)
- **Date:** 2026-12-19
- **Deciders:** Krishnanand
- **Builds on:** ADR-0010 (inference failover), ADR-0016 (placement in the controller), ADR-0032 and
  ADR-0033 (the gateway's keys and counts), ADR-0037 (fallback placement)

## Context

ADR-0010 has the gateway fail a request over to **another healthy replica**, then to **a CPU replica**,
then answer a clean `503`. But an endpoint runs exactly once: one workload, one placement, one model
server. When its machine goes offline or its server stops answering, every request fails until it's
back. There's nothing to fail over to.

Moving an endpoint back from a fallback (ADR-0010's "add a GPU replica, shift traffic, remove the CPU
replica") needs the same thing: two copies of one endpoint at once.

## Decision

**An endpoint runs 1 to 8 replicas.** Each replica is a workload of its own, as a Kubernetes
Deployment's pods are objects of their own. It has its own placement (and its own fallback, from the
endpoint's list), timeline, usage records, and place in the limits. So the controller, every backend,
usage accounting, and limits work on replicas unchanged. The endpoint is replica 1: its ID is the
endpoint's, the one its URL (`w-<id>`), keys, and request counts name. The others carry
`replica_of`, the endpoint's ID, and a number, `replica` (2 to 8), and keep its name.

**Replicas are managed through their endpoint.**

- `replicas` at launch (endpoints only; 1 by default) creates them all in one transaction, each checked
  against the team's and its creator's limits, so all of them must fit.
- Stop, start, and delete on the endpoint apply to each of its replicas they can: stop to those
  provisioning or running, and those still waiting (the endpoint's own too) go straight to stopped,
  so none is placed later and serves a stopped endpoint; start to those stopped or failed (each
  checked against the limits again); delete to all. Start is how a failed replica comes back.
- `POST /v1/workloads/{id}/scale` with `{"replicas": n}` sets the number, after Kubernetes' scale
  subresource. New replicas take the lowest free numbers and must fit the limits; they're added only
  while the endpoint is waiting or running. Removing deletes the replicas that aren't running first,
  then those on a fallback, then the highest-numbered. The endpoint itself is never removed this way.
- A replica refuses stop, start, delete, scale, and endpoint keys, naming its endpoint, so an endpoint
  can't be left half-stopped by mistake.

**Placement prefers different machines.** Among machines with room, the controller places a replica on
one that holds none of its endpoint's others, so one machine going away doesn't take the endpoint down.
It's a preference, never a reason to wait.

**The gateway fails over between replicas.** A request to the endpoint goes to one of its running
replicas:

1. Those on **the class the endpoint asked for** first, the one with the fewest requests in flight.
2. Then those on **a fallback** (a CPU class, say), in the order of the endpoint's fallback list.
   They're used only when no replica on the class it asked for can answer, since CPU inference is
   much slower.
3. If a replica can't be reached, or answers `429`, `502`, `503`, or `504`, the request goes to the
   next, at most once per replica. Nothing has reached the client yet, so nothing is spliced: the
   switch happens before the response's first byte, streamed or not. A request body is kept for this
   up to 4 MiB, and at most 64 MiB of bodies across all requests at once, so many large or slow
   requests can't take the host's memory; past either, a request goes to one replica only. A
   connection that breaks before any answer counts as one that couldn't be reached, so a request can
   run twice: that costs GPU time and nothing else, since a model request changes nothing.
4. A replica that failed 3 times in a row is skipped for 30 seconds, then tried again. If every
   replica is being skipped, they're all tried anyway, rather than refuse a request that might succeed.
5. If none can answer, the gateway answers `503 unavailable` with `Retry-After`, never hanging. If the
   last replica tried answered with an error of its own, that answer is passed on, as today.

There's no time-to-first-token deadline, which ADR-0010 lists among its triggers: a long prompt can be
slow to answer without anything being wrong, and cutting it off would run it again elsewhere. A replica
that never answers is left to the client's own timeout, and its machine's to the controller.

Every response says what served it: `X-Einsora-Replica` (the replica's number) beside
`X-Einsora-Compute-Class`, `X-Einsora-Fallback`, and `X-Einsora-Region`. A request is counted once
(ADR-0033), under the endpoint, with the answer the client got. Each failover is in the operator's log
with the request ID; it isn't in the timeline, which would grow by a line per request.

## Consequences

- Migration 00018 adds `workloads.replica_of` and `workloads.replica`. Every workload from before is
  replica 1 of itself. The stores take a replica only of an endpoint in its own team that isn't a
  replica itself.
- Two new transitions, pending → stopped and queued → stopped, for waiting replicas stopped with
  their endpoint. Nothing has run, so nothing is released or accounted. A workload without replicas
  is still stopped only while provisioning or running.
- Two replicas use twice the GPUs, hours, and limits. Usage reports already add them up by person and
  class; each replica's hours are its own records.
- Lists show replicas (with `replica_of`); the dashboard groups them under their endpoint, and an
  endpoint's view counts them (`replicas`). Each replica has its own timeline and export, and the
  endpoint's export lists its replicas.
- On Kubernetes, each replica is its own InferenceService, named from its ID, as any workload is.
  KServe's own replicas could replace that later.
- **Not yet:** there's no autoscaling; and a stream that stops sending tokens isn't failed over,
  since its response has begun. A failed replica restarts on its own since
  [ADR-0040](0040-replicas-that-restart-on-their-own.md).
  Moving back from a fallback uses replicas: a replica on the class asked for first, then the
  fallback's removed ([ADR-0039](0039-moving-back-from-a-fallback.md)).

## Alternatives considered

- **Replicas inside one workload** (a table of placements per workload): one row for the endpoint,
  but every placement, event, usage record, agent's desired state, and backend call would need a
  replica key. Replicas as workloads reuse all of it, as pods do.
- **A separate endpoint object above its workloads:** cleaner on paper, but keys, URLs, counts, and
  the dashboard all name endpoints by their workload today; it would move all of them for no new
  behavior.
- **Round robin across every replica:** simple, but sends a share of requests to a CPU replica even
  while GPU replicas are idle. Fewest in flight, by class, follows ADR-0010's order.
- **Failing over after the response has begun:** would splice two servers' output (ADR-0010).
