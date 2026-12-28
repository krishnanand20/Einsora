# Glossary

| Term | Meaning |
|---|---|
| **Access proxy** | Opens a running workload's web UI in the browser at its own host, so its code can't act with the dashboard's session: `w-<id>.localhost:<port>` on the control plane's machine, or `w-<id>.<a domain of yours>` from other computers, over HTTPS (`EINSORA_ACCESS_URL`, ADR-0036). It adds the workload's own token itself, so the token is never in a URL (ADR-0017). |
| **Access ticket** | A one-time link from `POST /v1/workloads/{id}/access`, valid for 60 seconds, that the access proxy exchanges for a cookie for that workload's site only, or, for a VM, for one SSH connection (`einsora ssh`, ADR-0046). Only its hash is stored. |
| **Activity log** | Who did what in a team through the API (an audit log): every changing action, refused ones too, with its request ID; never passwords or tokens. Admins read and export the team's, members their own (ADR-0031). |
| **Admission** | The controller's decision to place a pending or queued workload onto free capacity |
| **Agent (node agent)** | Runs on each machine (Linux or macOS), reports its inventory, and runs workloads through drivers (ADR-0013). In Solo it runs inside the control plane's process; other machines will run `einsora agent` and dial out (Phase 2). It syncs with the control plane's agent backend (ADR-0016). |
| **Allocation (usage accounting)** | Time a resource is reserved for a workload in a metered state, whatever its utilization. Used for quotas and fairness, never money (ADR-0011). |
| **API token** | A credential for the CLI and scripts (`tsk_…`), made on the dashboard's API tokens page. Shown once, stored only as a hash, revocable, and optionally expiring. |
| **Apple Silicon** | Apple's M-series chips. Their GPU is used through **Metal**, and CPU and GPU share **unified memory**. |
| **Backup** | One file holding everything in the store, made by `einsora backup` while Einsora runs; `einsora restore` loads it into an empty SQLite or Postgres database (ADR-0041). It leaves out sign-ins and the agent CA's private key, and workloads' own disks |
| **CDI** | Containerized Data Importer (Datacenter): imports and clones VM disk images into PVCs (DataVolume, DataSource) |
| **Cell** | One region's runtime (agent machines or a Kubernetes cluster), its storage, and its regional controller (ADR-0009) |
| **Cilium** | eBPF-based CNI providing networking, NetworkPolicy, kube-proxy replacement, and Gateway API (Datacenter) |
| **Community pool** | A Einsora instance where hosts lend idle machines to any of its users (ADR-0014) |
| **DataSource** | A CDI object naming a "golden" disk that VM disks are cloned from (Datacenter) |
| **DCGM** | NVIDIA Data Center GPU Manager. Its exporter publishes GPU metrics. |
| **Desired state** | What a machine should be running, parking, or removing, worked out from the store on every sync, so a restart never loses it (ADR-0016) |
| **Driver** | The part of the agent that runs one kind of workload on one OS, for example `macos-native`, `macos-vz`, `docker`, or `libvirt`; `sim` runs nothing, for development. Each driver's isolation (strong or weak) is set by the control plane, never by the agent. |
| **Endpoint key** | A key (`tek_…`) that calls one model endpoint's API, and nothing else in Einsora: for an app, instead of an API token. Made on the endpoint's page or with `einsora keys create`; shown once, revocable (ADR-0032). |
| **Export (workload export)** | One JSON file (`einsora.workload-export/v1`) with everything recorded about a workload: inputs, timeline, usage, and redactions. `einsora export <id>`, or **Download full log** in the dashboard (ADR-0015). |
| **Fallback** | An opt-in substitute (another GPU class, CPU, machine, replica, model, or region) used when the requested one is unavailable (ADR-0010) |
| **Gateway API** | The Kubernetes ingress API that succeeds Ingress (Datacenter) |
| **GGUF** | A code-free model file format used by llama.cpp: one file holds the weights, tokenizer, and chat template. A repository usually holds several quantizations of one model; an endpoint names one, as in `hf://org/model-GGUF:Q4_K_M`. `einsora-ml validate --format gguf` checks it (ADR-0013), and the `gguf-endpoint` image serves it (ADR-0022). |
| **GPU class** | A catalog entry for what a workload runs on (`l40s-48gb`, `apple-silicon-32gb`, `cpu-4c-16g`), with its accelerator kind and the regions offering it. An NVIDIA class lists the cards it takes, or takes any card by its memory (`nvidia-12gb`, ADR-0044). CPU classes are classes too. |
| **GPU Operator** | NVIDIA operator that installs the driver, toolkit, device plugins, vfio-manager, MIG manager, and DCGM (Datacenter) |
| **Host** | The owner of a machine that runs workloads. Can see guest data on their own machine. |
| **Inference gateway** | The proxy in front of endpoints: endpoint keys (ADR-0032), request and token counts (ADR-0033), and rate limits per key (ADR-0034) are built into the access proxy, with failover between an endpoint's replicas (ADR-0038; ADR-0010) |
| **Intent** | What a user asked for, recorded in the store. The controller makes the runtime match it. |
| **Inventory** | What a machine's agent reports: OS, CPUs, memory, GPUs, the drivers it has, and what Einsora may use (the rest stays the owner's). It never decides the machine's owner, region, or sharing. |
| **Invite** | A one-time link (`/invite#<token>`) that makes an account in a team, for one email address and role, within 7 days. Admins make them; Einsora sends no email (ADR-0029). |
| **IOMMU** | CPU feature (Intel VT-d, AMD-Vi) that isolates device DMA; required for passthrough |
| **Isolation (strong or weak)** | How well a driver separates a workload from its host: strong (a VM, or a container in its own VM) or weak (a shared kernel, or the macOS sandbox). Weak isolation is only for the machine owner's own workloads (the trust matrix). |
| **Isolation tier** | In code today: `trusted` (owners) or `untrusted` (invited and community users) |
| **Kata Containers** | Runs each container inside a lightweight VM, giving containers a VM-grade boundary |
| **KServe** | Kubernetes model-serving layer. `InferenceService` is its main resource. (Datacenter) |
| **KVM** | Linux's hypervisor: it runs VMs on the CPU's own virtualization. Einsora drives it through libvirt (ADR-0045). |
| **Virtualization framework** | Apple's API for running VMs on a Mac. The `macos-vz` driver uses it through a small Swift helper built into `einsora` (ADR-0047). |
| **KubeVirt** | Runs VMs as Kubernetes objects (`VirtualMachine`) (Datacenter) |
| **Managed inference** | A host runs a catalog model server with validated weights, and users only send prompts. The safe way for untrusted users to use a Mac. |
| **Metal** | Apple's GPU API, used by MLX, llama.cpp, and PyTorch's MPS backend |
| **MetalLB** | Gives bare-metal clusters LoadBalancer IPs (Datacenter) |
| **Metered** | The workload states whose time is counted by usage accounting (`running`) |
| **Move back** | Moving a workload from a fallback to the class it asked for, once that has room. An endpoint moves by itself, one replica at a time, never with nothing running; a notebook or VM restarts when its user asks (ADR-0039). |
| **MIG** | Multi-Instance GPU: hardware partitioning of A100, H100, and later cards |
| **MLX** | Apple's array framework for machine learning on Apple Silicon. Uses safetensors weights. |
| **Notarization** | Apple's check of a macOS program before Gatekeeper lets it run when it arrives with the quarantine flag (from a browser or a Homebrew cask). It needs a paid Apple Developer Program membership, so Einsora's builds aren't notarized: install them with the script or the Homebrew formula (ADR-0023). |
| **Operator** | Whoever runs an Einsora control plane: an individual, a team, a company, or a pool operator |
| **Output (workload output)** | What a notebook or model server prints, its stdout and stderr, kept by the control plane for its owner: 14 days and up to 64 MiB per workload, with credentials in URLs removed. `einsora logs <workload> -f`, or the workload page's **Output** (ADR-0024). Never collected from inside VMs. |
| **Park** | Release a workload's GPUs while keeping its disks (VM halted, notebook scaled to 0) |
| **Passthrough** | Giving a VM exclusive, direct access to a whole PCI device through VFIO |
| **Placement** | Where a workload actually runs: region, machine, and `placed_class` |
| **Preempted** | (Planned) a workload stopped because a shared machine's owner reclaimed it (ADR-0014) |
| **Profile** | One of three ways to deploy the same product: **Solo**, **Lab**, or **Datacenter** (ADR-0012) |
| **PSA** | Pod Security Admission: per-namespace `privileged`, `baseline`, or `restricted` enforcement (Datacenter) |
| **Quantization** | A model stored at lower precision to save memory, such as GGUF's `Q4_K_M` (about 4.8 bits per weight) or `Q8_0`. A GGUF source names one by its tag. |
| **Quota (GPU limit)** | How many GPUs of a class may be held at once: by a team (set by the instance's owner), by each person in it, or by one account (set by the team's admins). The strictest applies (ADR-0030). Never a budget of money. |
| **Rate limit (endpoint key)** | The most requests a minute an endpoint key may send, in bursts of up to that many; over it, the gateway answers `429` with when to retry, and counts the request as *limited*. Optional per key; API tokens have none (ADR-0034). |
| **Reconcile** | One controller pass that makes the runtime match intent: restart, admit, observe, park, remove |
| **Redaction** | Replacing a secret (a password or token, for example inside a model URI) with `REDACTED` in an export. Every redaction is listed in the export, so nothing is removed silently. |
| **Region** | One location (a home, an office, a datacenter) within a deployment. Every workload lives in exactly one, and Solo has one called `local` (ADR-0009). |
| **Relay** | A remote agent's second outbound connection to the control plane, through which the access proxy opens connections to that machine's ready workloads, and nothing else on it. Nothing listens on the machine, so it works behind NAT (ADR-0035). |
| **Replica** | One of an endpoint's 1 to 8 copies, each a workload of its own with its own placement, timeline, and usage. The endpoint is replica 1; the others are stopped, started, scaled, and deleted with it, and the gateway fails each request over between them (ADR-0038). |
| **Request ID** | An ID the server generates for every request, returned in `X-Request-ID` and in error bodies (`request_id`). The same ID is on every log line for that request, with the tenant and subject, so an operator can find exactly what happened and check whose request it was. |
| **Restart on its own** | What an endpoint's replica does when it fails while it starts or runs: it starts again after 10 seconds, then twice as long after each failure in a row, up to 5 restarts in a row; then it waits for its user. Notebooks and VMs don't (ADR-0040). |
| **Role** | What an account may do in its team: **owner** (runs the instance; acts in every team), **admin** (sees every workload in the team; invites and manages members and machines), or **member** (sees their own workloads) (ADR-0029). Not runtime isolation. |
| **Runtime** | How a catalog image runs on a kind of accelerator: for an endpoint, its server and the model format it loads, such as vLLM or MLX with safetensors, or llama.cpp with GGUF on Apple Silicon, NVIDIA, or CPU |
| **safetensors** | A tensor file format that can't execute code when loaded, unlike pickle-based `.bin` and `.pt` files |
| **Sharing level** | Per machine: **private** (default), **invite-only**, or **community** (ADR-0014) |
| **Sigstore** | A public service for signing software without a long-lived key: a release's checksums are signed with the identity of the GitHub workflow that built it, and `cosign` checks that (ADR-0023). |
| **Store** | Where business state lives: SQLite (Solo and small Labs) or Postgres |
| **Sync** | The one call between an agent and the control plane: the agent reports what it has, and gets the machine's complete desired state back as soon as it changes (a long poll; ADR-0016) |
| **Team** | What the dashboard and CLI call a tenant: a group of accounts with its own workloads, machines, quotas, and trust tier, invited or trusted (ADR-0029) |
| **Tenant** | The code's name for a team: the isolation boundary for workloads, machines, quotas, and logs. In a datacenter its objects live in namespace `t-<slug>`. |
| **Time-slicing** | Several processes sharing one GPU with no memory isolation. Never used between different users. |
| **Timeline** | A workload's complete list of state changes and notes, each with a time and a human-readable reason (`workload_events`). A **note** records a decision that leaves the state as it was, such as a retry. `einsora events <id>` (ADR-0015). |
| **Trust level** | Owner, invited, or community. Decides which drivers may run a user's workloads (the trust matrix). |
| **Unified memory** | On Apple Silicon, RAM shared by the CPU and GPU. macOS caps the GPU's share by default. |
| **Usage accounting** | Recording who used how much compute, for quotas, fair share, and reports. Never billing. |
| **Usage report** | Hours and GPU-hours of what ran over a period, by person, class, and region: your own, your team's for its admins, every team's for the owner. `einsora usage`, or the dashboard's **Usage** (ADR-0030). |
| **VFIO** | Linux framework that hands devices to VMs safely, using the IOMMU |
| **vLLM** | High-throughput LLM inference server for NVIDIA GPUs, with an OpenAI-compatible API |
| **Workload** | Something a user launches: `vm`, `notebook`, or `endpoint` |
| **XID error** | NVIDIA driver error code. 79 means the GPU fell off the bus; 48 means a double-bit ECC error. |
