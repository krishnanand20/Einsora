# Einsora Python SDK

The Python client for an Einsora server's API: launch notebooks, model endpoints, and VMs, wait for
them, read their timelines and output, export them, and manage endpoint keys, teams, GPU limits,
and usage reports ([ADR-0042](../../docs/adr/0042-a-python-sdk.md)). It covers what the `einsora` CLI
covers, and behaves the same way. It's free and MIT-licensed, like the rest of Einsora.

It needs Python 3.11 or newer and one package, [`httpx`](https://www.python-httpx.org/).

## Install

It isn't on PyPI yet. From a checkout of the repository:

```bash
pip install ./sdk/python
```

## Connect

```python
from einsora import Einsora

client = Einsora()  # EINSORA_API_URL (default http://127.0.0.1:8080) and EINSORA_TOKEN
print(client.me())  # who you are, in which team, as owner, admin, or member
```

`EINSORA_TOKEN` is an API token from the dashboard's **API tokens** page (`tsk_…`). Pass
`Einsora(base_url, token=…, team=…)` to set them in code instead. `team` (`EINSORA_TEAM`) acts in
another team, which only the instance's owner may. The token is never sent over plain HTTP to
another machine: use `https://`, or `insecure_http=True` if you trust every network in between.

## Launch a notebook

```python
with Einsora() as client:
    nb = client.workloads.launch(
        name="scratch",
        kind="notebook",
        image_id="pytorch-notebook",
        gpu_class="apple-silicon-16gb",
    )
    nb = client.workloads.wait(nb)  # until it runs; raises if it fails, with why
    print(client.workloads.access(nb).url)  # a one-time link to open it
```

`client.catalog()` lists the regions, classes, and images you can use. A launch can accept other
classes, CPU among them, if its own is busy (`fallback=["cpu-4c-16g"], fallback_after="10m"`); it
never runs anywhere you didn't list.

## Serve a model and call it

An endpoint serves an OpenAI-compatible API. Make it a key, then call it with any OpenAI client:

```python
ep = client.workloads.launch(
    name="qwen",
    kind="endpoint",
    image_id="gguf-endpoint",
    gpu_class="apple-silicon-16gb",
    model_uri="hf://Qwen/Qwen3-0.6B-GGUF:Q8_0",
)
ep = client.workloads.wait(ep, timeout=1800)
key = client.keys.create(ep, "my-app", requests_per_minute=600)

from openai import OpenAI

llm = OpenAI(base_url=client.workloads.access(ep).url, api_key=key.key)
model = llm.models.list().data[0].id
reply = llm.chat.completions.create(model=model, messages=[{"role": "user", "content": "Hi"}])
```

`key.key` is shown only once. `client.keys.list(ep)`, `set_limit`, and `revoke` manage keys after
that, and `client.workloads.scale(ep, 3)` runs three replicas.

## Follow what happens

Every decision about a workload is in its timeline, with the reason for it, and its output is kept:

```python
for event in client.workloads.events(nb):
    print(event.at, event.from_, "→", event.to, event.reason)

stream = client.workloads.stream_logs(nb)  # what's kept, then what comes, until you break
for chunk in stream:
    print(chunk.text, end="")
print(stream.notes)  # output that isn't collected, or was lost or removed, said once each

client.workloads.export(nb).save()  # everything, to a file only you can read
```

## Everything else

| Attribute | What |
|---|---|
| `client.workloads` | `list`, `get`, `find` (by name), `launch`, `wait`, `stop`, `start`, `scale`, `move_back`, `delete`, `events`, `logs`, `stream_logs`, `export`, `access` |
| `client.machines` | `list` and `get` your machines |
| `client.keys` | endpoint keys: `list`, `create`, `set_limit`, `revoke` |
| `client.teams`, `client.members`, `client.invites` | teams (`list`, `create`, the owner); members (`list`, `change` role or disable, `set_limit`); invites (`list`, `create`, `revoke`; send `client.invite_link(invite.token)`) |
| `client.quotas` | GPU limits: `get`, `set` |
| `client.usage` | `report`, `teams`, `requests`: hours, GPU-hours, and model requests over a period; never money |
| `client.activity` | the team's log: `list`, `entries` (every page), `export` |

Sign-in, passwords, and API tokens stay in the dashboard. Results are frozen dataclasses
(`einsora.types`) with the API's field names, and each keeps the server's JSON, whole, in `raw`.

## Errors and retries

Every error is an `EinsoraError`. One from the API is an `APIError`, by status: `NotFoundError`
(another team's or member's workload looks the same as none), `RateLimitError`, `ConflictError`,
`AuthenticationError`, and so on, each with the server's `code`, `message`, and `request_id`, which
an operator finds in the server's log. `APIConnectionError` means the server couldn't be reached;
`WorkloadFailedError` and `WaitTimeoutError` come from `wait`.

A request that's safe to send again is sent again when the server is busy or unavailable or the
connection is lost, up to 4 times, with randomized waits from 0.5 to 8 seconds, never sooner than
its `Retry-After`. That's every read, and the launch, stop, start, scale, and move back, which carry
an `Idempotency-Key`, so they never happen twice ([ADR-0037](../../docs/adr/0037-fallback-placement-and-safe-retries.md)).
Nothing else is sent twice. `Einsora(max_attempts=1)` turns retrying off.

The client is synchronous. From `asyncio`, call it in a thread: `await asyncio.to_thread(client.workloads.get, id)`.

## Develop

From this directory:

```bash
uv sync
uv run pytest            # needs Go: it builds einsora and drives `einsora dev`
uv run ruff check . && uv run ruff format --check . && uv run mypy
```

`make test-sdk` and `make lint-sdk` do the same from the repository root. The rules for changing it
are in [AGENTS.md](AGENTS.md).
