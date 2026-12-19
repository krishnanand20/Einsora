# Architecture Decision Records

Short records of decisions that are expensive to reverse. To write one, follow
[docs/playbooks/write-an-adr.md](../playbooks/write-an-adr.md). Claude Code users can run `/new-adr`.

ADRs are history, so they're never rewritten. When a later decision changes an earlier one, the earlier
ADR gets a banner at the top saying what still applies. **Read the newest ADRs first:** 0011 to 0020
define today's product. ADRs keep the names of their time: 0001 to 0019 use the working name "Tensora"
(`TENSORA_*`, `tensora.io/*`, the `tensora` binary), and 0020 uses "TensoraFi". The product is
**Einsora**; [ADR-0020](0020-name-and-licence.md) and [ADR-0021](0021-rename-to-einsora.md) map the old
identifiers to Einsora's.

| # | Decision | Status |
|---|---|---|
| [0011](0011-free-for-everyone.md) | **Free for everyone:** no pricing, no billing, open source | Accepted |
| [0012](0012-deployment-profiles.md) | **Deployment profiles:** Solo, Lab, Datacenter | Accepted (SQLite store and local accounts built; the rest planned) |
| [0013](0013-node-agent-and-apple-silicon.md) | **Node agent and drivers; Apple Silicon Macs as first-class hosts** | Accepted (machines, accelerators, Apple and CPU classes, per-platform runtimes, the in-process agent, and the `macos-native` and `docker` drivers in code; VM drivers planned) |
| [0014](0014-sharing-idle-compute.md) | **Sharing idle compute:** private, invite-only, community pools | Accepted (sharing level stored per machine; enforcement planned) |
| [0015](0015-logs-and-transparency.md) | **Logs and transparency:** complete, exportable, nothing hidden except secrets | Accepted (timeline, export, CLI built; output and activity logs planned) |
| [0016](0016-agent-protocol-and-machine-placement.md) | **Agent protocol and machine placement:** one long-polled `Sync`, desired state from the store, a runtime-neutral backend, placement in the controller | Proposed (in-process agent, agent backend, and placement built; network transport Phase 2) |
| [0017](0017-local-workload-access-and-native-drivers.md) | **Workload access and native drivers:** open workloads through an access proxy at their own `*.localhost` host with one-time tickets; native drivers are supervised, sandboxed processes | Proposed (proxy, process supervisor, and `macos-native` notebooks, MLX endpoints, and llama.cpp endpoints built); extended by 0036 |
| [0018](0018-linux-docker-driver.md) | **Linux Docker driver:** local Engine API, owner-only containers, physical NVIDIA UUIDs, private socket access, durable recovery | Proposed (implemented; live Linux/CUDA validation pending) |
| [0019](0019-driver-specific-runtime-selection.md) | **Driver-specific runtimes:** choose by accelerator and driver; native CPU notebooks reserve Metal access explicitly | Proposed (implemented; real CPU/Metal notebook tests) |
| [0020](0020-name-and-licence.md) | **Name and licence:** the product is TensoraFi, renamed everywhere in one change; MIT licence | Accepted (name superseded by 0021; MIT still applies) |
| [0021](0021-rename-to-einsora.md) | **Rename to Einsora:** a US mark TENSORA is registered in the same class; every identifier renamed in one change | Accepted |
| [0022](0022-llama-cpp-endpoints.md) | **llama.cpp endpoints:** one pinned release (checked by SHA-256 on Macs, by digest in Docker), a separate GGUF endpoint image, one quantization per source, no silent CPU offload | Proposed (implemented; real Metal and Linux runs pending) |
| [0023](0023-releases-and-packaging.md) | **Releases and packaging:** GoReleaser from tags on `main`, checksums signed with Sigstore (keyless), an install script that checks them, packages, a Homebrew formula built from source (no notarization), and `einsora service` as the user | Proposed (built; `v0.1.0-rc.1` and `v0.1.0-rc.2` released) |
| [0024](0024-workload-output.md) | **Workload output:** agents ship stdout and stderr with an `Output` call at confirmed offsets; the control plane keeps it in the store, credentials removed, 14 days and 64 MiB per workload; lost, trimmed, and uncollected output is always said | Proposed (built for macos-native; docker next) |
| [0025](0025-bounded-driver-output.md) | **Bounded driver output:** Docker collection, durable local offsets, block reclamation, and explicit output gaps | Proposed (implemented; live Docker verification pending) |
| [0026](0026-agent-https-transport.md) | **Agent HTTPS transport:** verified machine URI identities, per-request authorization, bounded Sync/Output, and safe cancellation | Proposed (implemented; enrollment in 0027) |
| [0027](0027-agent-enrollment-and-credentials.md) | **Agent enrollment:** pinned regional CA, private persisted keys, one-time tokens, same-machine renewal and revocation | Proposed (implemented; mixed-machine verification pending) |
| [0028](0028-automatic-agent-certificate-renewal.md) | **Automatic certificate renewal:** agents renew their own certificate over mTLS two thirds through its life; a lost answer is fetched again with the saved key; no restart | Proposed (built; mixed-machine verification pending) |
| [0029](0029-teams-roles-and-invites.md) | **Teams, roles, and invites:** a team is a tenant; owner, admin, and member roles; members see only their own workloads; one-time invite links, no email; the owner acts in any team | Proposed (built) |
| [0030](0030-gpu-limits-and-usage-reports.md) | **GPU limits and usage reports:** the team's quota (owner), a cap per person and accounts' own limits (admins); hours of what ran per person and team, never money; access-proxy sessions end with their account | Proposed (built) |
| [0031](0031-activity-log.md) | **Activity log:** every changing API action in a team, refused ones too, with its request ID; never bodies, passwords, or tokens; admins read the team's, members their own; append-only | Proposed (built) |
| [0032](0032-endpoint-api-keys.md) | **Endpoint API keys:** a key calls one model endpoint's API and nothing else; made by whoever may see the endpoint, acting for them while they may; hashed, shown once, revocable, recorded | Proposed (built) |
| [0033](0033-request-and-token-counts.md) | **Request and token counts:** the inference gateway counts each model request per endpoint, credential, and hour: requests, errors, and tokens as the model server reported them, never guessed | Proposed (built) |
| [0034](0034-rate-limits-per-endpoint-key.md) | **Rate limits per endpoint key:** an optional limit in requests a minute per key, a token bucket at the gateway; over it, `429` with `Retry-After` and `x-ratelimit-*` headers, counted as limited | Proposed (built; failover next) |
| [0035](0035-relay-to-other-machines.md) | **A relay to workloads on other machines:** each remote agent keeps an outbound connection, upgraded to HTTP/2 with the roles reversed, through which the access proxy opens connections to that machine's ready workloads, and nothing else there | Proposed (built) |
| [0036](0036-opening-workloads-from-other-computers.md) | **Opening workloads from other computers:** `EINSORA_ACCESS_URL` puts workloads at `w-<id>.<a domain of yours>`, over HTTPS from the proxy's own wildcard certificate (read again when renewed) or a trusted proxy; `__Host-` sessions, same-site pages treated as foreign, and the dashboard's session refused from other sites | Proposed (built) |
| [0037](0037-fallback-placement-and-safe-retries.md) | **Fallback placement and safe retries:** fallbacks are named classes, tried after the requested ones in a second round, within the limits of the class they run on; usage per placement; `Idempotency-Key` on launch, stop, and start; `Retry-After` on every 503; the CLI retries what's safe | Proposed (built) |
| [0040](0040-replicas-that-restart-on-their-own.md) | **Replicas that restart on their own:** an endpoint's replica that fails while it starts or runs restarts after 10s, then twice as long each time (as Kubernetes' back-off), counting from 0 after a 10-minute run; after 5 restarts in a row it stays failed for its user, since GPUs are shared; stop calls restarts off; notebooks and VMs don't restart on their own | Proposed (built) |
| [0041](0041-backups-that-restore-into-sqlite-or-postgres.md) | **Backups that restore into SQLite or Postgres:** `einsora backup` writes everything in the store to one zip (JSON Lines per table, a manifest with each table's SHA-256) from one snapshot while Einsora runs; `einsora restore` loads it into an empty SQLite or Postgres database in one transaction, migrating an older backup forward; sign-ins and the agent CA's private key are left out | Proposed (built) |
| [0039](0039-moving-back-from-a-fallback.md) | **Moving back from a fallback:** an endpoint moves back to the class it asked for by itself, one replica at a time and never with nothing running (a replica there takes a fallback one's place; the endpoint restarts while another serves); notebooks and VMs are told their class has room and move back when their user asks (`move-back`) | Proposed (built) |
| [0038](0038-endpoint-replicas-and-request-failover.md) | **Endpoint replicas and request failover:** an endpoint runs 1 to 8 replicas, each a workload of its own, managed through the endpoint (launch, stop, start, delete, `scale`) and placed on different machines when there's room; the gateway sends each request to the least busy replica on the class asked for, then to fallbacks, and fails over before the first byte, with a circuit breaker | Proposed (built) |
| [0001](0001-kubernetes-kubevirt-gpu-operator.md) | Kubernetes, KubeVirt, and the GPU Operator | Accepted; Datacenter profile only (0012) |
| [0002](0002-k3s-single-node-first.md) | k3s with embedded etcd | Accepted; Datacenter profile only (0012) |
| [0003](0003-language-split.md) | Go for the core platform, Python for the ML layer, TypeScript for the dashboard | Accepted |
| [0004](0004-untrusted-code-in-vms-or-kata.md) | Untrusted code runs only behind strong isolation (VMs, Kata) | Accepted; generalized by the trust matrix (0014) |
| [0005](0005-storage-longhorn-then-ceph.md) | Longhorn, then Rook-Ceph | Accepted; Datacenter profile only (0012) |
| [0006](0006-bill-on-allocation.md) | Account usage on allocation, not utilization | **Superseded in part by 0011** (no billing; accounting kept) |
| [0007](0007-gateway-api-on-cilium.md) | Gateway API on Cilium | Accepted; Datacenter profile only (0012) |
| [0008](0008-postgres-intent-kubernetes-runtime.md) | The store owns intent, the runtime owns runtime state, a controller reconciles | Accepted; generalized by 0012 and 0013 |
| [0009](0009-regions-global-control-plane-regional-cells.md) | Regions: one control plane, independent regional cells | Accepted; reframed for self-hosting by 0011 and 0012 (regions in the data model, catalog, API, and controller) |
| [0010](0010-fallbacks-cpu-placement-and-inference-failover.md) | Fallbacks: CPU placement and inference failover | Accepted; "billed" reads as "accounted" (0011); placement fallback, `Idempotency-Key`, and `Retry-After` as 0037 built them; failover between an endpoint's replicas as 0038 built it; moving back as 0039 built it (fallback models, the shared pool, and other regions planned) |

Statuses run Proposed → Accepted → (Superseded by NNNN | Deprecated). Never delete an ADR; supersede it.
