# 0039. Moving back from a fallback

- **Status:** Proposed (roadmap Phase 2, "Moving back from a fallback": built)
- **Date:** 2026-12-19
- **Deciders:** Krishnanand
- **Builds on:** ADR-0010 (fallbacks), ADR-0037 (fallback placement), ADR-0038 (endpoint replicas)

## Context

A workload that opted into a fallback ([ADR-0037](0037-fallback-placement-and-safe-retries.md)) stays
on it until it stops, even after the class it asked for frees up. An endpoint on a CPU class keeps
serving 10 to 50 times slower than it could. [ADR-0010](0010-fallbacks-cpu-placement-and-inference-failover.md)
wants endpoints moved back automatically ("add a GPU replica, shift traffic, remove the CPU replica"),
and the dashboard to offer notebooks and VMs "restart on GPU". It never moves a notebook or VM by
itself, since a restart loses what's in memory.

Since [ADR-0038](0038-endpoint-replicas-and-request-failover.md), an endpoint can run two copies at
once, and the gateway already prefers replicas on the class asked for. But the endpoint *is* replica 1:
its ID is its URL, its keys, and its request counts. It can't be deleted and replaced the way a
Kubernetes pod is.

## Decision

**An endpoint moves back by itself, one replica at a time, never with nothing running**, as a rolling
update replaces pods (`maxSurge` 1, `maxUnavailable` 0):

1. **Another replica on a fallback** gets a replica on the class asked for to take its place
   (`replaces`). Once that one runs, the one on the fallback is removed. Requests move at once,
   because the gateway prefers the class asked for.
2. **The endpoint itself on a fallback, while another of its replicas runs on the class asked for**,
   stops and starts again there (`restarting`, until it runs again), while that replica serves.
3. **The endpoint alone**, when there's room for two on the class asked for, first gets a replica
   there to serve meanwhile, then moves as in 2. That replica is removed once the endpoint runs again,
   in the same transaction. If the endpoint failed instead, that replica goes on serving, counted
   among its replicas, as any replica of a failed endpoint does.
4. **The endpoint alone, with room only for itself**, isn't moved, since it would pause. Its timeline
   says so, once, and its user moves it back when they choose.

**Notebooks and VMs are never moved by themselves.** Their timeline says, once, that the class they
asked for has room. **Move back** (`POST /v1/workloads/{id}/move-back`, `einsora move-back`, and a button
on the workload's page) stops the workload, then starts it again. It's placed on the class it asked for
if that has room; otherwise its fallbacks apply as before. On an endpoint, it restarts each of its
replicas on a fallback. A replica refuses it, naming its endpoint.

Moves follow the rules everything else does:

- **Room left over:** the controller moves workloads only with room left after every waiting
  workload has had its turn (ADR-0010).
- **Limits:** a move must fit the team's and its creator's limits for the class asked for, with both
  copies running. If it doesn't, the timeline says so, without counts.
- **Fallbacks:** a replica taking another's place has no fallbacks of its own.
- **One move at a time** per endpoint.
- **A failed move pauses:** a replica that fails while taking another's place is removed, and that
  endpoint's moves wait 10 minutes. So does an endpoint that started again but found the class full by
  then, and landed on a fallback again: the replica that served meanwhile is removed, so nothing is
  left running uncounted, and the endpoint isn't restarted over and over.
- **Stopping ends a move:** stopping an endpoint removes the replica taking a place and calls off a
  restart that hasn't happened yet; stopping a workload that's still stopping to move back calls that
  off too. One already starting again is stopped like any other workload.
- **Counts:** a replica taking another's place isn't counted among its endpoint's replicas until the
  move is done, so `scale` means what it says. Removing a replica removes the one taking its place.

## Consequences

- Migration 00019 adds `workloads.replaces` (allowed only on a replica, and only naming its own
  endpoint or another of its replicas, in its own team) and `workloads.restarting`. No new states or
  transitions: a restart is stopping → stopped → pending, all recorded with reasons.
- For a while, a move holds both copies. It uses twice the room and counts both against the limits,
  as ADR-0038's replicas do. Each copy's hours are its own usage records.
- An endpoint on a fallback with room for only itself stays there until its user acts. Moving it with
  a pause would trade slow answers for no answers, and that's the user's choice to make.
- Between a manual move back and its restart, the workload counts against its fallback's limit,
  until it waits again. The controller checks the limit again then: one that no longer fits stays
  stopped, and its timeline says so.
- An endpoint at 8 replicas has no number free for a replica to take another's place. Its timeline
  says so.
- Notes about room are made once per attempt, so a class whose room comes and goes doesn't fill the
  timeline. A new controller leader may repeat one. Only trusted teams hear how much room there is
  (that a lone endpoint would need room for two), as with waiting reasons.
- The pause is kept in the controller's memory, so a new controller leader may try a paused move
  again early. That costs a restart on a fallback at worst, never a pause in serving.
- A replica serving while its endpoint moves stays for as long as the endpoint waits for room after
  starting again, uncounted, because it's what serves meanwhile. Its page says why, and stopping
  the endpoint removes it.
- A stop that races the controller starting a workload again to move it back either calls the move
  off, or gets a conflict (409) and is tried again on the workload as it now is. `restarting` changes
  only as a compare-and-swap on the workload's state, as its state does.

## Alternatives considered

- **Restarting the endpoint in place when its class frees:** simple, but the endpoint is down while
  its model loads again, which can mean a download. That's worse than slow answers.
- **A separate endpoint object above its replicas, so any replica could be removed:** rejected in
  ADR-0038, because keys, URLs, counts, and the dashboard name endpoints by their workload.
- **Moving notebooks and VMs automatically:** loses kernel state and memory without asking (ADR-0010).
- **A desired replica count stored on the endpoint:** the Kubernetes shape, but scale would then
  write intent for the controller to reconcile, rather than adding and removing replicas. The
  `replaces` link gives the same counts without changing how scaling works.
