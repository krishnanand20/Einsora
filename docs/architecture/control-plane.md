# Control plane

One Go binary (`controlplane/`), `einsora`, whose subcommand picks the role.

| Command | Role | Used in | Status |
|---|---|---|---|
| `einsora up` | API, controller, usage accounting, in-process agent, and dashboard in one process, using SQLite (or Postgres, [ADR-0043](../adr/0043-a-lab-on-postgres.md)) | Solo; a Lab's control plane | Built |
| `einsora api` | Authn/z, validation, quota checks, recording intent | Lab, Datacenter | Built |
| `einsora controller` | Admission, placement, running and observing workloads through a backend, lifecycle transitions; with the agent backend, also this machine's in-process agent | Lab; Datacenter (one per region) | Built (fake, Kubernetes, and agent backends) |
| `einsora metering` | Usage accounting: turns lifecycle events into hourly usage records (no money, ADR-0011) | Lab, Datacenter | Built |
| `einsora agent` | Node agent on other machines, joining over the network (ADR-0013, ADR-0016) | Lab | Built: enrollment, mutual TLS, renewal, revocation, and the relay ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md), [ADR-0028](../adr/0028-automatic-agent-certificate-renewal.md), [ADR-0035](../adr/0035-relay-to-other-machines.md)). The same agent runs in-process in Solo (below). |
| `einsora migrate` | Applies the embedded SQL migrations | Lab (Postgres), Datacenter | Built |
| `einsora dev` | Development all-in-one: in-memory store (or SQLite or Postgres via `EINSORA_DATABASE_URL`), fake backend (or the agent backend with `EINSORA_CLUSTER_BACKEND=agent`), seeded users | Development | Built; runs on macOS and Linux |
| `einsora catalog`, `launch`, `stop`, `start`, `delete`, `workloads`, `machines`, `events`, `logs`, `export` | CLI client for a running API: every workload action, the full timeline, workload output, and the complete log export ([API](#api), [logs](logs-and-transparency.md)) | Every profile | Built |

## Sources of truth ([ADR-0008](../adr/0008-postgres-intent-kubernetes-runtime.md), [ADR-0012](../adr/0012-deployment-profiles.md))

- **The store** owns business state: tenants, quotas, machines, workload intent, the event history, and usage. It's SQLite in Solo and small Labs, and Postgres otherwise.
- **The runtime** owns runtime state: node agents in Solo and Lab, Kubernetes in a datacenter.
- The **controller** reconciles the two. The API never talks to the runtime. It records intent and returns immediately.

## Backends (AGENTS.md rule 2)

All runtime access goes through `cluster.Backend`, which is runtime-neutral ([ADR-0016](../adr/0016-agent-protocol-and-machine-placement.md)):
`Capacity`, `Run(spec)`, `Park(spec)`, `Observe(ref)`, and `Delete(ref)`. A spec is the placed workload with its
class, image, and runtime, and on agents its machine and driver; each backend turns it into what its runtime needs.

| Backend | Talks to | Capacity | Status |
|---|---|---|---|
| `fake` | Nothing (in memory) | Units per class (`EINSORA_FAKE_CAPACITY`) | Built; used by `einsora dev` and tests |
| `kubernetes` | A Kubernetes cluster, through server-side apply and an allowlist of kinds; builds manifests from specs | Units per class over Ready nodes; Kubernetes picks the node | Built |
| `agent` (`internal/cluster/agents`) | Node agents, which sync with it (below) | The machines connected now: devices per class, usable CPUs and memory, drivers; the controller picks the machine | Built, with the in-process agent (Solo) and agents joining over the network ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md)). |

**Agents** ([ADR-0016](../adr/0016-agent-protocol-and-machine-placement.md)) make one call, `Sync`. The agent sends
the status of every workload it has (as codes from a fixed vocabulary) and its inventory when it changes. The
backend answers with the machine's complete desired state as soon as that changes, or after 20 seconds (a long
poll). Desired state is computed from the store on every sync, so a restart never makes an agent stop or delete
anything:

- provisioning or running: run;
- deleting, or an endpoint that isn't running: remove, with everything it stored, unless it failed and restarts on its own, when it's parked with its download ([ADR-0049](../adr/0049-downloads-dont-count-as-being-stuck.md)); also an endpoint that kept its download here and restarted on another machine;
- anything else: parked, keeping its disk.

`Run`, `Park`, and `Delete` only wake the machine's agent. A machine that hasn't synced for 45 seconds is offline:
it isn't offered for placement, and its workloads' status reads as unknown. In Solo the agent runs in the
controller's process, on this machine, owned by the tenant `EINSORA_MACHINE_OWNER`. Over the network the
same call is `POST /agent/v1/sync` over HTTPS with mutual TLS.

### Opening workloads: the access proxy

Source: `controlplane/internal/access`, [ADR-0017](../adr/0017-local-workload-access-and-native-drivers.md). A
running notebook is a web server on a Unix socket on its machine, with its own token: native workloads listen on no
TCP or UDP port (below). The browser reaches it
through the access proxy, which runs beside the agent backend in the controller's process, on
`EINSORA_ACCESS_ADDR` (`127.0.0.1:8090`; loopback only, unless `EINSORA_ACCESS_URL` gives workloads a domain
for other computers: [ADR-0036](../adr/0036-opening-workloads-from-other-computers.md), below):

1. The dashboard calls `POST /v1/workloads/{id}/access`. The API checks the workload is the caller's tenant's, a
   running notebook, and placed on a machine, and stores a one-time ticket (its SHA-256 only, valid for 60
   seconds), and notes in its timeline who asked to open it. It returns
   `http://w-<id>.localhost:8090/_einsora/open?ticket=…` (with `EINSORA_ACCESS_URL=https://ws.example.net`,
   `https://w-<id>.ws.example.net/_einsora/open?ticket=…`). The API never talks to the runtime (rule 1): it only
   stores the ticket.
2. The proxy takes the ticket once, at that workload's host only, over a connection the API would accept a
   session over, and sets a cookie for that host (`einsora_access`; over HTTPS `__Host-einsora_access`,
   Secure; HttpOnly, SameSite=Strict), backed by a session in memory. A session lasts 12 hours, or
   until the workload stops: it's bound to the server it opened, and the next run has a new token. It's also bound to
   the machine the workload ran on, and ends at its next check once the store places it elsewhere (ADR-0035).
3. Each request is forwarded to the workload on the machine the store placed it on, with the token its agent last
   reported for it ready (`Hub.Target`): to its socket on the control plane's machine, or through its machine's
   relay on another ([ADR-0035](../adr/0035-relay-to-other-machines.md)), with `Authorization: token …` added, `Host` and `Origin` rewritten to `localhost`, the
   proxy's own cookie removed both ways, and whatever a proxy in front added (`X-Forwarded-*`, `Forwarded`,
   `Via`) dropped. Connections to workloads aren't reused.

Each workload is its own site (`w-<id>.localhost`), so a notebook's pages can't use the dashboard's session or
another workload's. The proxy answers only `w-<uuid>.localhost` hosts, so a web page can't reach it under another
name (DNS rebinding), and refuses requests a browser says came from another origin, since a page on another port
of the same host is same-site.

**From other computers** ([ADR-0036](../adr/0036-opening-workloads-from-other-computers.md)), with
`EINSORA_ACCESS_URL`, the proxy answers `w-<uuid>.<its host>` only, and may listen beyond loopback. It serves
HTTPS from its own wildcard certificate (`EINSORA_ACCESS_TLS_CERT_FILE` and `_KEY_FILE`, read again when they
change; HTTP/1.1, for kernels' WebSockets) or sits behind a proxy in `EINSORA_TRUSTED_PROXIES` that passes
`Host` on. Startup refuses plain HTTP without `EINSORA_INSECURE_HTTP=true`, and a certificate that doesn't
cover the workloads; a renewal that doesn't is kept out, with a warning. Under a real domain, workloads are origins of one site, so the proxy treats same-site pages
like any other site: only a top-level navigation by GET or HEAD gets through, and its cookie over HTTPS is the `__Host-` form,
which no other host can set. The API refuses the dashboard's session cookie on any request a browser marks
same-site or cross-site, so a workload under the dashboard's domain can't use it even to read.
`EINSORA_TLS_CERT_FILE` and `_KEY_FILE` serve the API and dashboard over HTTPS the same way (with HTTP/2).

**SSH into VMs** ([ADR-0046](../adr/0046-ssh-into-vms-from-other-computers.md); `internal/access/ssh.go`). `einsora ssh`
runs the user's own `ssh`, whose connection (`ProxyCommand`) is `einsora` again: it asks the same API route for a
ticket, and opens a WebSocket at the VM's own host, `GET /_einsora/ssh`, with the ticket in the `Authorization`
header, never in the URL. The proxy refuses browsers (`Origin` or Fetch Metadata) before it takes the ticket, then
joins the connection to the VM's `sshd` (`Hub.SSH`), on its socket here or through its machine's relay. SSH is
encrypted from the user's computer to the VM, and `sshd` checks the user's key, so the proxy sees neither. A VM's
agent reports a socket without a token: the hub gives a workload without one to `SSH` only, and one with a
token to `Target` only. Each connection is a session with no cookie, checked again like a notebook's, but with no
12-hour limit while there's an account to check. At most 32 are open to one VM, 128 to one machine's VMs, 500 to
one team's, and 1,000 in all. Both ends send an empty message every 30 seconds, so nothing on the way drops an
idle connection; neither waits for an answer, since a slow or paused one isn't dead.

The notebook's token stays in the agent backend's memory, taken only from the
agent in its own process; it's never stored, logged, exported, or in a URL. Native workloads can't listen on a
TCP or UDP port at all: cookies ignore ports, so a workload listening on one could be handed the browser's cookies
for its host, the dashboard's session included. JupyterLab listens on a Unix socket in the workload's run
directory (`EINSORA_AGENT_RUN_DIR`, `~/.einsora/run` by default: macOS limits socket paths to 104 bytes), and its
kernels talk to it over IPC there ([tenancy and isolation](tenancy-and-isolation.md#open-risks)).
The sandbox denies both explicit IP binds and implicitly bound listeners. A sandbox change stops
older servers and kernels before reporting a `sandbox-changed` failure; the owner can restart the
workload with its saved notebook data under the new sandbox. Ordinary restarts adopt the existing
processes when the recorded sandbox fingerprint still matches.

Native MLX endpoints use the same Unix-socket sandbox. Their worker fetches allowed model files into
private workload storage, runs the shared ML validator, and records a checksum manifest before
loading the local safetensors model. It then serves one fixed model in an offline process with
download credentials removed. `/v1/models`, `/v1/completions`, and `/v1/chat/completions` (including
SSE) are the only endpoint routes. An endpoint key for that endpoint ([ADR-0032](../adr/0032-endpoint-api-keys.md))
or an API token is checked on every request; browser cookies cannot authenticate inference. The proxy
scopes lookup by the credential's tenant, verifies the endpoint
is running locally, and adds the worker's own token. An endpoint's access grant contains its `/v1`
base URL without a ticket or expiry. Responses include the request ID, which replica answered
(`X-Einsora-Replica`), and its region, actual compute class, and fallback status.

An endpoint runs 1 to 8 **replicas**, and the proxy fails requests over between them
([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)). A request goes to a running replica on
the class the endpoint asked for, the one with the fewest requests in flight, then to one on a fallback, in
the order of the endpoint's fallback list. If a replica can't be reached, or answers `429`, `502`, `503`, or
`504`, the request goes to the next, before anything has reached the client: two servers' answers are
never spliced. A body up to 4 MiB is kept to send again, and at most 64 MiB of bodies across all requests
at once (with one replica running, or past either limit, it streams through to one replica). A
replica that fails 3 times in a row is skipped for 30 seconds, unless every one is. When none answers, the
last one's own error is passed on, or the proxy answers `503` with `Retry-After`. Each request is counted
once, under the endpoint, and each failover is in the operator's log with the request ID. A replica's own
host answers `404`, naming its endpoint.

## Workload lifecycle

Source: `controlplane/internal/domain/state.go`. Keep this diagram in sync with it.

```mermaid
stateDiagram-v2
  [*] --> pending: create
  pending --> queued: no capacity
  pending --> stopped: stop (an endpoint's, with its replicas)
  queued --> stopped: stop (an endpoint's, with its replicas)
  pending --> provisioning: admitted (requested class, or opt-in fallback)
  queued --> provisioning: admitted (requested class, or opt-in fallback)
  provisioning --> running: ready
  provisioning --> failed: timeout / error
  running --> stopping: stop
  provisioning --> stopping: stop
  stopping --> stopped: resources released
  running --> failed: vanished / error
  stopped --> pending: start (quota re-checked)
  failed --> pending: start
  pending --> deleting
  queued --> deleting
  provisioning --> deleting
  running --> deleting
  stopping --> deleting
  stopped --> deleting
  failed --> deleting
  deleting --> deleted: gone
  deleted --> [*]
```

*Planned (ADR-0014):* a `preempted` state, for workloads stopped because a shared machine's owner reclaimed it.

| Property | States | Used by |
|---|---|---|
| `HoldsQuota` | pending, queued, provisioning, running, stopping | Quota check in the API |
| `HoldsCapacity` | provisioning, running, stopping, deleting | Admission in the controller |
| `Metered` | running | Usage accounting |

Every transition goes through `service.Transition`. It validates the step, compare-and-swaps the row,
and appends a `workload_events` row. If the API and the controller race, one CAS fails and that side retries next pass.

Each row carries a specific, human-readable reason, which becomes the workload's **timeline** (rule 14).
Decisions that don't change state, such as retrying after the runtime refused an action, are **notes**: rows
whose `from` equals `to`, written by `service.Note` and ignored by usage accounting. Reasons come from a fixed
vocabulary, never from raw runtime messages, and `service.CleanReason` cleans every reason before it's stored
([logs and transparency](logs-and-transparency.md#what-the-timeline-says)):

| Transition | Example reason |
|---|---|
| create | `created by dev@acme`, or with local accounts `created by you@example.com (API token "laptop" (tsk_Ab3x…))` |
| user action | `stop requested by you@example.com (browser session)` |
| queued (trusted tenant) | `waiting for l40s-48gb capacity: requested 2 GPU(s), 0 free` |
| queued (untrusted tenant) | `waiting for l40s-48gb capacity: requested 2 GPU(s), not enough free right now` |
| admitted | `admitted: 2 × l40s-48gb`, for an endpoint `admitted: 1 × l40s-48gb, served by vllm`, and on agents `admitted: 1 × apple-silicon-32gb on studio with macos-native` |
| queued, with fallbacks to wait for | `waiting for l40s-48gb capacity: requested 1 GPU(s), not enough free right now; it accepts a100-80gb or cpu-4c-16g after waiting 10m0s` |
| admitted on a fallback | `admitted: 1 × a100-80gb; on a fallback it accepted, as l40s-48gb had no room for 10m0s`, after any fallbacks it skipped (`; cpu-4c-16g has no room`) |
| no fallback could be used (note) | `none of its fallbacks can be used yet: a100-80gb has no room; cpu-4c-16g would take the team or its creator past their cpu-4c-16g limit; still waiting for l40s-48gb or one of them` |
| queued (no machine) | `waiting for a machine that can run apple-silicon-32gb to come online`, `waiting for a machine with a driver that runs notebooks on cpu-4c-16g: none here has one yet`, `waiting for a machine that can run VMs on cpu-2c-4g: none here can right now; their logs say why`, or `waiting for its machine to come online: its disk is there` |
| machine offline (note) | `its machine is offline; waiting for it to reconnect` |
| what an agent reports | A fixed reason per code: `starting on its machine`, `waiting for its machine's GPU to be free`, `it ran out of memory`, and so on; an unknown code reads `its machine reported a problem` |
| retrying (note) | `couldn't start it on the runtime; retrying. The operator's log has the details under this workload's ID.` |
| runtime unreachable (note) | `couldn't read its status from the runtime; retrying. …`, `couldn't check for free GPUs on the runtime; retrying. …` |
| failure | A fixed reason from the backend (`model server not ready (RevisionFailed)`), the timeout, or `can't start: GPU class "x" is no longer offered by this installation` |

## Admission and placement

- **Quota** (API, at create and start): GPUs held plus the request must not exceed the tenant's quota for that class. The quota row is locked, so concurrent creates serialize. A workload holding capacity counts under the class it runs on, and a waiting one under the class it asked for; the controller checks a fallback's class's limits before placing it there, under the same lock (ADR-0037).
- **Capacity** (controller): what the backend reports, minus what the store says is held.
- **Placement** (controller, `internal/controller/placement.go`, the one place it's decided): on a cluster, the requested class. On agents, a machine and a driver:
  - the machine is the tenant's own, until sharing lets a user choose another's (Phase 4), and it's in the workload's region (`Machine.CanHost`);
  - the driver and the image runtime both support the workload's kind and class's accelerator (catalog `driver_refs`, ADR-0019), and **weak isolation** (`macos-native`, plain `docker`, `sim`) is only for the machine owner's own workloads (`Machine.Permits`, the trust matrix). A driver's isolation comes from `domain.LookupDriver`, never from what an agent reports;
  - the class's devices, CPUs, and memory are free on the machine. An NVIDIA or AMD device matches the class listing its model (catalog `models`), or else the largest class taking any model (`any_model`) whose `vram_gb` its memory reaches, within 7% (ADR-0044); a Mac's GPU matches the largest Apple class its unified memory holds. For a class by memory, the hub names the machine's cards in it, so the agent uses only those;
  - a VM or notebook that has run before goes back to the machine holding its disk, with the driver holding its data, and waits for them;
  - a driver's limit on workloads with a GPU holds (`macos-vz`: two macOS VMs per Mac, once it runs them; Linux VMs have no GPU and don't count).
- **Agents check too:** an agent refuses a driver it doesn't have, weak isolation for a workload that needs strong, a notebook or VM asked to move to another driver, and starting a workload while any other is still active on the GPU it needs. It deletes data only for a workload listed for removal; one it wasn't told about is stopped and kept.
- **Attempts:** each admission is a new attempt (`workloads.attempt`). An agent starts an attempt at most once, so a workload that failed or stopped by itself isn't restarted until it's started again, and drivers report which attempt a status is about. A workload still running another attempt is stopped first (keeping its data), and its GPU counts as taken until it has; attempts are compared for equality, so a restored database's lower count still runs. A status answers the controller only for the attempt and mode (run, park, or remove) the store expects, and only once the agent has applied them; before that, even no status at all reads as still in progress.
- **Slow or stuck** ([ADR-0049](../adr/0049-downloads-dont-count-as-being-stuck.md)): a start fails once it hasn't got any further for `EINSORA_PROVISION_TIMEOUT` (30 minutes), or after 24 hours in all. Getting further is a step it hadn't been at, or more bytes of an image or model than it last said, which its agent reports (`Status.Progress`, only to a control plane whose sync answers carry `X-Einsora-Agent-Progress`); the hub keeps when that last was (`cluster.Progress`), in memory. A backend that can't tell, such as Kubernetes, has the whole start within the timeout. Each step that lasts 10 seconds is noted in the timeline, once an attempt.
- **A restart goes back to its download:** an endpoint's replica that restarts on its own (ADR-0040) prefers the machine that has it, even beside another replica, for its first three restarts in a row; then it goes wherever there's room. It keeps the download until then, also while it's queued for that room.
- **Native CPU on Macs:** CPU notebooks use the pinned native Jupyter environment, and CPU endpoints run llama.cpp with no GPU device (`--device none`). Owner code can still use Metal, so controller placement and the agent reserve the Apple GPU exclusively while one is active, including preparing or stopping. Its admission reason explains this; usage stays on its CPU class.
- **Machine identity:** the in-process agent's machine is found by the ID saved in `machine-id` next to the SQLite database, in the data directory with Postgres, or in `EINSORA_AGENT_STATE_DIR` (ADR-0043), never by hostname, so renaming the Mac changes only its label. Its owner and region never change.
- **After a restart**, the agent backend reports that it's settling until every machine in its region has reconnected (at most 45 seconds), and the controller admits nothing meanwhile. An unknown status decides nothing, not even the provisioning timeout; a machine that stays away is reported failed after 10 minutes.
- **One control plane per Lab**, on SQLite or Postgres ([ADR-0043](../adr/0043-a-lab-on-postgres.md)): machines reach it at `EINSORA_AGENT_URL` only, and its agent listener runs only while it leads the region. Once machines have joined, another control plane with the agent listener on a different host refuses to start without this one's agent CA; without the listener it would stand by, and machines couldn't reach it if it took over. Failover between hosts is the Datacenter profile's.
- **Agents keep syncing while they work:** applying runs beside the sync loop, and each driver call has a time limit, so a long image pull never makes a busy machine look offline. Anything worth reporting (a desired state applied, a workload's status changing, checked every 2 seconds) cuts the waiting sync short, so the controller hears it at once rather than when the long poll ends. A report that doesn't fit the machine is refused: the machine isn't offered for placement until a good one arrives, but it still gets its desired state.
- **Order:** FIFO with backfill. *Known gap:* large requests can starve, so aging is planned.
- **Fallbacks** ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)): after every waiting workload has tried its own class, those that didn't fit try their fallbacks, in order, once they've waited `fallback_after` (see [Regions and fallback placement](#regions-and-fallback-placement)).
- **Replicas** ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)): each of an endpoint's replicas is a workload of its own, placed, accounted, and limited like any other, with its own fallback. Among machines with room, one that holds none of its endpoint's other replicas is preferred, so one machine going away doesn't take the endpoint down; it's never a reason to wait. A replica that fails while it starts or runs restarts on its own ([ADR-0040](../adr/0040-replicas-that-restart-on-their-own.md)), and stopping the endpoint calls that off.
- **Moving back** ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)): after every waiting workload has had its turn, room left on a class asked for moves workloads back from their fallbacks, within the limits. An endpoint moves by itself, one replica at a time, never with nothing running: a replica there takes the place of one on a fallback (`replaces`), which is removed once it runs; the endpoint itself stops and starts again there (`restarting`, until it runs again) while another replica serves, with a replica added to serve meanwhile if there's room for two, removed when the endpoint runs again (or kept, and counted, if the endpoint failed). An endpoint alone with room only for itself, and every notebook and VM, gets a note instead, once: moving it would pause it or lose what's in memory, so its user moves it back. A replica that fails while taking another's place is removed, and that endpoint's moves pause for 10 minutes, as they do when an endpoint that started again lands on a fallback again.
- *Planned:* **invite lists** (ADR-0014; an invite-only machine counts as private until then), and **fair share** from usage accounting.
- **Backstop:** in the Datacenter profile, each tenant namespace also has a GPU `ResourceQuota`.

## Reconcile loop

`Controller.ReconcileOnce` runs every `EINSORA_CONTROLLER_INTERVAL`:

| Step | Picks up | Does |
|---|---|---|
| restart | failed | An endpoint's replica whose restart on its own is due ([ADR-0040](../adr/0040-replicas-that-restart-on-their-own.md)) goes to `pending`, as a new attempt, if it's still scheduled, its endpoint isn't stopped, the launch rules still allow it, and it fits its limits; otherwise a note says why. First in each pass, so it's placed in the same one. |
| admit | pending, queued | Place it (above) and go to `provisioning` in one transaction, then `Run` it; or go to `queued`, with the reason, if there's no room. First, finish moves back under way; last, start new ones with the room left. |
| observe | provisioning, running | Ready means `running`; an endpoint moving back (`restarting`) that's ready has the replica that served meanwhile removed in the same transaction, and if it landed on a fallback again, its moves pause. Provisioning but absent from the runtime: `Run` again (it's idempotent). A failure, a workload that vanished, or a start that's stuck releases resources and goes to `failed`; an endpoint's replica that fails this way is scheduled to restart on its own (10s, doubling, up to 5 restarts in a row; counted from 0 after a 10-minute run), with a note saying when, or that it won't. An unknown status (machine offline or reconnecting) is noted and decides nothing, not even the provisioning timeout; the agent backend reports a machine away for 10 minutes as failed. |
| park | stopping | Halt the VM, scale the notebook to 0, or remove the endpoint. Go to `stopped` once observed; one stopping only to move back (`restarting`) goes on to `pending` in the same transaction, if its limits allow, and is moving back until it runs again. |
| remove | deleting | Delete everything belonging to the workload, including volumes, then go to `deleted`. |

## What each kind becomes

**Datacenter** (built, in the tenant namespace `t-<slug>`):

| Kind | Objects | Stopped form |
|---|---|---|
| vm | `VirtualMachine`, with its root disk cloned from a DataSource | `runStrategy: Halted`, disk kept |
| notebook | `StatefulSet` + `Service`, with a 50Gi PVC | `replicas: 0`, PVC kept |
| endpoint | `InferenceService` using the `einsora-vllm` runtime | Deleted |

Every tenant also gets a namespace bundle: PSA baseline, a GPU `ResourceQuota`, a default-deny NetworkPolicy, Gateway ingress, and image-clone RBAC.

**Agents** (ADR-0013, ADR-0017, [ADR-0018](../adr/0018-linux-docker-driver.md), [ADR-0022](../adr/0022-llama-cpp-endpoints.md)). Built: `macos-native`
notebooks (Apple GPU or explicit CPU), MLX endpoints, and llama.cpp endpoints (Apple GPU or CPU); Linux `docker` notebooks
(CPU or NVIDIA), NVIDIA vLLM endpoints, and llama.cpp endpoints (NVIDIA or CPU). Linux/CUDA hardware validation is pending. Network enrollment is implemented ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md)); Linux VMs run on CPU classes, on Linux with `libvirt` ([ADR-0045](../adr/0045-linux-vms-with-libvirt.md)) and on Macs with `macos-vz` ([ADR-0047](../adr/0047-linux-vms-on-macs.md)); macOS guests and `macos-container` remain Phase 2. `sim` runs
nothing and is for development only.

| Kind | Mac | Linux |
|---|---|---|
| vm | Linux guest (`macos-vz`; on CPU classes, built); macOS guest (Metal; planned) | KVM guest (`libvirt`; on CPU classes, built; VFIO GPU planned) |
| notebook | Native JupyterLab in a sandbox (`macos-native`, Metal or explicit CPU; built), or a Linux container in its own VM (`macos-container`, CPU) | Container (`docker`, CUDA or CPU) |
| endpoint | MLX with safetensors, or llama.cpp with GGUF (`macos-native`, Metal or explicit CPU) | vLLM with safetensors (`docker`, NVIDIA), or llama.cpp with GGUF (`docker`, NVIDIA or CPU) |

## API

Every path is the caller's team's own (a team is a tenant). The dashboard uses the same API, and the CLI
reaches it with the commands listed. Within a team, members see and act on only their own workloads;
admins and the owner, on all of them ([ADR-0029](../adr/0029-teams-roles-and-invites.md)). The
instance's owner acts in another team by naming it in `X-Einsora-Team` (`EINSORA_TEAM` for the CLI);
anyone else naming another team gets a 404.

| Method and path | Does | CLI |
|---|---|---|
| `GET /v1/catalog` | Regions (the first is the default), the GPU and CPU classes the tenant may use, and images with what runs them | `einsora catalog` |
| `GET /v1/machines`, `GET /v1/machines/{id}` | The caller's machines, with the class each GPU runs as (`gpu_class`, ADR-0044), and public agent certificate status/expiry for network machines | `einsora machines` |
| `POST /v1/agent-enrollments` | Admins: create a fifteen-minute token for a new `name`, or renew an existing `machine_id`, in this listener's `region`. Local browser session + current `password` required; API tokens cannot mint credentials. **201**, token shown once | `einsora enroll-token` (local operator, private database) |
| `GET /v1/agent-enrollments`, `DELETE /v1/agent-enrollments/{id}` | Admins: list/revoke the team's enrollments; the list also says whether enrollment is enabled and its configured region; no token hashes or raw tokens in lists | `einsora enroll-token -list / -revoke` (local operator) |
| `POST /v1/machines/{id}/revoke-agent` | Admins: revoke its machine certificate and cancel pending renewal tokens | `einsora enroll-token -revoke-machine` (local operator) |
| `GET /v1/workloads` | The caller's workloads (a member's own; an admin's whole team); `include_deleted=true` adds deleted ones | `einsora workloads [-all]` |
| `POST /v1/workloads` | Launch: `name`, `kind`, `image_id`, `gpu_class`, `gpu_count`, and optionally `region`, `model_uri` (endpoints), `ssh_public_key` (VMs), `fallback` (up to 4 other classes, in order) with `fallback_after` (such as `10m`; at most `24h`), and `replicas` (endpoints, 1 to 8; all must fit the limits). **201**, pending. Takes an `Idempotency-Key` | `einsora launch [-fallback a,b -fallback-after 10m] [-replicas n]` |
| `GET /v1/workloads/{id}` | One workload; `include_deleted=true` finds a deleted one | (`einsora workloads`) |
| `POST /v1/workloads/{id}/stop` | Release a provisioning or running workload's GPUs; a notebook or VM keeps its disk. An endpoint's replicas stop with it, and those still waiting (its own too) go straight to `stopped`. **202**. Takes an `Idempotency-Key` | `einsora stop` |
| `POST /v1/workloads/{id}/start` | Queue a stopped or failed workload again (an endpoint's stopped or failed replicas too); all must fit the quota. **202**. Takes an `Idempotency-Key` | `einsora start` |
| `POST /v1/workloads/{id}/scale` | Set how many replicas an endpoint runs, itself included: `{"replicas": n}`, 1 to 8. New ones take the lowest free numbers, must fit the limits, and are added only while the endpoint waits or runs; removing deletes those not running first, then those on a fallback, then the highest-numbered ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)). A replica taking another's place isn't counted, and goes with it ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)). **202**. Takes an `Idempotency-Key` | `einsora scale` |
| `POST /v1/workloads/{id}/move-back` | Restart a workload provisioning or running on a fallback, so it runs on the class it asked for if that has room (its fallbacks apply as before): it stops, then starts again; on an endpoint, each of its replicas on a fallback. Must fit the limits of the class asked for. A notebook or VM loses what's in memory ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)). **202**. Takes an `Idempotency-Key` | `einsora move-back` |
| `DELETE /v1/workloads/{id}` | Remove it, with what it stored (an endpoint's replicas too); its timeline and export stay. **202** | `einsora delete` |
| `GET /v1/workloads/{id}/events` | Its timeline | `einsora events` |
| `GET /v1/workloads/{id}/logs` | Its output after the chunk `after`, with `notes`; `follow=true` waits up to 20 seconds for more ([ADR-0024](../adr/0024-workload-output.md)) | `einsora logs [-f]` |
| `GET /v1/workloads/{id}/export` | Everything recorded about it, as one JSON file | `einsora export` |
| `POST /v1/workloads/{id}/access` | A one-time link that opens a running notebook, an endpoint's API base URL while any of its replicas runs, or the address and one-time `ticket` for one SSH connection to a running VM ([access proxy](#opening-workloads-the-access-proxy)) | `einsora ssh` (and the dashboard's **Open** and **API connection**) |
| `GET /v1/auth/me` | Who the caller is, the team the request acts in, and their `role` (owner, admin, or member) | |
| `POST /v1/auth/login`, `POST /v1/auth/logout`, `POST /v1/auth/password` | Sign in, sign out, and change the password (local accounts) | (the dashboard) |
| `GET /v1/tokens`, `POST /v1/tokens`, `DELETE /v1/tokens/{id}` | The caller's API tokens: list, create (shown once), and revoke (local accounts) | (the dashboard) |
| `GET /v1/teams`, `POST /v1/teams` | Teams: the owner lists every team and creates them (`slug`, `name`, `trusted`, `gpus` of each class, default 2); anyone else lists their own. **201** | `einsora teams [create]` |
| `GET /v1/members`, `PATCH /v1/members/{id}` | Admins: the team's accounts, and changing one's `role` or `disabled`. Disabling ends its sessions and API tokens at once; its workloads keep running | `einsora members [set]` |
| `GET /v1/invites`, `POST /v1/invites`, `DELETE /v1/invites/{id}` | Admins (only the owner invites into a trusted team): the team's invites (never their tokens), inviting an `email` as `member` or `admin` (**201**, the token shown once; the link is `/invite#<token>`), and revoking one not yet used | `einsora invites [create, revoke]` |
| `GET /v1/quotas`, `PATCH /v1/quotas/{class}` | The team's GPU limits per class: its quota and total in use, the cap per person, and the caller's own limit and use (admins also see accounts' own limits). Change `max_gpus` (the instance's owner) or `per_person_max_gpus` (admins; `null` removes it) ([ADR-0030](../adr/0030-gpu-limits-and-usage-reports.md)) | `einsora quotas [set]` |
| `PUT /v1/members/{id}/quotas/{class}`, `DELETE /v1/members/{id}/quotas/{class}` | Admins: give an account its own limit on a class (`max_gpus`), or remove it (local accounts) | `einsora quotas set <class> -member … -max n\|none` |
| `GET /v1/usage`, `GET /v1/usage/teams` | Hours of what ran over `from` to `to` (dates, UTC, both included; this month so far by default), by person, class, and region: a member's own, or the whole team's for admins. `/teams`: every team's totals, for the owner. Never money | `einsora usage [-teams]` |
| `GET /v1/usage/requests` | Model requests to the caller's endpoints (the team's, for admins) over `from` to `to`, per endpoint and credential: requests, errors, and tokens as the model server reported them, plus requests that reported none ([ADR-0033](../adr/0033-request-and-token-counts.md)), and requests refused for a key's rate limit (`limited`; [ADR-0034](../adr/0034-rate-limits-per-endpoint-key.md)) | `einsora usage -requests` |
| `GET /v1/workloads/{id}/keys`, `POST /v1/workloads/{id}/keys`, `PATCH /v1/workloads/{id}/keys/{key}`, `DELETE /v1/workloads/{id}/keys/{key}` | An endpoint's keys: list (never their values), make one (`name`, `expires_in_days`: 0 never, at most 366; `requests_per_minute`: 0 none, at most 100,000; **201**, the key shown once), change a key's `requests_per_minute`, and revoke one. Anyone who may see the endpoint. A key calls only that endpoint's model API, through the access proxy ([ADR-0032](../adr/0032-endpoint-api-keys.md)); over its rate limit, `429` with `Retry-After` ([ADR-0034](../adr/0034-rate-limits-per-endpoint-key.md)) | `einsora keys [create, limit, revoke]` |
| `GET /v1/activity`, `GET /v1/activity/export` | The team's activity log, newest first (`limit`, `before`, and `user` for admins): every changing action, refused ones too, with its request ID. A member gets their own. The export is a period's whole log as one JSON file (`from`, `to`), and is recorded too ([ADR-0031](../adr/0031-activity-log.md)) | `einsora activity [export]` |
| `POST /v1/invites/preview`, `POST /v1/invites/accept` | Without an account: the team, email, and role a `token` is for; and accepting it with a `password`, which creates the account and signs in (**201**, session cookie). CSRF header required, and limited like sign-in | (the dashboard's `/invite` page) |
| `GET /healthz`, `GET /readyz` | Alive, and ready (the store answers; otherwise 503 with `Retry-After`) | |

CLI commands take a workload's name or ID: a name is looked up among the caller's workloads (`GET
/v1/workloads`), and one shared by several is refused with their IDs. An endpoint's replicas share its
name, which names the endpoint. `-json` prints what the API returned.

**Replicas are managed through their endpoint** ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)):
stop, start, delete, scale, move back, opening, and endpoint keys on a replica are refused (`400`), naming its endpoint.
Stopping an endpoint ends a move back under way: the replica taking a place is removed, and a restart is called off.

## API conventions

- Versioned under `/v1`. JSON only, and unknown fields are rejected.
- Errors look like `{"error": {"code", "message", "request_id"}}`. The codes are `invalid_request` (400), `unauthenticated` (401), `forbidden` (403), `not_found` (404), `conflict`, `quota_exceeded`, `invalid_transition`, `idempotency_key_in_use` (409), `idempotency_key_reused` (422), and `too_many_requests` (429, with `Retry-After`).
- Every response carries `X-Request-ID`, which the server always generates. The ID is on every log line for that request, along with the tenant and subject once the request is authenticated. A caller's own `X-Request-ID` is logged as `client_request_id` if it's safe (`[A-Za-z0-9._-]`, at most 64 characters), and dropped otherwise.
- `GET /v1/workloads` and `GET /v1/workloads/{id}` take `include_deleted=true` to include deleted workloads, whose history stays available.
- `POST /v1/workloads/{id}/access` returns a one-time link that opens a running notebook through the access proxy (above), or a one-time ticket for an SSH connection to a VM. It's the only API that hands out a way into a workload, and it never returns the workload's own token.
- Unexpected errors return **500** with a generic message and the request ID. The full error goes only to the operator's log.
- Async actions return **202** and the current state.
- Another tenant's object is always **404**.
- IDs are UUIDv7. Runtime object names derive from IDs, never from user input.
- Workload responses include `created_by` (who launched it), `region` and, once admitted, `placed_class`, and on agents `machine_id` and `driver`. `gpu_class` is the class requested; the two differ only after an opt-in fallback. A workload with fallbacks shows `fallback` and `fallback_after` (such as `10m0s`). An endpoint shows `replicas`, how many it runs (itself included); each of its other replicas shows `replica_of`, the endpoint's ID, and `replica`, its number (2 to 8).
- Timeline events include the `attempt`, `placed_class`, and `machine_id` the workload had then, and usage records in an export their `attempt`: what usage accounting counted ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)).
- Create takes an optional `region`, checked against the catalog's regions (the first is the default). The class must be offered there, and the image must have a runtime for the class's accelerator.
- `GET /v1/catalog` lists regions, the classes the tenant may use, and images. Each image runtime shows its accelerators and, for an endpoint, its `server` and the `model_format` it loads (`safetensors` or `gguf`), never a runtime's internal refs. An endpoint's `model_uri` is `hf://org/model`, or `hf://org/model-GGUF:TAG` to name one GGUF quantization, or `s3://bucket/prefix`.
- `GET /v1/machines` and `GET /v1/machines/{id}` list the caller's own machines: name, region, system, CPUs,
  memory, GPUs, sharing level, how many of the caller's workloads hold each, and `status` (online if its
  agent was seen in the last 3 minutes, from the store's `last_seen_at`: the API never asks a machine).
  Read-only: machines register through their agent. Another tenant's machine is a 404.
- **`Idempotency-Key`** ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md), the IETF draft): launch, stop, start, scale, and move back take one (1 to 255 visible ASCII characters, quoted or not); every other route refuses it with 400, because their answers hold secrets or aren't kept. A key is its team's and sender's. The same key and request within 24 hours get the first answer with `Idempotent-Replayed: true`, and nothing runs again; a different request with it is 422, and one still running 409 with `Retry-After: 1`. A kept answer goes only to someone who can still see its workload; after a change of role or account, it's 404. Only answers below 400 are kept, so a failed request can be sent again with its key; one claimed by a request that never answered frees itself after 2 minutes, and the request that takes it over answers for it: the first, if it ends late, neither answers for it nor releases it.
- **Every 503 carries `Retry-After`**: `readyz`, the access proxy, endpoints, and the agent listener. The CLI sends a request again on 502, 503, 504, 429, or a lost connection, waiting a random time up to a doubling bound (0.5 s to 8 s, 4 attempts) and never less than `Retry-After` (giving up at once if that's over 10 seconds), but only reads, `PUT`, `DELETE`, and requests with a key; `launch`, `stop`, `start`, and `scale` send one.

## Failure modes

| Failure | Effect | Notes |
|---|---|---|
| Two controllers for one region | Only one reconciles: each takes the lease `controller:<region>` in the store (three intervals, at least 30 seconds), and another stands by until it's free. The leader renews it in the background every third of that time, so a long pass never lets it lapse; if another holds it, or renewing fails for two thirds of its time, the leader cancels what it's doing and stops, so its supervisor restarts it as a standby. A clean stop releases the lease once the in-process agent has stopped too, so a standby takes over at once. With the agent backend, the in-process agent runs only in the leader, an OS lock on its state directory keeps it to one agent per machine whatever the timing, and machines get their reconnect window from when the leader starts leading. Leases use each controller's clock, so controllers sharing Postgres need synchronized clocks (chrony). | Built |
| Controller down | New work stays `pending`; running workloads are unaffected | A workload that dies meanwhile stays `running` in the records until the controller returns. Usage accounting corrects for it later (Phase 5). |
| Store down | API not ready (503, with `Retry-After`); the controller pauses; workloads keep running | |
| Runtime unreachable (the Kubernetes API; for agents, see "Agent offline") | Admission and observation stop for that runtime | Each affected workload gets one note in its timeline (`couldn't check for free GPUs`, `couldn't read its status`). A provisioning workload still fails at the provisioning timeout. |
| A GPU class or image removed from the catalog | Waiting workloads fail with `can't start: … is no longer offered by this installation` | *Known gap:* a running or stopping workload of that class can't be parked, because releasing it rebuilds its objects from the catalog. Its timeline says so, and the operator has to restore the entry. Planned: release from what the runtime already has. |
| Agent offline (laptop closed, machine asleep) | It isn't offered for placement. Its workloads' status reads as unknown, noted once in their timelines (`its machine is offline; waiting for it to reconnect`). After 10 minutes offline, a provisioning or running workload fails (`its machine has been offline for over 10m0s`) and a stopping one is stopped, so neither stays accounted or holds quota; the machine stops them when it returns. VMs and notebooks that ran there wait for it (`waiting for its machine to come online: its disk is there`). | Built |
| A running workload stops by itself (shut down from inside, or by its runtime) | It fails: `it stopped by itself` | Built |
| `einsora` restarts while native workloads run | Their processes keep running in their own process groups; `macos-native` finds them again from each workload's state file (process ID and start time, so a reused process ID is never mistaken for one). Access-proxy sessions are in memory, so open tabs need opening again from the dashboard. | Built |
| Node or machine lost | Its workloads go to `failed` | |
| One region down | Only that region is affected | ADR-0009 |
| GPU busy | `queued`, or placed on an opted-in fallback | ADR-0010 |
| Owner reclaims a shared machine | Guest workloads are preempted, then re-queued if the user opted in | ADR-0014 (planned) |

## Regions and fallback placement

*Built:* every workload, machine, and usage record has a `region`; create takes one; each controller reconciles one region (`EINSORA_REGION`) and never sees, counts, or admits another's workloads. Workloads record `placed_class` and `machine_id` at admission, in the same transaction as the move to provisioning; capacity is counted per region by placed class (or by requested class for a workload holding GPUs without a recorded placement, so it's never under-counted), and usage is accounted by placed class. A machine hosts only workloads in its own region, and only its owner's unless it's in a community pool (`Machine.CanHost`). Fallback placement is built too ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)).

- **Regions** ([ADR-0009](../adr/0009-regions-global-control-plane-regional-cells.md)): every workload gets an immutable `region`, and Solo has one region, `local`. In a datacenter, one controller runs per region (`EINSORA_REGION`).
- **Fallback placement** ([ADR-0010](../adr/0010-fallbacks-cpu-placement-and-inference-failover.md), [ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)): `fallback` is an ordered list of up to 4 other classes (CPU classes are named, such as `cpu-4c-16g`), each one the workload could launch on (an endpoint's must load the same model format), tried once it has waited `fallback_after` since it began waiting. Admission gives every waiting workload its own class first, then tries fallbacks in a second round, so freed GPUs go to requested-class waiters first. For each fallback in order: the launch rules, then the team's and the creator's limits for that class (checked again in the transaction that places it), then room; the first that passes is used, and its admission says so and why (`on a fallback it accepted, as l40s-48gb had no room for 10m0s`). If none passes, one note says why for each (`has no room`, `would take the team or its creator past their … limit`), without counts. The stores refuse to place a workload on a class it neither asked for nor listed. Once the class it asked for has room again, a workload on a fallback is moved back (an endpoint) or told so (a notebook or VM), as above ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)). Placement happens in one place, the controller's `place` step.
- **Inference failover** happens per request in the access proxy (the inference gateway), between an endpoint's replicas, not in the controller ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)).

## Next resources

- **Machines** (agents): the in-process agent registers this machine and reports its inventory (built). The `/v1/machines` API, `einsora machines`, and the dashboard's Machines page (built). Network enrollment/renewal and revocation are built (ADR-0027); dashboard enrollment is built (0027); sharing levels (Phase 4) remain.
- **Users, teams, invites**: local accounts, teams, roles, invites, limits per person, and the activity log (built, ADR-0029, ADR-0030, ADR-0031)
- **Models:** `einsora-ml ingest` validates, then caches per machine or region (Phases 2 and 5)
- **Access:** the access proxy opens notebooks and serves endpoints to API tokens and endpoint keys (built, ADR-0017), on any of the region's machines through their agents' relays (built, ADR-0035), on the control plane's machine or, with a domain for workloads, from other computers over HTTPS (built, ADR-0036), and SSH into VMs the same way (built, ADR-0046).
- **Usage API:** `GET /v1/usage` and `/v1/usage/teams`, hours per person, team, and class, never money (built, ADR-0030); fair share on top (Phase 4)
- **Logs** ([ADR-0015](../adr/0015-logs-and-transparency.md)): workload output (native and Docker, [ADR-0024](../adr/0024-workload-output.md), with bounded local retention and explicit gaps in [ADR-0025](../adr/0025-bounded-driver-output.md)), and the per-team activity log (built, [ADR-0031](../adr/0031-activity-log.md))
- **Operations:** `/metrics`, admission aging (Phase 5). Leader election is the region lease (built).

## Network agent transport foundation

`internal/agent/transport` implements the existing `protocol.Conn` over HTTPS and adapts
`Hub.Sync`/`Hub.Output` ([ADR-0026](../adr/0026-agent-https-transport.md)). TLS 1.3 client certificates
carry a single canonical machine URI, and a mandatory authorization policy checks registration,
region, and revocation on each request and before returning a long poll. Certificate dates are
checked again on established connections, after body decoding before dispatch, and at response
delivery. The client checks the server's dates before connection reuse and after long polls too.
Per-machine concurrency limits leave separate room for Sync and Output, and global limits bound syncs, in which every online machine waits (4,096), apart from everything else (128); overload gets
429 with Retry-After. Request bodies cannot choose the machine identity.

Strict JSON and wire/output limits protect the adapter; errors carry server-generated request IDs.
The client requires explicit trust roots and verified hostname/certificate authentication, refuses
redirects and ambient proxies, and preserves cancellation for the existing agent retry loop.
The hub still computes intent from the store, scopes output to its placed machine/tenant/region,
and never installs a remote worker's Unix socket as a local proxy target.

**The relay** ([ADR-0035](../adr/0035-relay-to-other-machines.md), `transport/relay.go`): a remote agent
also keeps `POST /agent/v1/relay` open, upgraded (`101`, `einsora-relay/1`) after the same authorization,
and serves HTTP/2 on it with the roles reversed. Each connection the access proxy makes to a workload on
that machine is one stream, `POST /relay/v1/workloads/{id}`, which the agent connects only to a ready
workload's own Unix socket (`Agent.Socket`). The hub (`Hub.Relay`) keeps one relay per machine, and
`Hub.Target` uses it only for a workload the store placed there, that the hub told the machine to run,
and that its agent reports ready, with the token from the agent's sync, kept in memory only. Relay set-up
has its own room in the per-machine limits. Every 10 seconds the listener authorizes the machine again
and closes the relay, with its streams, if that fails; the agent reconnects with backoff (up to a
minute). A machine sets up its relay at most once every 5 seconds: the listener refuses a sooner one
(`429 relay_too_soon`, with `Retry-After`) before it asks the store anything, counting only set-ups that
passed authorization, and the agent never connects sooner, and waits as long as it's told. Pings find
a dead relay within 45 seconds; at most 256 streams are open per machine, and one the control plane closes is
over there too, even if the workload never closes its end. Once a machine's relay has
been gone for 20 seconds while it's online, its running workloads' timelines say they can't be opened
or called, and say so again when it's back, once each per outage: the hub reports it
(`Hub.Reachable`, the optional `cluster.Reachability`), and the controller notes it, reading what it
last noted from the timeline when it starts leading.

This component has real TLS/hub integration tests. Enrollment, persisted CA/certificate policy,
revocation commands, listener configuration, and `einsora agent` are implemented in
[ADR-0027](../adr/0027-agent-enrollment-and-credentials.md). The listener remains disabled unless configured.

The [Lab agent runbook](../runbooks/lab-agents.md) configures the regional listener and operator flow.
`POST /agent/v1/enroll` uses server-authenticated TLS with an operator-pinned CA before sending a
bootstrap token. Only that route permits an absent client certificate; Sync/Output retain verified
mutual TLS. The store persists token hashes, current certificate fingerprints and revocation.
The agent saves its pending key before enrollment and keeps the same machine ID during renewal.
A running agent renews its own certificate two thirds through its life, with `POST /agent/v1/renew`
over its mTLS connection ([ADR-0028](../adr/0028-automatic-agent-certificate-renewal.md)); manual
renewal with a token is for expired or revoked certificates. Cached remote capacity and the Machines API also check certificate validity/revocation.
The dashboard's Machines → Agent enrollment page provides password-confirmed join/renewal tokens,
one-time in-memory secrets and history. Machine views expose only certificate status, expiry and
revocation timestamps; local agents omit this metadata. Revocation requires confirmation. Passwords
and tokens are excluded from query/mutation caches and storage, and navigation cancels pending
creation. Generated commands bind `-machine-id` before a worker changes its identity, and renewal
preserves its current key until a replacement succeeds. Notebooks and endpoints on remote machines
open through the relay (above).
