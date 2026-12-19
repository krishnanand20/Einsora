# 0034. Rate limits per endpoint key

- **Status:** Proposed (roadmap Phase 2, "built-in inference gateway": rate limits per key built;
  request failover built in [ADR-0038](0038-endpoint-replicas-and-request-failover.md))
- **Date:** 2026-12-06
- **Deciders:** Krishnanand
- **Builds on:** ADR-0010 (the inference gateway), ADR-0011 (free for everyone), ADR-0032 (endpoint
  keys), ADR-0033 (request and token counts)

> **Phases renumbered 2026-12-20 ([roadmap](../roadmap.md)):** Windows is now Phase 3, so the Datacenter, which this record calls Phase 3, is Phase 5.

## Context

An endpoint answers one request at a time on MLX, and a few at once on llama.cpp (ADR-0033). One app
with a key can keep a shared model busy, so the people and apps sharing it get `503 busy` instead of
answers. The team needs to cap how fast each app may call a model, and to see when a cap applied.
Without money (ADR-0011), limits are how a shared resource is kept fair. OpenAI-style clients already
understand rate limits: `429` with `Retry-After` and `x-ratelimit-*` headers, which their SDKs back
off on by themselves.

## Decision

**Each endpoint key may have a rate limit, in requests a minute, enforced by the gateway.**

- **Set and changed by whoever may see the endpoint**, as they make and revoke its keys (ADR-0032):
  when the key is made (`requests_per_minute`, 0 for none, at most 100,000), and later with `PATCH
  /v1/workloads/{id}/keys/{key}`, `einsora keys limit`, or the endpoint's **API keys**. A change applies
  to the key's next request, and is in the activity log (`endpoint_key.change`).
- **A token bucket per key:** it holds up to the limit and refills at the limit a minute, so an app may
  send a burst of up to its limit, then its limit a minute. Only requests that would reach the model
  server take from it: one the gateway refuses anyway (an invalid key, an endpoint not running) doesn't.
- **Over the limit, the request isn't forwarded.** It gets `429` (`rate_limit_exceeded`) with
  `Retry-After` (whole seconds), `retry-after-ms` (which the OpenAI SDKs read first), and
  `x-ratelimit-limit-requests`, `x-ratelimit-remaining-requests`, and `x-ratelimit-reset-requests`.
  Forwarded requests carry the same `x-ratelimit-*` headers.
- **Refused requests are counted** per endpoint, key, and hour, as *limited* in the request report
  (ADR-0033), apart from requests: they never reached the model server. Refusals can arrive far faster
  than answers, so they're added up in memory and written by one writer at a time, each write taking
  every refusal since the last; at shutdown the gateway waits for them. Each one is in the operator's
  debug log with its request ID.
- **API tokens have no limit:** they act as their account everywhere, and an account's own use is
  bounded by its GPU limits (ADR-0030). An app gets a key.

## Consequences

- An admin can give each app a fair share of a shared model, and see on the Usage page which key hit
  its limit and how often, which says whether to raise it or add a replica (with failover, next).
- Buckets live in the gateway's memory: a restart fills every bucket again, so a key may send one extra
  burst after a restart. With several gateways (a datacenter's regional gateways, Phase 3), each would
  allow the full limit; sharing buckets between them (Redis or the database) is for then.
- Limits are on requests, not tokens: a token limit would need the count before answering, which a
  model server reports only at the end (ADR-0033).
- A key used in the last minute costs a few dozen bytes; a bucket idle for a minute is full again,
  the same as none, so it's dropped.

## Alternatives considered

- **A fixed window** (N requests per calendar minute): simpler, but allows 2N across a minute's
  boundary, and every client retrying at the same second.
- **Limits per endpoint, or per account:** an endpoint limit lets one app starve the others; an
  account limit can't tell one account's apps apart. Keys are what apps hold.
- **Queueing requests over the limit instead of refusing them:** holds connections open in the
  gateway, and hides from the app that it's sending too fast; a 429 lets its SDK back off.
- **Writing each refusal as it happens**, like answered requests: a client ignoring 429s could make
  thousands of writes a second, which SQLite serializes behind everyone else's.
