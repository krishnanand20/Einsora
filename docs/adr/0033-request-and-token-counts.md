# 0033. Request and token counts at the inference gateway

- **Status:** Proposed (roadmap Phase 2, "built-in inference gateway": request and token counts built;
  rate limits per key in [ADR-0034](0034-rate-limits-per-endpoint-key.md); request failover next)
- **Date:** 2026-12-06
- **Deciders:** Krishnanand
- **Builds on:** ADR-0006 (account for allocation), ADR-0010 (the inference gateway), ADR-0011 (free
  for everyone), ADR-0030 (usage reports), ADR-0032 (endpoint keys)

## Context

Usage accounting counts the hours an endpoint holds its GPU (ADR-0006), which says nothing about how
it's used: an endpoint that answers a thousand requests an hour and one that answers none look the
same. With endpoint keys (ADR-0032), a team also needs to know which app uses a model, how much, and
how often it fails or is refused for being busy. ADR-0010 put token counts in the inference gateway,
the access proxy every model request passes through.

## Decision

**The gateway counts every model request it forwards**, per endpoint, credential (the endpoint key,
or the API token's account), and UTC hour, in `inference_usage`: requests, errors, prompt tokens,
completion tokens, and requests that reported none.

- **Tokens are what the model server reported**, never estimated: a JSON response's `usage`, or a
  stream's final usage chunk (sent when the client asks, `stream_options.include_usage`), with both
  counts present and each at most 16,777,216 (a bigger number isn't a real count, and summing it could
  break the team's report). A successful response without valid usage, one compressed or over 256 KiB
  (JSON), or one the client closed early, is counted as *unreported*, so totals never mix measured and
  guessed numbers.
- **Errors** are responses with a 4xx or 5xx status (a busy endpoint's 503 included), answers the
  model server broke off, and requests it never answered. A request its client canceled before an
  answer isn't counted. Requests the gateway refuses before forwarding (no valid key, the endpoint
  not running, a route it doesn't serve) aren't in these numbers either: they're in the operator's
  log, with their request ID.
- **Counting never changes or holds up the response:** the gateway reads a copy of what passes
  through (at most 256 KiB of a JSON response, one line at a time of a stream) and, once the response
  is done, adds the counts in the background, within 5 seconds; at shutdown it waits for them. If a
  write fails, the operator's log says so, with the request ID.
- **Reports** include the current hour: a request is counted when it ends. Per endpoint and
  credential over a period (`GET /v1/usage/requests`, `einsora usage
  -requests`, the dashboard's **Usage**): a member sees their own endpoints; a team's admins, the
  team's. Counts are kept with the team's other usage; there is no money in them (ADR-0011).

## Consequences

- An admin can see which key uses a model, how many tokens it moves, and how often it's refused for
  being busy, which is when a second replica (with failover, next) would help.
- Hours (allocation) and requests (use) are separate numbers; quotas still come from allocation (rule
  5). Limits on requests per key are [ADR-0034](0034-rate-limits-per-endpoint-key.md), whose refusals
  are counted here too, as *limited*.
- One write per request, after it ends. A Lab's endpoints answer a few requests a second at most
  (MLX one at a time, llama.cpp four); a datacenter's regional gateway (Phase 3) would batch.

## Alternatives considered

- **Estimating tokens for streams** (counting chunks, about one token each for MLX and llama.cpp):
  close but not exact, and a report that mixes estimates with measurements can't be trusted; the
  count of unreported requests says what's missing instead.
- **Adding `include_usage` to every streamed request:** exact, but it changes what the client asked
  for and adds a chunk some clients don't expect.
- **Counting in memory and writing every few seconds:** fewer writes, but a crash would lose the
  counts in between, without a trace.
