# images

What users can launch.

| Path | What |
|---|---|
| `catalog.yaml` | The launch catalog for Solo and Lab (and `make dev`): regions, classes, and images. The control plane loads it, and its tests validate it. The Datacenter profile uses [`deploy/catalog.yaml`](../deploy/catalog.yaml), which offers only what Kubernetes can run. |
| `containers/pytorch-notebook/` | JupyterLab with PyTorch and CUDA (catalog id `pytorch-notebook`), for Linux |
| `containers/llama-endpoint/` | llama.cpp endpoint (catalog id `gguf-endpoint`) for CPU, or NVIDIA with `VARIANT=cuda`, with the driver-supplied GGUF validation worker |
| (vLLM's own image) | safetensors endpoint for NVIDIA (catalog id `openai-endpoint`), with the driver-supplied validation worker: `vllm/vllm-openai`, by digest |
| (Ubuntu's own cloud image) | VM on Linux machines and Macs (catalog id `ubuntu-24.04`): downloaded by the `libvirt` and `macos-vz` drivers, which share its pinned release and SHA-256s (`controlplane/internal/agent/drivers/vmguest/images.go`; [ADR-0045](../docs/adr/0045-linux-vms-with-libvirt.md), [ADR-0047](../docs/adr/0047-linux-vms-on-macs.md)) |
| `vm/ubuntu-24.04-cuda/` | Datacenter VM base image, as a CDI DataSource (catalog id `ubuntu-24.04-cuda`) |

`containers/*.sh` build, check, and publish our two container images ([below](#the-container-images)). In a datacenter, the `openai-endpoint` catalog entry's vLLM runtime
points to the `einsora-vllm` ClusterServingRuntime in `deploy/charts/cluster-config`, which pins an
upstream vLLM image.

## How the catalog is shaped (ADR-0009, 0010, 0013)

- **`regions:`** lists the locations this installation offers. The first is the default; Solo has one, `local`.
- **Classes** have an `accelerator` (`nvidia`, `apple`, `amd`, `cpu`) and, optionally, the `regions` offering them (none listed means every region). NVIDIA and AMD classes either list the device models they take (`models`) and carry the Kubernetes resource names, or take any model by memory (`any_model`; ADR-0044): `nvidia-4gb` to `nvidia-96gb` take every NVIDIA card no class lists, the largest whose `vram_gb` the card's memory reaches, within 7%. Classes by memory, Apple, and CPU classes run on node agents. Each class's CPUs and memory fit what an agent offers of a typical machine with that GPU (a test checks it).
- **Apple Silicon classes** are sized by unified memory (`apple-silicon-8gb` to `apple-silicon-128gb`), because memory decides which models fit; one unit is the whole GPU of one Mac. They're for machines' owners only (rule 4). **CPU classes** are sized by vCPUs and memory (`cpu-4c-16g`, `cpu-16c-64g`).
- **Images list runtimes in order of preference**, and a workload uses the first supporting its class's accelerator and, on an agent, its driver:
  - endpoints: the image decides the model format. `openai-endpoint` (safetensors): vLLM on NVIDIA, MLX on Apple. `gguf-endpoint` (GGUF, [ADR-0022](../docs/adr/0022-llama-cpp-endpoints.md)): llama.cpp on Apple (Metal), NVIDIA, and CPU; on agents only, since no Kubernetes runtime serves GGUF
  - notebooks (`pytorch-notebook`): a container with PyTorch's CUDA 12.8 build on NVIDIA (GPUs from Turing on, compute capability 7.5, on amd64; A100, Hopper, and Blackwell on arm64), and with its CPU build on CPU, both for amd64 and arm64, with the same packages and versions, from hash-checked locks (`images/containers/pytorch-notebook/requirements-*.txt`), and a uv-managed environment with PyTorch on Macs for both Apple and explicitly selected CPU classes. That environment's lock file, with hashes, is `controlplane/internal/agent/drivers/macosnative/envs/jupyterlab-pytorch-mps.txt`, embedded in the binary; its header says how to regenerate it.
  - VMs: `ubuntu-24.04` on CPU classes, on Linux machines (`libvirt`) and Macs (`macos-vz`), and `ubuntu-24.04-cuda` with NVIDIA passthrough in a datacenter; macOS guests are planned
- An endpoint runtime names its `server` and the `model_format` it loads: `safetensors` or `gguf`. A runtime runs only with a driver that serves its format and checks each model with `einsora-ml validate` in it first (rule 6): GGUF on `docker` and `macos-native`, never on Kubernetes. A GGUF model is named by one quantization, as in `hf://org/model-GGUF:Q4_K_M`.
- A runtime's `ref` is what the backend runs: a CDI DataSource, container image, or KServe ServingRuntime on Kubernetes, or a name the node agent's driver understands (`macos-native`: `jupyterlab-pytorch-mps`, an environment whose lock is embedded in the binary). The optional `driver_refs` map names the supported agent drivers and their refs, such as `docker: <pinned image>` and `macos-native: jupyterlab-pytorch-mps`. A driver absent from a nonempty map cannot use that runtime. Without a map, legacy refs still work; `container_ref` is the older Docker override. The API shows accelerators and server, never runtime refs or the driver map.

## Adding an image

1. Build it: add a directory under `containers/` or `vm/`.
2. Pin the base image by digest for releases. Scan it, for example with `trivy image`.
3. Add it to `catalog.yaml` with the right `kind`, and a runtime (`accelerators`, `ref`, and `server` for endpoints) for each platform it supports, with `driver_refs` for agent-specific refs. A VM image also gets `ssh_user`, the user `einsora ssh` logs in as.
4. Run `make test-cp`. The control plane tests load the catalog and fail on mistakes.

Rules for images in user workloads:

- Run as non-root (uid 1000).
- No baked-in credentials.
- No SSH server in container images.
- Expose the documented port only for Datacenter workloads; Solo uses private Unix sockets and publishes no ports.
- Free to use and redistribute: no paid or licence-key software (rule 12).

## The container images

Published by `.github/workflows/images.yml` to `ghcr.io/krishnanand20/einsora-<image>`, for amd64 and arm64, each version
once ([ADR-0048](../docs/adr/0048-publish-container-images.md); how: [release runbook](../docs/runbooks/release.md#the-container-images)).
**The first aren't published yet.** Until they are, build them on the Linux machine that runs them, with Docker, from
the repository root:

```bash
sh images/containers/build.sh pytorch-notebook cpu     # or cuda, for NVIDIA
sh images/containers/build.sh llama-endpoint cpu       # or cuda
```

It tags them as `images/catalog.yaml` names them, on this machine only, and checks that they start. Building needs Docker's
buildx (`docker-buildx` on Ubuntu, or `docker-buildx-plugin` from Docker's own packages), and the CUDA variants some 30 GB of
free disk.

`containers/pullable.sh` checks that every image the catalogs name by digest can be downloaded by anyone; the `catalog`
workflow runs it when one changes.

To change one, edit its directory and raise the number in its `VERSION`: a published version never changes. Every base is
pinned by digest, and Python packages by hash; the requirements files' headers say how to regenerate them. The
llama.cpp image is llama.cpp's own `server-v0.5.0` (or `server-cuda-v0.5.0`), the release that Macs use too
([ADR-0022](../docs/adr/0022-llama-cpp-endpoints.md)), with Ubuntu's Python 3.12 and what the worker needs.

vLLM's image is its own, v0.11.0, which serves on a Unix socket and has what the worker needs, `boto3` for S3 included. It's
pinned independently of the Datacenter's. The Go binary supplies its embedded Python
policy archive read-only; regenerate it with `python3 ml/scripts/bundle_native.py` after ML source
changes. Container commands and auth are set by the driver, overriding image defaults.

CPU notebooks use the notebook image's CPU variant with runc and no GPU device request. NVIDIA workloads
require the NVIDIA container runtime and physical GPU UUID discovery. CPU model endpoints run
llama.cpp in the CPU image with no GPU device request. Verified live on Linux (arm64) on CPU; live
CUDA validation is pending.

On Macs, an explicitly selected CPU notebook uses the same pinned environment as a Metal notebook.
It runs CPU tensor operations normally, but arbitrary native code can still use Metal. The
controller and agent reserve the Apple GPU while it runs and explain this in the admission timeline;
CPU-native notebooks therefore serialize with other native CPU and GPU workloads. Usage stays on
the requested CPU class. CPU model endpoints run the pinned llama.cpp with no GPU device, and
reserve the Apple GPU the same way.
