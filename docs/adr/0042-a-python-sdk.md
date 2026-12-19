# 0042. A Python SDK for the API

- **Status:** Proposed (roadmap Phase 2, "Python SDK": built)
- **Date:** 2026-12-19
- **Deciders:** Krishnanand
- **Builds on:** ADR-0003 (the SDK is in Python, for ML users), ADR-0010 and ADR-0037 (`Idempotency-Key`, `Retry-After`, and clients that retry safely)

> **Phases, 2026-12-20 ([roadmap](../roadmap.md)):** the Phase 3 below is ADR-0003's, from the plan before ADR-0012; an OpenAPI document isn't in today's roadmap.

## Context

The product spec lists a Python SDK for M2 Lab. The people who launch notebooks and model endpoints
work in Python, in notebooks and scripts, and today they have the dashboard, the `einsora` CLI, and
raw HTTP. The CLI's Go client (`controlplane/internal/client`) already encodes how to talk to the API
safely: a POST is sent again only with an `Idempotency-Key`, waits are randomized and never shorter
than `Retry-After`, a token never crosses plain HTTP to another machine, redirects aren't followed,
and an export is kept byte for byte. A second client that gets any of that wrong would launch a
workload twice or leak a token. The API's types are already written twice, in Go and TypeScript
(ADR-0003), and a third copy can drift from the server without anyone noticing.

## Decision

Ship a Python package, `einsora` (import `einsora`), in `sdk/python/`, MIT licensed, apart from `ml/`,
whose dependencies (Hugging Face, boto3) an API client shouldn't bring. It needs Python 3.11 or
newer, every version still supported upstream, and one dependency, `httpx`, the HTTP client the
OpenAI and Anthropic SDKs use and `ml/` already does.

- **One client, `Einsora`**, synchronous, configured like the CLI (`EINSORA_API_URL`, `EINSORA_TOKEN`,
  `EINSORA_TEAM`), with the Go client's rules exactly: the same retries (4 attempts, full jitter from
  0.5 s to 8 s, `Retry-After` honoured up to 10 s), an `Idempotency-Key` on launch, stop, start, scale,
  and move back, the token refused over plain HTTP to another machine, no redirects.
- **It covers what the CLI covers:** the catalog; workloads (launch, wait, stop, start, scale, move
  back, delete, timeline, output and following it, export, access); machines; endpoint keys; teams,
  members, and invites; GPU limits; usage reports; the activity log. Sign-in, passwords, and API
  tokens stay in the dashboard. Model requests go through any OpenAI client, at the endpoint's URL
  with an endpoint key; the SDK doesn't wrap them.
- **Types are frozen dataclasses** parsed from the server's JSON. Each keeps that JSON whole in `raw`,
  so a field a newer server adds is never lost; a field of the wrong type is an error, never a guess.
- **Errors** are `APIError` (by status: `NotFoundError`, `RateLimitError`, …, with the server's code,
  message, and request ID), `APIConnectionError`, and `WorkloadFailedError` (with its timeline's reason).

## Consequences

- The third copy of the types can't drift silently. A Go test (`TestResponseFields`) writes every
  JSON field of every answer the SDK reads to `controlplane/internal/api/testdata/response-fields.json`
  and fails when it's out of date; the SDK's tests fail when a type differs from it, even for a field
  `einsora dev` never sends (a workload's `driver`, an event's `attempt`). Its other tests build the
  real `einsora` binary and drive `einsora dev`, with local accounts, through every call, another
  team's and member's objects included (a 404). Those need Go; CI's `sdk` job has it.
- There's no async client. Code using `asyncio` calls it in a thread (`asyncio.to_thread`). One can
  be added later beside `Einsora` without changing its types.
- It isn't on PyPI yet: publishing needs the project's PyPI account (trusted publishing from the
  release workflow). Until then, `pip install ./sdk/python` from a checkout. CI builds the package.
- A new API route or field means changing Go, TypeScript, and Python together. If that becomes the
  usual cost, generate all three from an OpenAPI document (ADR-0003's Phase 3 note).

## Alternatives considered

- **Generate it from OpenAPI:** the API has no OpenAPI document yet; writing one first is Phase 3.
- **Pydantic models:** a large compiled dependency for parsing a few flat shapes the standard library handles.
- **Sync and async clients from the start:** twice the surface to keep right for a first version
  whose users mostly work in notebooks and scripts.
- **Put it in `ml/`:** would make every SDK user install the ML layer's dependencies.
