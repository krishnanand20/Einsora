# AGENTS.md: sdk/python/ (the Python SDK)

These rules add to the root [AGENTS.md](../../AGENTS.md); read that first.

The `einsora` package: a client for the `/v1` API, for people who work in Python
([ADR-0042](../../docs/adr/0042-a-python-sdk.md)). It covers what the `einsora` CLI covers, and must
behave exactly like the CLI's Go client (`controlplane/internal/client`).

## Layout

```
src/einsora/
  __init__.py      the public names: Einsora, the errors, types
  _client.py       Einsora: configuration, sending requests, retries, reading answers
  _resources.py    client.workloads, .machines, .keys, .teams, .members, .invites, .quotas, .usage, .activity
  types.py         what the API returns, as frozen dataclasses with the API's field names
  _parse.py        JSON into those types, checking every value's type
  _errors.py       EinsoraError and its subclasses
tests/
  test_client.py   the client's rules against a mock transport
  test_types.py    the types against controlplane/internal/api/testdata/response-fields.json
  test_server.py   everything against `einsora dev`, built from this checkout (conftest.py)
```

## Rules

- **Safe to send again, or sent once.** A request is retried only if it's a read (or a PUT or DELETE),
  or carries an `Idempotency-Key` (launch, stop, start, scale, move back), with the same key on every
  attempt; nothing else is ever sent twice. Waits are full jitter from 0.5 to 8 seconds, never shorter
  than `Retry-After`, and a `Retry-After` over 10 seconds is the caller's to wait out. These are
  ADR-0037's rules, the same as the Go client's: change both together.
- **The token is a secret.** Never send it over plain HTTP to another machine (only HTTPS, this
  machine, or `insecure_http`), never follow a redirect, and never put it, an endpoint key, or an
  invite token in a `repr`, an error, or a log line.
- **Only IDs reach a path.** Every ID is parsed as a UUID before it goes into a URL (`_id`), and a
  class name is percent-encoded.
- **Nothing hidden, nothing guessed.** Every type keeps the server's JSON in `raw`. A value of the
  wrong type raises `ResponseError`; never coerce it. JSON is read as Go reads it (UTF-8, no NaN, at
  most 10,000 deep, on every Python), or refused. Exports are kept byte for byte, and a file name
  the server suggests is used only if it has the expected shape.
- **The types match the API's, field for field.** A Go test writes every field of every answer to
  `controlplane/internal/api/testdata/response-fields.json`, and `test_types.py` fails if a type here
  differs. When the API's JSON changes: `go test ./internal/api -run TestResponseFields -update` (in
  `controlplane/`), then change `types.py` to match, and `web/src/api/types.ts` too.
- **A new API route** that an API token may use gets a method here, in the resource it belongs to,
  with a test against the real server in `test_server.py`, including another team's or member's
  object answering `NotFoundError`.
- **One dependency:** `httpx`. Python 3.11 or newer: no syntax newer than 3.11 (ruff and mypy are set
  to 3.11), and CI runs 3.11 and 3.15. Full type hints, `mypy --strict`, ruff.
- **Words:** usage reports are hours, never money (rule 12).

## Commands

```bash
uv sync
uv run pytest            # builds einsora with Go and runs `einsora dev` on free ports
uv run ruff check . && uv run ruff format --check . && uv run mypy
```

`EINSORA_SDK_NO_SERVER=1 uv run pytest` skips the tests that need the server, saying so; never
report those as passing.
