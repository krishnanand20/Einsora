# Architecture overview

Einsora is a free, self-hosted GPU cloud ([ADR-0011](../adr/0011-free-for-everyone.md)). People install it
on machines they have, from one Mac to a datacenter, and launch these workloads on them:

| Workload | What the user gets | On a Mac | On Linux + NVIDIA | In a datacenter |
|---|---|---|---|---|
| **GPU VM** | A full VM with root access over SSH | Linux VM on CPU classes (Virtualization framework); macOS VM with Metal planned | KVM VM (libvirt; on CPU classes so far, whole-GPU passthrough planned) | KubeVirt VM with passthrough |
| **Notebook** | JupyterLab with a persistent workspace | Native Jupyter with PyTorch MPS and MLX | Container with CUDA | StatefulSet in a Kata sandbox |
| **Model endpoint** | An OpenAI-compatible API | MLX or llama.cpp on Metal | vLLM or llama.cpp | KServe with vLLM |
| **CPU instance** | A VM or container without a GPU, and the fallback when GPUs are busy | ✓ | ✓ | ✓ |

## Design assumptions

| Assumption | Consequence |
|---|---|
| **Free for everyone** ([ADR-0011](../adr/0011-free-for-everyone.md)) | No billing code anywhere. Usage accounting exists for quotas, fair share, and reports only. |
| **Runs on users' own machines**, Linux and Apple Silicon Macs (Windows PCs from M3), from one to thousands ([ADR-0012](../adr/0012-deployment-profiles.md), [ADR-0013](../adr/0013-node-agent-and-apple-silicon.md)) | Three profiles; a node agent with OS-specific drivers; Kubernetes only in the Datacenter profile |
| **The person using a machine may not be its owner** ([ADR-0014](../adr/0014-sharing-idle-compute.md)) | Trust levels and an isolation matrix per driver; host protections; honesty about what a host can see |
| **Some deployments span locations** ([ADR-0009](../adr/0009-regions-global-control-plane-regional-cells.md)) | Regions; a workload's data stays in its region. Solo has one implicit region, `local`. |
| **The GPU you want is often busy or missing** ([ADR-0010](../adr/0010-fallbacks-cpu-placement-and-inference-failover.md)) | Opt-in fallbacks to another GPU, CPU, or another machine |

## Profiles

```mermaid
flowchart LR
  subgraph Solo["Solo: one machine"]
    up["einsora up<br/>control plane + agent + dashboard<br/>SQLite"]
  end
  subgraph Lab["Lab: a few mixed machines"]
    cp1["control plane<br/>SQLite or Postgres"]
    a1["agent · Mac"]
    a2["agent · Linux + RTX"]
    a3["agent · Linux CPU"]
    a1 -- dials out (mTLS) --> cp1
    a2 -- dials out --> cp1
    a3 -- dials out --> cp1
  end
  subgraph DC["Datacenter: many servers"]
    cp2["control plane (HA)<br/>Postgres"]
    k1{{"region A<br/>Kubernetes cluster"}}
    k2{{"region B<br/>Kubernetes cluster"}}
    cp2 --> k1
    cp2 --> k2
  end
```

One binary (`einsora`) provides the control plane, the agent, and the dashboard in every profile.
Moving up a profile is a backup and restore (`einsora backup`, `einsora restore`), not a rebuild
([ADR-0041](../adr/0041-backups-that-restore-into-sqlite-or-postgres.md)).

## Components

| Layer | Solo and Lab | Datacenter | Where |
|---|---|---|---|
| Hardware | Your Macs, PCs, and servers | GPU servers with BMC, NVMe, and 25 GbE | [hardware/](../hardware/bill-of-materials.md) |
| OS and virtualization | macOS (Virtualization framework); Linux (KVM); Windows (WSL2, planned) | Ubuntu 24.04, KVM through KubeVirt | `infra/` (Datacenter) |
| GPU access | Metal on Macs; NVIDIA driver and container toolkit on Linux; CUDA through WSL2 on Windows (planned) | NVIDIA GPU Operator | `deploy/platform/gpu-operator` |
| Runtime | **Node agent** (built; in-process in Solo, ADR-0016) with drivers: `macos-native`, `macos-vz`, `docker`, and `libvirt` (built); `macos-container`, and a WSL2 driver for Windows (planned) | k3s, KubeVirt, CDI, KServe ([ADR-0001](../adr/0001-kubernetes-kubevirt-gpu-operator.md)) | `controlplane/`, `deploy/` |
| Model serving | MLX, llama.cpp, vLLM | KServe + `einsora-vllm` (CPU variant planned) | `deploy/charts/cluster-config` |
| Store | SQLite, or Postgres for larger Labs | Postgres HA | `controlplane/internal/store` |
| Networking | Agents dial out over mTLS; a relay for remote access | Cilium, MetalLB, Gateway API, WireGuard ([ADR-0007](../adr/0007-gateway-api-on-cilium.md)) | [networking.md](networking.md) |
| Storage | Local disk on each machine | Longhorn, then Ceph ([ADR-0005](../adr/0005-storage-longhorn-then-ceph.md)) | [storage.md](storage.md) |
| Identity | Local accounts and API tokens | Keycloak, or the company's IdP (OIDC/SAML) | `controlplane/internal/auth` |
| Observability | Built into the dashboard | Prometheus, DCGM, Loki, Grafana | [observability.md](observability.md) |
| Logs and transparency | Workload timeline, complete export, request IDs, and workload output from agents ([ADR-0024](../adr/0024-workload-output.md)); CLI and dashboard (built, native and Docker). | Same, with output logs through Loki (planned) | [logs-and-transparency.md](logs-and-transparency.md) |
| Admission and placement | Quotas, capacity, region, and opt-in fallbacks ([ADR-0010](../adr/0010-fallbacks-cpu-placement-and-inference-failover.md)); sharing rules ([ADR-0014](../adr/0014-sharing-idle-compute.md)) | Same | [control-plane.md](control-plane.md) |
| Inference gateway | Built into the access proxy: endpoint keys, request counts, and rate limits ([ADR-0032](../adr/0032-endpoint-api-keys.md), [ADR-0033](../adr/0033-request-and-token-counts.md), [ADR-0034](../adr/0034-rate-limits-per-endpoint-key.md)), and failover between an endpoint's replicas ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)) | Regional gateway (planned) | [ADR-0010](../adr/0010-fallbacks-cpu-placement-and-inference-failover.md) |
| Our code | `einsora` (Go): API, controller, agent, usage accounting, dashboard. `einsora-ml` (Python). | Same | `controlplane/`, `ml/`, `web/` |

## System diagram

```mermaid
flowchart TB
  user([User: dashboard · CLI · Python SDK · API])
  subgraph CP["Control plane: the einsora binary"]
    api[API + dashboard]
    ctrl[Controller]
    acct[Usage accounting]
    store[(Store: SQLite or Postgres)]
    gw[Inference gateway<br/>in the access proxy]
  end
  subgraph Agents["Agent machines (Solo, Lab)"]
    mac["Mac (Apple Silicon)<br/>macos-native · macos-vz · macos-container"]
    lin["Linux PC or server<br/>docker · libvirt"]
  end
  subgraph DC["Datacenter region"]
    k8s{{"Kubernetes<br/>KubeVirt · KServe · GPU Operator"}}
  end
  user --> api
  user -- model API calls --> gw
  api --> store
  ctrl --> store
  acct --> store
  ctrl -- "agent backend (agents dial out, mTLS)" --> mac & lin
  ctrl -- "kubernetes backend (server-side apply)" --> k8s
  gw --> mac & lin & k8s
```

Today's code implements the control plane with its SQLite and Postgres stores and its fake, Kubernetes,
and agent backends; the node agent with its Mac native, Linux Docker, and Linux VM drivers, in-process or joining
over the network with a relay ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md),
[ADR-0035](../adr/0035-relay-to-other-machines.md)); the built-in gateway's
endpoint keys, request counts, and rate limits; regions in the data model; fallback placement on other
classes ([ADR-0037](../adr/0037-fallback-placement-and-safe-retries.md)); endpoint replicas with gateway
failover between them ([ADR-0038](../adr/0038-endpoint-replicas-and-request-failover.md)); and moving back
from a fallback ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)). GPU passthrough to VMs, VMs on
Macs, and sharing are designed but not built yet; Windows, through WSL2, follows ([roadmap](../roadmap.md),
Phase 3).

## Request flow: a model endpoint on a Mac (Solo)

```mermaid
sequenceDiagram
  actor U as User
  participant T as einsora up (API, controller, agent)
  participant S as SQLite
  participant D as macos-native driver
  participant M as Model server (llama.cpp or MLX)
  U->>T: launch endpoint {model_uri: hf://…, gpu_class: apple-silicon-32gb, fallback: [cpu-4c-16g]}
  T->>S: check quota, record workload (pending) + event
  T->>D: start endpoint on this Mac
  D->>D: download model, run einsora-ml validate (GGUF or safetensors only)
  D->>M: start server in a sandbox, Metal enabled, memory capped
  M-->>D: healthy
  T->>S: pending → running (+event); usage accounting starts
  T-->>U: http://localhost:…/v1 (OpenAI-compatible)
  U->>M: POST /v1/chat/completions
```

## Request flow: a model endpoint in a datacenter

```mermaid
sequenceDiagram
  actor U as User
  participant A as API
  participant DB as Postgres
  participant C as Controller (region)
  participant K as Kubernetes (region)
  participant G as Inference gateway (region)
  U->>A: POST /v1/workloads {kind: endpoint, region, gpu_class, fallback: [cpu-4c-16g], fallback_after: 10m}
  A->>DB: lock quota row, check GPUs held, insert workload (pending, region, gpu_class) + event
  A-->>U: 201 {state: pending}
  loop every 5s
    C->>DB: pending/queued workloads in my region, GPUs allocated
    C->>K: capacity per class (GPU and CPU)
    alt requested class has room
      C->>K: apply tenant bundle + InferenceService on GPU
    else busy past fallback_after, and cpu-4c-16g within the team's limits (opted in)
      C->>K: apply tenant bundle + InferenceService on cpu-4c-16g
    end
    C->>DB: placed_class recorded, pending → provisioning (+event), one transaction
    C->>K: observe InferenceService Ready?
    C->>DB: provisioning → running (+event); usage accounting starts
  end
  U->>G: POST /v1/chat/completions (API key)
  G->>G: a running replica: the class asked for first, fewest in flight; the next if one can't answer (ADR-0038)
  G-->>U: answer + X-Einsora-Replica / X-Einsora-Fallback headers
```

## Request flow: a GPU VM in a datacenter

```mermaid
sequenceDiagram
  actor U as User
  participant A as API
  participant DB as Postgres
  participant C as Controller (region)
  participant K as Kubernetes + KubeVirt (region)
  participant N as GPU node (vm-passthrough mode)
  U->>A: POST /v1/workloads {kind: vm, image_id, gpu_class, gpu_count, ssh_public_key}
  A->>DB: check quota, insert workload (pending) + event
  A-->>U: 201 {state: pending}
  C->>K: apply tenant bundle + VirtualMachine (runStrategy: Always)
  K->>K: CDI clones the root disk from the DataSource in einsora-images
  K->>N: schedule virt-launcher; whole GPUs passed through via VFIO
  N-->>K: VM boots; cloud-init installs the user's SSH key
  C->>K: observe VM printableStatus = Running
  C->>DB: provisioning → running (+event); usage accounting starts
  U->>N: ssh into the VM, run nvidia-smi (through the access proxy on agents: einsora ssh)
  U->>A: POST /v1/workloads/{id}/stop
  C->>K: runStrategy: Halted (disk kept, GPUs freed)
  C->>DB: stopping → stopped (+event); usage accounting stops
```

On a Linux machine in a Solo or Lab, the `libvirt` driver does the same job as KubeVirt, on CPU classes so far
([ADR-0045](../adr/0045-linux-vms-with-libvirt.md)), and on a Mac, `macos-vz` runs the same Linux VMs
([ADR-0047](../adr/0047-linux-vms-on-macs.md)). A GPU VM there will be a macOS guest, with Metal through paravirtualized
graphics (Phase 2).

The code for the datacenter VM flow:

- `controlplane/internal/cluster/manifests/workloads.go` (`virtualMachine`)
- `cluster/kube/kube.go` (`observeVM`)
- the controller's park step

## Deliberately out of scope (for now)

- Any pricing, payments, or paid features (ADR-0011)
- Intel Macs; Windows before M3
- Workloads that span machines or regions while running, or move between them
- User access to the Kubernetes API
- Multi-node distributed training (InfiniBand or RoCE)
