# 0032. Endpoint API keys

- **Status:** Proposed (roadmap Phase 2, "built-in inference gateway": endpoint API keys built;
  request and token counts built in [ADR-0033](0033-request-and-token-counts.md); rate limits per key
  in [ADR-0034](0034-rate-limits-per-endpoint-key.md); request failover built in [ADR-0038](0038-endpoint-replicas-and-request-failover.md))
- **Date:** 2026-12-05
- **Deciders:** Krishnanand
- **Builds on:** ADR-0010 (the inference gateway), ADR-0017 (the access proxy and endpoints), ADR-0029
  (teams and roles), ADR-0031 (the activity log)

## Context

A model endpoint is called through the access proxy, and until now only with an API token. An API
token acts as its account everywhere: it can launch, stop, and delete workloads, read every log the
account can, and change limits. Handing one to an app, a teammate's script, or a chat client so it
can call one model gives it all of that. ADR-0010 put API keys in an inference gateway, and ADR-0017
left endpoint-scoped keys for Phase 2.

## Decision

**An endpoint key calls one model endpoint's API, and nothing else in Einsora.** It's accepted only by
the access proxy, only for the endpoint it was made for, and only on that endpoint's model routes
(`/v1/models`, `/v1/completions`, `/v1/chat/completions`). It is never accepted by Einsora's own API.

- **Who makes one:** anyone who may see the endpoint: the member who launched it, the team's
  admins, and the instance's owner. A key has a name (what it's for) and an expiry: 90 days by
  default, at most 366, or none.
- **Whom it acts for:** the account that made it. It works only while that account is active and may
  still see the endpoint (`User.MaySee`, as for access-proxy sessions, ADR-0030): disabling the
  account, or demoting an admin who made a key for someone else's endpoint, stops the key at once.
- **Like API tokens:** 256 random bits after the prefix `tek_`, stored only as its SHA-256 with its
  first characters to recognize it, shown once (`Cache-Control: no-store`), checked on every request,
  revocable at once, and its last use recorded at most once a minute.
- **Bounded:** at most 100 working keys per endpoint; past that, one is revoked first.
- **Refusals tell nothing:** an unknown, expired, or revoked key, a key for another endpoint, or a key
  whose account may no longer see the endpoint all get the same 401.
- **Recorded:** making and revoking a key are in the team's activity log (ADR-0031), with the key's
  name and prefix, never the key. Each request is in the operator's log under the key's name.
- API: `GET`, `POST /v1/workloads/{id}/keys` and `DELETE /v1/workloads/{id}/keys/{key}`; CLI: `einsora
  keys [create | revoke]`; dashboard: **API keys** on an endpoint's page. API tokens keep working on
  endpoints, for their owners.

## Consequences

- An app gets a model and nothing more: a leaked key can't touch other workloads, logs, or settings,
  and revoking it doesn't sign anyone out.
- A key belongs to an endpoint's workload, so it survives stopping and starting the endpoint, and
  stops working when the endpoint is deleted (the proxy serves only running endpoints, and a deleted
  workload's ID is never reused).
- Failover to another replica or CPU (ADR-0010) is [ADR-0038](0038-endpoint-replicas-and-request-failover.md):
  a key is made for the endpoint and opens all its replicas. Request and token counts per key are
  [ADR-0033](0033-request-and-token-counts.md), and rate limits per key
  [ADR-0034](0034-rate-limits-per-endpoint-key.md). Endpoints on any machine are served through the
  relay ([ADR-0035](0035-relay-to-other-machines.md)), and to callers on other computers over HTTPS
  ([ADR-0036](0036-opening-workloads-from-other-computers.md)).

## Alternatives considered

- **Scoped API tokens** (an API token limited to some routes): one kind of credential is simpler to
  explain, but a token bound to an account's whole API surface is easy to scope wrongly, and its list
  lives with the person, not the endpoint, where a team's admins look.
- **Keys for a whole team's endpoints:** fewer keys to manage, but a leaked key would open every model
  in the team; one per endpoint is the least that's needed.
- **Keys that don't depend on their maker:** they'd keep working after the person who made them left
  the team, unseen by anyone who can still revoke them.
