# 00: Quickstart (Solo: one Mac or Linux machine)

> **Status: `einsora up` works today, built from source** (below). The one-line install, packages, and
> background service are built ([ADR-0023](../adr/0023-releases-and-packaging.md)). The latest release
> candidate, `v0.1.0-rc.2`, is out: the install script installs it with `EINSORA_VERSION=v0.1.0-rc.2` until
> `v0.1.0`, the first full release. The development stack is at the end of this page.

## Requirements

| Machine | Minimum | For bigger models |
|---|---|---|
| Mac | Apple Silicon (M1 or newer), macOS 14+, 8 GB unified memory (16 GB or more for most models), 30 GB free disk | 64 GB+ unified memory |
| Linux + NVIDIA | Ubuntu 22.04+ (or similar), any NVIDIA GPU with 4 GB or more (PyTorch notebooks need a GTX 16-series, RTX 20-series, or newer), NVIDIA driver 525 or newer (570 or newer for RTX 50-series), Docker with the NVIDIA container toolkit, 16 GB RAM | A GPU with 24 GB+ VRAM, in a machine with 32 GB+ RAM |
| Linux, CPU only | Any 64-bit Linux with Docker, 8 GB RAM | 16 GB+ RAM |

VMs need nothing more on a Mac ([below](#run-a-vm-on-a-mac)); on Linux, they need KVM and libvirt
([below](#run-a-vm-on-linux)).

## Install

**With the install script**, on a Mac or Linux:

```bash
curl -fsSL https://einsora.com/install.sh | sh
```

Until `v0.1.0`, the first full release, is out, install the release candidate:
`curl -fsSL https://einsora.com/install.sh | EINSORA_VERSION=v0.1.0-rc.2 sh`.

It downloads the release for this machine over HTTPS (it needs curl), checks its SHA-256 against
the release's checksums and, if [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
is installed, their signature, then installs `einsora` to `/usr/local/bin` (asking for sudo if
needed). It changes nothing else. `EINSORA_VERSION=v0.1.0` picks a release; `EINSORA_INSTALL_DIR=$HOME/.local/bin`
picks another directory. Read it first at [packaging/install.sh](../../packaging/install.sh) if
you like.

**With a package** on Linux: download the `.deb` or `.rpm` for your machine from the
[releases](https://github.com/krishnanand20/Einsora/releases), then `sudo apt install ./einsora_*.deb`
or `sudo dnf install ./einsora-*.rpm`. It installs `/usr/bin/einsora`.

**With Homebrew** on a Mac or Linux, from the first full release: `brew install krishnanand20/tap/einsora`.
It builds from source, so it takes a few minutes and installs Go and Node to build with.

Einsora's macOS builds aren't notarized by Apple, so a copy downloaded with a browser won't open.
Install it one of these ways instead.

**From source** (Go, Node, and uv: `make doctor` checks them; `brew install go node uv` on a Mac):

```bash
git clone https://github.com/krishnanand20/Einsora.git && cd Einsora
make build                      # the einsora binary, with its dashboard built in
sudo cp controlplane/bin/einsora /usr/local/bin/
```

`einsora version` says which release you have.

## Start

```bash
einsora up
```

`einsora up` does the following:

- creates its data directory, readable by you only (macOS: `~/Library/Application Support/Einsora`; Linux:
  `~/.local/share/einsora`; `EINSORA_DATA_DIR` picks another): the database, this machine's identity, and
  workloads' data, plus `einsora.log`, a complete copy of the log
- starts the API and dashboard, the controller with this machine's agent, and usage accounting in one
  process, on `127.0.0.1:8080` only (`EINSORA_HTTP_ADDR` picks another)
- the first time, asks you to create the owner account in the terminal (without a terminal, create it with
  `einsora setup -email you@example.com`: there's no sign-up page anyone else could use)
- opens the dashboard in your browser (`einsora up -no-open` doesn't)

Ctrl+C stops it. Notebooks and endpoints that are running keep running, and `einsora up` finds them
again the next time. Every `EINSORA_*` setting in [.env.example](../../.env.example) still applies.

## Keep it running in the background

After the first `einsora up` has created your account, stop it with Ctrl+C and run:

```bash
einsora service install
```

It runs `einsora up` for you only, starting now, at every login, and again if it crashes:

- **On a Mac,** as a launch agent in your session, where Metal is
  (`~/Library/LaunchAgents/com.einsora.up.plist`). Its output goes to `service.log` in the data
  directory.
- **On Linux,** as a systemd user service (`~/.config/systemd/user/einsora.service`). Its output goes
  to `journalctl --user -u einsora.service`. To keep it running after you log out, and start it at
  boot, run `sudo loginctl enable-linger "$USER"`; Einsora doesn't do that for you. At boot, it finds
  Docker through Docker's socket, which systemd starts Docker for when it's first used on most
  distributions. If its log says the docker driver isn't available because Docker wasn't running yet,
  `systemctl --user restart einsora.service` once Docker is. That's needed only on a machine with no
  notebooks or endpoints in Docker: with some, Einsora waits for Docker by itself.

It runs with your shell's PATH, so it finds `uv` and `docker` as `einsora up` does in a terminal, and
with the same data directory. Other settings stay at their defaults unless you copy them in:
`einsora service install -env HF_TOKEN -env EINSORA_HTTP_ADDR` copies those variables, as they're set
now, into the service's definition, a file only you can read. Run `einsora service install` again
after changing them, or after moving the `einsora` binary. `einsora service status` shows whether it's
running, and `einsora service uninstall` stops it and removes it; notebooks, endpoints, and VMs keep
running, as when you stop `einsora up`.

## Launch something

1. **Notebook:** Launch → Notebook → "PyTorch + JupyterLab". It uses Metal on a Mac, CUDA on NVIDIA, or CPU.
2. **Model endpoint:** Launch → Model endpoint. The image decides the model's format: **(safetensors)**
   for vLLM or MLX, with a small model such as `hf://mlx-community/Qwen2.5-0.5B-Instruct-4bit` on a
   Mac, or **(GGUF, llama.cpp)** with one quantization, such as `hf://Qwen/Qwen3-0.6B-GGUF:Q8_0`, on a
   Mac's GPU, NVIDIA, or a CPU class. Its page shows the OpenAI-compatible base URL under **API
   connection**; call it with an API token (see [Run a model endpoint on your Mac](#run-a-model-endpoint-on-your-mac)
   and [Run a GGUF model with llama.cpp](#run-a-gguf-model-with-llamacpp)).

3. **VM** (on a CPU class): Launch → VM → "Ubuntu 24.04", with your SSH public key. [On a Mac](#run-a-vm-on-a-mac)
   it works as it is; on Linux, set up libvirt first: [Run a VM on Linux](#run-a-vm-on-linux). VMs with a GPU
   are planned (Phase 2).

**From the CLI,** with an API token from the dashboard's **API tokens** page in `EINSORA_TOKEN`:

```bash
einsora catalog                 # what you can launch: regions, GPU and CPU classes, and images
einsora launch notebook lab -image pytorch-notebook -class apple-silicon-32gb
einsora launch endpoint chat -image gguf-endpoint -class apple-silicon-32gb -model hf://Qwen/Qwen3-0.6B-GGUF:Q8_0
einsora workloads               # pending → queued → provisioning → running
einsora stop lab                # releases its GPU; a notebook keeps its disk
einsora start lab
einsora delete chat             # asks first (-y doesn't); its timeline and export stay
```

Commands take a workload's name, or its ID when several share a name, and `-json` prints what the API
returned, for scripts.

**If it's busy:** a launch can accept other classes when the one it asks for has no room
(`-fallback cpu-4c-16g -fallback-after 10m`, or **If it's busy** on the launch form). Once that class has
room again, an endpoint moves back to it by itself, without a pause, when it can. A notebook or VM isn't
moved, since it would restart: its timeline says the class has room, and `einsora move-back lab` (or
**Move back** on its page) restarts it there ([ADR-0039](../adr/0039-moving-back-from-a-fallback.md)).

## See what happened

Every workload keeps a full timeline: each state change, when, why, and by whom. Its page also shows
its **Output**, what it printed, kept for 14 days. Open the workload in the dashboard and click
**Download full log** to save everything about it, or use the CLI:

```bash
einsora events lab       # the timeline
einsora logs lab -f      # its output, and new output as it comes (Ctrl+C stops)
einsora export lab       # a complete copy, as JSON
einsora workloads -all   # deleted workloads too: their history stays available
einsora activity         # who did what in your team (your own actions, for a member)
```

If something fails, the error shows a request ID. It points to the exact lines in the log
(`EINSORA_LOG_LEVEL=debug` for more detail). See [logs and transparency](../architecture/logs-and-transparency.md).

## Add people

Everyone else gets an account from an invite link, made for one email address; Einsora sends no email,
so you send the link ([ADR-0029](../adr/0029-teams-roles-and-invites.md)). On the dashboard, open
**Team**, enter their email and role, and copy the link it shows once. From the CLI:

```bash
einsora invites create friend@example.com           # prints the link: it works once, for 7 days
einsora invites                                     # open, accepted, revoked, or expired
einsora members                                     # who's in your team
einsora members set friend@example.com -role admin  # or -disable, which signs them out at once
```

The link opens your dashboard, so the person must be able to reach it: `einsora up` listens only on
this machine (`EINSORA_HTTP_ADDR=127.0.0.1:8080`). For people on other computers, serve it on your
network over HTTPS, with its own certificate (`EINSORA_TLS_CERT_FILE` and `EINSORA_TLS_KEY_FILE`) or
behind a reverse proxy (listed in `EINSORA_TRUSTED_PROXIES`), or over plain HTTP with
`EINSORA_INSECURE_HTTP=true` on a network you trust; passwords cross the connection. Their notebooks
open from their computers once workloads have a domain too
([lab-agents.md](lab-agents.md#open-workloads-from-other-computers)). The CLI
builds the link from `EINSORA_API_URL`, so set that to the address they'll use.

Who you invite into your own team becomes a **member**: they see only their own workloads, and an
**admin** sees everyone's. Only you, the owner, invite into your own team, because it's trusted. Members of your own team run on your machines natively, beside your
workloads and not isolated from them, so invite only people you trust. For anyone else, create a
separate, invited team (**Teams**, or `einsora teams create class -name "My class"`, then
`EINSORA_TEAM=class einsora invites create …`): its workloads get strong isolation. Until machine
sharing (Phase 4) arrives, an invited team runs only on machines enrolled into it, not on yours: VMs on
Linux machines ([below](#run-a-vm-on-linux)), and nothing yet on Macs, which need the Mac VM drivers (Phase 2).

Limits count GPUs of a class held at once ([ADR-0030](../adr/0030-gpu-limits-and-usage-reports.md)):
you set each team's, and its admins can cap what each person holds, or give someone their own limit.
Usage is hours of what ran, never money:

```bash
EINSORA_TEAM=class einsora quotas set l40s-48gb -team 8 -per-person 1   # 8 for the class, 1 each
EINSORA_TEAM=class einsora quotas set l40s-48gb -member ta@example.com -max 2
einsora quotas                                     # limits, and what's in use
einsora usage                                      # hours this month: yours, or your team's
einsora usage -teams -from 2026-11-01              # every team's (the owner)
```

## Keep it private

`einsora up` listens only on localhost, and your machine is **private** until you choose otherwise.
To add more machines, or to share with others, see the Lab and sharing sections of the
[product spec](../product/product-spec.md#how-you-deploy-it).

## What works today

The development stack runs on macOS (Apple Silicon) and Linux. By default it uses a fake backend, so
nothing runs on your GPU; on a Mac, a real notebook can (below):

```bash
brew install go uv node       # on a Mac, if `make doctor` reports them missing
make setup && make dev        # API on :8080
make web-dev                  # dashboard on :5173
```

The CLI works against `make dev` too:

```bash
cd controlplane && go build -o bin/einsora ./cmd/einsora
export EINSORA_DEV_TENANT=acme
bin/einsora launch notebook nb -image pytorch-notebook -class l40s-48gb
bin/einsora workloads
bin/einsora events nb
bin/einsora export nb
```

To try local accounts (sign-in and API tokens) instead of the dev header, keep the data in a SQLite file:

```bash
cd controlplane
export EINSORA_DATABASE_URL=sqlite:$PWD/einsora.db EINSORA_AUTH_MODE=local
go run ./cmd/einsora setup -email you@example.com   # once: asks for a password (12+ characters)
go run ./cmd/einsora dev                            # then `make web-dev`, open :5173, and sign in
```

On the dashboard's **API tokens** page, create a token for the CLI and set `EINSORA_TOKEN` to it. Forgot the
password? `go run ./cmd/einsora setup -reset-password -email you@example.com` sets a new one.

Sign-in works over HTTPS or from this machine. To sign in from another machine, give Einsora a certificate
(`EINSORA_TLS_CERT_FILE` and `EINSORA_TLS_KEY_FILE`, absolute paths, read again when renewed), or put an HTTPS
reverse proxy in front (Caddy, nginx, cloudflared, or Tailscale Serve, sending `X-Forwarded-For` and
`X-Forwarded-Proto`) and list its address in `EINSORA_TRUSTED_PROXIES`, even when it runs on this machine. Only on a network you
trust, `EINSORA_INSECURE_HTTP=true` allows plain HTTP instead.

To try the node agent on this machine ([ADR-0016](../adr/0016-agent-protocol-and-machine-placement.md)) without
running anything, use the agent backend with the `sim` driver. It only pretends to run workloads, but
everything else is real: this machine is registered and its inventory detected, placement picks it and a driver,
and the timeline says so.

```bash
cd controlplane
EINSORA_CLUSTER_BACKEND=agent EINSORA_AGENT_DRIVERS=sim EINSORA_MACHINE_OWNER=internal go run ./cmd/einsora dev
# in another terminal: a notebook on this Mac's GPU (use the tier its memory holds, or a CPU class such as cpu-2c-4g)
export EINSORA_DEV_TENANT=internal
go run ./cmd/einsora launch notebook nb -image pytorch-notebook -class apple-silicon-32gb
go run ./cmd/einsora events nb   # admitted: 1 × apple-silicon-32gb on <this machine> with sim
```

### Run a real notebook on your Mac

On an Apple Silicon Mac, the `macos-native` driver runs JupyterLab with PyTorch on the Mac's GPU (Metal), in a
sandbox ([ADR-0017](../adr/0017-local-workload-access-and-native-drivers.md)). It needs
[uv](https://docs.astral.sh/uv/) and a SQLite file for its state:

```bash
brew install uv
cd controlplane
export EINSORA_DATABASE_URL=sqlite:$PWD/einsora.db EINSORA_AUTH_MODE=local EINSORA_CLUSTER_BACKEND=agent
go run ./cmd/einsora setup -email you@example.com   # once, if you haven't
go run ./cmd/einsora dev                            # then `make web-dev`, open :5173, and sign in
```

Launch a **Notebook** on the Apple Silicon class your Mac's memory holds. The first one builds its Python
environment, a download of a few hundred MB (about 750 MB on disk, in `native/` next to the database), so it
stays provisioning for a minute or more, depending on your connection; later ones start in seconds. Once it's running, **Open** on its page opens
JupyterLab in a new tab at `w-<id>.localhost:8090`, its own site, through the access proxy (from other
computers too, once workloads have a domain of their own:
[lab-agents.md](lab-agents.md#open-workloads-from-other-computers)). Its files are in
`native/workloads/<id>/data`, and survive stopping and starting it, and restarting `einsora`. Deleting the
workload deletes them. You can also explicitly choose a CPU class: the native driver uses the same
pinned environment and supports normal CPU PyTorch operations. Native code can still use Metal, so
the controller and agent reserve the Apple GPU exclusively while that CPU notebook runs; the
admission timeline says so. CPU-native notebooks and GPU workloads wait for each other, even when
there is spare CPU and memory. Usage remains on the requested CPU class. A CPU endpoint (GGUF, with
llama.cpp) reserves the GPU the same way. A native notebook can't listen on a network port, so web apps started inside it (TensorBoard, Gradio) and
JupyterLab's debugger don't work yet; this keeps code in a notebook from getting your dashboard session. Its
sockets and temporary files are in `~/.einsora/run` (`EINSORA_AGENT_RUN_DIR`).

After an upgrade that changes the native sandbox, existing notebooks stop and their timeline asks
you to restart them to use the updated protections. Their files are kept. This also applies when
upgrading from the older implementation that used TCP ports. Start the workload again from the
dashboard; an ordinary `einsora` restart with the same sandbox keeps notebooks running.

### Run a model endpoint on your Mac

With the same local-account setup on macOS 14+ and Apple Silicon, launch a **Model endpoint**, choose
the Apple Silicon class your Mac supports, and supply a safetensors model such as
[`hf://mlx-community/Qwen2.5-0.5B-Instruct-4bit`](https://huggingface.co/mlx-community/Qwen2.5-0.5B-Instruct-4bit). The first launch installs a separate pinned MLX
environment. Its timeline shows downloading, validation, and loading. A model must use an MLX-supported
architecture and code-free safetensors; custom model code and pickle are refused, and GGUF models go
to the [GGUF endpoint](#run-a-gguf-model-with-llamacpp). The model's files must fit the workload's
memory allocation, and runtime overhead also needs room.

Once it is running, **API connection** on the workload page shows the OpenAI-compatible base URL.
Alternatively, request it with `POST /v1/workloads/<id>/access`. For an app, make an **endpoint key**
under **API keys** on the same page (or `einsora keys create <endpoint> -name my-app`): it calls only
this model, never the rest of Einsora ([ADR-0032](../adr/0032-endpoint-api-keys.md)). To keep one app
from crowding out others, give its key a rate limit (`-rpm 60`, or **Requests a minute**): over it,
the app gets `429` with when to retry, which OpenAI SDKs follow on their own
([ADR-0034](../adr/0034-rate-limits-per-endpoint-key.md)). An API token from **API tokens** works too,
but acts as you everywhere, with no rate limit. Use the endpoint URL as `BASE_URL` and
the key as `KEY`:

```bash
curl -s "$BASE_URL/models" -H "Authorization: Bearer $KEY"
curl -s "$BASE_URL/chat/completions" -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"hf://mlx-community/Qwen2.5-0.5B-Instruct-4bit","messages":[{"role":"user","content":"Hello"}],"max_tokens":64}'
```

Use the exact model ID returned by `/models`. `stream: true` enables SSE; `stream_options:
{"include_usage": true}` includes token counts. Supported sampling options are `max_tokens`,
`temperature`, and `top_p`. The endpoint serves text requests for this single model; tools, images,
alternate models, and adapters are refused. It serializes generation and returns 503 while busy.
The API accepts up to 1 MiB per request, 8192 prompt-plus-output tokens, and 4096 output tokens.
`einsora usage -requests` (or **Model requests** on the Usage page) shows how many requests each key
made, the tokens the model reported, and the requests refused for a key's rate limit. To measure it, run `einsora-ml bench` with the same URL and key, one request at a time
([Benchmark an endpoint](../../ml/README.md#benchmark-an-endpoint)).

#### Large models and slow connections

A 40 GB model takes about an hour at 100 Mbit/s. The timeline says that it's downloading, and it's left to finish: a start
fails only once it hasn't got any further for 30 minutes (`EINSORA_PROVISION_TIMEOUT`), or after 24 hours in all. It holds
its GPU meanwhile. If the endpoint fails and restarts on its own, it goes on with the files it had finished, on the same
machine if there's room; stopping it deletes them ([ADR-0049](../adr/0049-downloads-dont-count-as-being-stuck.md)).

#### Private models

For private model downloads, start `einsora` with `HF_TOKEN` or the standard explicit AWS credential
environment variables (and `AWS_ENDPOINT_URL_S3` for another S3-compatible store). Credentials never
go in `model_uri` or the endpoint URL. They are removed before the model-serving process starts,
which loads the validated local snapshot offline. Snapshots stay private to each workload; stopping
or deleting an endpoint removes its model data. A key's or token's expiry, revocation, and its account's
disablement apply to every inference request. Response headers identify region, actual compute class,
and whether a fallback was used. Call it on the control plane's machine: an endpoint on another of
its machines answers through that machine's relay ([ADR-0035](../adr/0035-relay-to-other-machines.md)).
To call it from other computers, give workloads a domain of their own, served over HTTPS
([lab-agents.md](lab-agents.md#open-workloads-from-other-computers)); the base URL is then
`https://w-<id>.<that domain>/v1`.

### Run a GGUF model with llama.cpp

Launch **OpenAI-compatible model endpoint (GGUF, llama.cpp)**
([ADR-0022](../adr/0022-llama-cpp-endpoints.md)) on an Apple Silicon class (Metal) or a CPU class.
Name one quantization of a GGUF repository, such as
[`hf://Qwen/Qwen3-0.6B-GGUF:Q8_0`](https://huggingface.co/Qwen/Qwen3-0.6B-GGUF). The tag matches file
names ignoring case; a split model's parts all come; a repository with only one model needs no tag;
multimodal projectors (`mmproj`) are left out. An `s3://` prefix must hold exactly one model, as
`einsora-ml ingest --format gguf` writes it. A tag that matches no model, or several, fails with a
reason that says so: nothing is guessed.

The first launch installs the worker's pinned Python environment and llama.cpp v0.5.0, downloaded
from llama.cpp's GitHub releases (about 11 MB) and checked against its pinned SHA-256. Only the named
model's files are downloaded, into the workload's own storage, then checked with
`einsora-ml validate --format gguf` and served by llama-server on a private Unix socket: on the Mac's
GPU, or on a CPU class with no GPU device at all. Every layer goes on the allocated device, so a model
that doesn't fit fails instead of running partly on the CPU. A CPU endpoint still reserves the Mac's
GPU, as a CPU notebook does.

The endpoint answers `/v1/models`, `/v1/completions`, and `/v1/chat/completions`, using the chat
template inside the GGUF file. Up to 4 requests run at a time, sharing an 8192-token context, with at
most 4096 output tokens each; more requests wait in line. API connection, tokens, credentials, and
response headers work as for MLX above. Benchmark it with `einsora-ml bench --concurrency 4` or less,
so you measure the server rather than its queue.

### Run real workloads on Linux

The `docker` driver runs the machine owner's notebooks on CPU or NVIDIA, safetensors model endpoints
on NVIDIA with vLLM, and GGUF endpoints on NVIDIA or CPU with llama.cpp
([ADR-0018](../adr/0018-linux-docker-driver.md), [ADR-0022](../adr/0022-llama-cpp-endpoints.md)).
Checked from start to finish on a Linux machine without a GPU (arm64, 4 CPUs, 8 GB, 2026-12-28), with the images
already on it: a notebook ran 11 seconds after `einsora up` was started, and a GGUF endpoint answered after 130 seconds, its
model's download included. NVIDIA hardware is still to be checked. The notebook test below is opt-in.

Use an already configured local **rootful Docker Engine**, without `userns-remap`, accepting Engine
API 1.41–1.47 and enforcing CPU, memory, swap, and PID cgroup limits. The user running `einsora`
needs access to its Unix socket. NVIDIA also needs the NVIDIA container runtime and `nvidia-smi`
physical GPU discovery. Einsora reports an unavailable driver if these daemon requirements fail;
it does not install or reconfigure Docker or the host. Rootless and remote daemons aren't supported.

Until they're published, [build the notebook and GGUF endpoint images](../../images/README.md#the-container-images)
first. vLLM's is its own, and is downloaded when it's first used: 12.5 GB, about 17 minutes at 100 Mbit/s. The timeline says
so meanwhile, and a slow download is left to finish ([below](#large-models-and-slow-connections)). Then, from the repository root:

```bash
cd controlplane
export EINSORA_DATABASE_URL=sqlite:$PWD/einsora.db EINSORA_AUTH_MODE=local EINSORA_CLUSTER_BACKEND=agent
export EINSORA_AGENT_DRIVERS=docker
go run ./cmd/einsora setup -email you@example.com   # once
go run ./cmd/einsora dev                            # then `make web-dev` from the repo root
```

Sign in as the owner and launch a notebook on an available **CPU** class or the class the machine's
NVIDIA GPU runs as (`einsora machines` shows it; [ADR-0044](../adr/0044-every-detected-gpu-gets-a-class.md)). If no NVIDIA runtime is usable, only CPU is advertised: a GPU
request waits and is never silently converted to CPU. NVIDIA notebooks run the `-cuda` image, with
PyTorch's CUDA 12.8 build (its wheels bring CUDA's libraries, so the host needs only its NVIDIA driver
and the container toolkit). That build runs on GPUs from Turing on (compute capability 7.5: GTX 16-series,
RTX 20-series, T4, and newer) on amd64, and on A100, Hopper, and Blackwell GPUs on arm64; on an older
GPU, such as a GTX 10-series, PyTorch says it can't use it. An NVIDIA model endpoint uses the same API
connection and local API-token flow as the Mac example, with a vLLM-supported safetensors model
such as `hf://Qwen/Qwen2.5-0.5B-Instruct`. Only the validated local snapshot is loaded. A GGUF
endpoint, on NVIDIA or a CPU class, runs the `einsora-llama-endpoint` image (`-cuda` for NVIDIA) with
a model such as `hf://Qwen/Qwen3-0.6B-GGUF:Q8_0`, as described for Macs above.

Each workload has a non-root container, resource limits, private directories and network, and no
published ports. Notebook **Open** and the endpoint API use the existing access proxy and private
Unix socket. `EINSORA_DOCKER_SOCKET` selects an absolute local socket path (default
`/var/run/docker.sock`). State and notebook files live in `docker-state/` next to the database.
The default socket directory is `docker-state/run/`; set `EINSORA_AGENT_RUN_DIR` to a shorter,
private persistent path if the default exceeds the socket path limit.

Stopping keeps notebook files; deletion removes them. Endpoints' files are removed on stop by the
controller's explicit removal intent. Running containers survive an Einsora restart and are adopted
again; interrupted preparation and cleanup resume. Changed worker policies stop old endpoints and
ask for a restart. Lost saved notebook disks fail rather than creating empty replacements.
While Docker is stopped or being updated, Einsora says it can't check on them, what you ask of them is
done once it's back, and nothing new is placed in Docker on that machine meanwhile. The exception is a GPU
notebook or endpoint started just as Docker goes away: that start fails, so start it again. Docker stops its
containers when it stops, so a notebook or endpoint that was running then shows as failed: start it again
from Einsora (an endpoint restarts on its own). With Docker's
[live restore](https://docs.docker.com/engine/daemon/live-restore/) turned on, they carry on instead.
These containers are only for the owner's own workloads: runc shares the host kernel and outbound
network access includes the LAN. Disk quotas are still planned.

On a Linux test host with the notebook image built, verify real Jupyter startup, private socket
access, file persistence across stop/start, and cleanup:

```bash
cd controlplane
EINSORA_TEST_DOCKER_NOTEBOOK_IMAGE=ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0 \
  go test ./internal/agent/drivers/docker -run TestRealDockerNotebook -count=1 -v
```

This test creates and removes only its own workload on the existing daemon. The regular Go suite
uses a local Engine API fixture to test cancellation, ownership, cgroup refusal, exact GPU UUID
reservations, and recovery, without Docker or a GPU, and decodes a real Docker Engine answer, so a
field typed unlike Docker's fails on any machine.

On a Mac with an existing driver-built Jupyter environment, the optional notebook integration test
checks real sandboxed kernels over IPC on both CPU and Metal, without downloading packages:

```bash
cd controlplane
EINSORA_TEST_NATIVE_ENV=/absolute/path/to/native/envs/jupyterlab-pytorch-mps-<hash> \
  go test ./internal/agent/drivers/macosnative -run TestRealNotebook -count=1 -v
```

### Run a VM on Linux

The `libvirt` driver runs Ubuntu 24.04 VMs with KVM on CPU classes, for you and for invited teams
([ADR-0045](../adr/0045-linux-vms-with-libvirt.md)). A VM reaches the internet, but not its host, the
networks its host is on, or cloud metadata. Verified on Ubuntu 24.04, on arm64 and x86-64.
GPU passthrough isn't built.

**1. Check for KVM.** `ls /dev/kvm` must list it. If it doesn't, turn on virtualization (Intel VT-x or AMD-V)
in the firmware; on a cloud machine, it needs nested virtualization. Einsora never runs VMs under emulation.

**2. Install libvirt,** on Ubuntu or Debian:

```bash
sudo apt install libvirt-daemon-system qemu-utils qemu-system-x86          # Intel and AMD
sudo apt install libvirt-daemon-system qemu-utils qemu-system-arm qemu-efi-aarch64   # arm64
sudo modprobe vhost_vsock          # how Einsora reaches a VM; if it's not found: linux-modules-extra-$(uname -r)
sudo usermod -aG libvirt "$USER"   # then restart the machine, so everything that runs as you has it
```

The `libvirt` group is close to root on that machine, like Docker's group: put only the person who runs
Einsora in it. Guests never get it.

**3. Check for programs listening on vsock.** `ss --vsock -l` should list none. A guest can connect to any it
lists, because Linux has no filter for vsock; they're rare, and mostly guest agents where the host is a VM itself.

**4. Restart `einsora up`** (or `einsora agent` on a Lab machine). If Einsora can't use libvirt, its log has a
line `driver not available here` for `libvirt`, saying why. If you set `EINSORA_AGENT_DRIVERS`, add `libvirt`.

**5. Launch and log in:**

```bash
einsora launch vm dev -image ubuntu-24.04 -class cpu-2c-4g -ssh-key ~/.ssh/id_ed25519.pub
einsora events dev        # the first VM on a machine downloads the image, about 600 MB
einsora ssh dev           # once it's running
```

`einsora ssh` works from any computer the `einsora` command works from
([ADR-0046](../adr/0046-ssh-into-vms-from-other-computers.md)): the VM's own machine, or another one with
`EINSORA_API_URL` and `EINSORA_TOKEN` set, once [workloads open there](lab-agents.md#open-workloads-from-other-computers).
It runs your own `ssh`, with your keys, and passes on what follows the VM's name:

```bash
einsora ssh dev uptime                              # a command
einsora ssh dev -L 8888:localhost:8888              # a port of the VM's, on your computer
einsora ssh -config dev >> ~/.ssh/config            # then: scp file dev.einsora:, rsync, git, or an editor's SSH
```

Whatever runs `ssh` with that entry needs the same `EINSORA_API_URL` and `EINSORA_TOKEN` as your terminal: an editor
started from the desktop usually doesn't have them, so start it from the terminal.

You're `ubuntu`, with `sudo`. Stopping a VM shuts it down, or turns it off after a minute, and keeps its
disk; deleting it deletes the disk. If you shut it down from inside, its timeline says it stopped by itself:
start it again from Einsora. While libvirt is stopped or being updated, VMs carry on, and Einsora says it can't
check on them; what you ask of them is done once it's back. No new VM is placed on that machine meanwhile.

**Where its disk goes.** VM disks are in a libvirt storage pool named `einsora`, in
`/var/lib/libvirt/images/einsora`. They grow as they're written, up to the image's size (40 GiB), so a machine
can promise more than it has: when its disk fills up, its VMs pause until there's room, and their timelines
say so. To keep them on another disk,
make the pool yourself before the first VM:

```bash
virsh -c qemu:///system pool-define-as einsora dir --target /data/einsora-vms
virsh -c qemu:///system pool-build einsora
virsh -c qemu:///system pool-start einsora
virsh -c qemu:///system pool-autostart einsora
```

**What stays behind.** The base image and a packet filter are shared by a machine's VMs, so they stay once the
VMs are gone. After uninstalling Einsora, list them with `virsh -c qemu:///system vol-list einsora` and
`virsh -c qemu:///system nwfilter-list`, and remove those named `einsora-…` with
`virsh -c qemu:///system vol-delete --pool einsora <name>` and `virsh -c qemu:///system nwfilter-undefine <name>`.
Then `pool-destroy einsora` and `pool-undefine einsora` remove the empty pool.

To test a machine, with a real VM that tries to reach everything it mustn't:

```bash
cd controlplane
EINSORA_TEST_LIBVIRT=1 go test ./internal/agent/drivers/libvirt -run TestRealLibvirtVM -count=1 -v -timeout 25m
```

### Run a VM on a Mac

The `macos-vz` driver runs the same Ubuntu 24.04 VMs with Apple's Virtualization framework, for you and for
invited teams ([ADR-0047](../adr/0047-linux-vms-on-macs.md)). It needs Apple Silicon and macOS 14 or later, and
nothing else: no installation, administrator password, or firewall change. Verified on an M3 Pro with macOS 27.3.
It isn't in `v0.1.0-rc.2`: until the next release, build `einsora` from source on a Mac (`make build`), which needs
Apple's command line tools (`xcode-select --install`). Linux guests get no GPU, so they run on CPU classes; macOS guests with Metal are planned.

**Beside a notebook or endpoint** there has to be memory left. Einsora uses three quarters of a Mac's, and a workload on
the Mac's GPU reserves all or nearly all of that on most Macs: 24 of the 27 GiB on a 36 GB one. A VM then waits, and its timeline
says so, until that workload stops. It does run beside workloads on CPU classes, and on Macs with memory to spare, such as
one with 48 GB.

```bash
einsora launch vm dev -image ubuntu-24.04 -class cpu-2c-4g -ssh-key ~/.ssh/id_ed25519.pub
einsora events dev        # the first VM on a Mac downloads the image, about 600 MB; after that it's up in seconds
einsora ssh dev           # once it's running
```

`einsora ssh`, stopping, and deleting work [as on Linux](#run-a-vm-on-linux). If a Mac offers no VMs, its log has a line
`driver not available here` for `macos-vz`, saying why. If you set `EINSORA_AGENT_DRIVERS`, add `macos-vz`.

**What it reaches.** The internet over TCP and UDP, but not your Mac, the networks your Mac is on, your router, or any
private address. `ping` to the internet gets no answer, and there's no IPv6. The Mac's firewall and VPN apply to the
VM's connections, as they come from `einsora` on your Mac. One thing near you that it can reach is your router's own
address on the internet, because your Mac can't know it. Before you share a Mac with a team, check that the router
doesn't show its settings page there.

**When your Mac sleeps,** its VMs pause, and carry on when it wakes. A laptop with its lid closed is asleep. In a
[Lab](lab-agents.md), workloads on a Mac that's away for more than 10 minutes are marked failed and stopped, as on any
machine; a VM keeps its disk, and you can start it again.

**Where its disk goes.** In `macos-vz-state` in Einsora's data directory. It takes only the space the VM has written, up to
the image's size (40 GiB), so a Mac can promise more than it has. No new VM starts with less than 5 GiB free, but
running ones aren't paused when space runs out, so keep some free. Once all its VMs are deleted, `macos-vz-state/images` still
holds the base image; you can delete it, and the next VM downloads it again.

To test a Mac, with a real VM that tries to reach everything it mustn't:

```bash
make vz-helper
cd controlplane
EINSORA_TEST_MACOS_VZ=1 go test ./internal/agent/drivers/macosvz -run TestRealMacVM -count=1 -v
```

### Local output retention

`einsora logs <workload> -f` and the dashboard's Output view include native and Docker workloads.
Docker buffers are bounded to four 16 MiB files for new containers. Each collection reads up to
4096 recent records; initial and missing-anchor snapshots omit their first line to avoid exposing
a credential fragment. Their logs and exports say so, and mark unknown-size gaps. An upgrade stops
older Docker containers for the new logging policy; restart them explicitly to use it.

The agent reclaims old blocks from local output files, keeping about 64 MiB per stdout/stderr
stream while it reads them. It preserves the running writer's descriptor. `du` shows allocated
space; `ls -l` still shows the full logical length. The retained tail starts at a line boundary,
and skipped local bytes are counted as lost. Native output can grow while the agent is offline,
and bursts can exceed the target between reads. APFS or Linux hole-punch support is required;
unsupported filesystems or missing committed logs produce operator errors and keep deletion waiting
for retry. Read the operator log before manually changing any workload files.

Deletion waits for writers to stop and their final output to be sent. The control plane's separate
14-day/64-MiB-per-workload retention still applies to what was received. See
[output retention](../architecture/logs-and-transparency.md#workload-output).
