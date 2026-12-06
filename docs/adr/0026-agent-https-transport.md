# 0026. Bind agent HTTPS requests to verified machine certificates

- **Status:** Proposed (Phase 2, transport foundation)
- **Date:** 2026-11-04
- **Deciders:** Krishnanand
- **Builds on:** ADR-0016 (outbound HTTPS Sync), ADR-0024 (Output)

## Context

The in-process agent uses `protocol.Conn`, and the hub already scopes desired state and output to
registered machines and regions. Networked agents need an authenticated implementation of that
same protocol. A machine's identity, owner, and region must never come from its request body or
headers. TLS sessions can outlive certificate expiry or revocation, especially with HTTP/2.

## Decision

Add `internal/agent/transport`, with an outbound `protocol.Conn` client and a server adapter for
`Hub.Sync` and `Hub.Output`. Use TLS 1.3 or later and verified client certificates from a dedicated
agent CA. Each client certificate has exactly one canonical URI SAN:
`spiffe://einsora.dev/machine/<machine UUID>`. Ignore common names and identity headers. TLS chain
verification establishes the signer; a mandatory authorization callback must additionally check
current machine registration, certificate binding/revocation, and this controller's region against
trusted state. There is no default allow policy.

Check certificate dates and authorization before reading each request, again after decoding before
backend dispatch, and before returning a long-poll response, so an established connection cannot keep using an expired or revoked certificate. Derive
the machine UUID only from its verified certificate; call the hub's remote `Sync` method, whose
reported worker sockets/tokens never become local proxy targets. The hub continues owning inventory
checks, tenant/region placement, output ownership, redaction, and durable acknowledgement.

Expose only `POST /agent/v1/sync` and `POST /agent/v1/output` on the adapter. Require JSON, reject
unknown/trailing fields, bound wire requests to 2 MiB and responses to 8 MiB, and enforce output
chunk/count/total limits before dispatch. Return server-generated `X-Request-ID` values, generic
structured errors, and no-store headers. Operator errors are redacted and keyed by machine and
request ID. Configure bounded headers, body-read time, idle connections, and long-poll writes. Admit at most
two requests per machine per route, and at most 128 requests other than syncs globally, before
authorization store reads or body decoding; keep separate room for Sync and Output. Every online
machine waits in a sync almost all the time, so syncs are bounded apart, as long-running requests
are in Kubernetes: two per machine, and 4,096 in all, far more machines than a Lab has. Counting
them in the 128 turned away every machine past the 128th
(found reviewing the listener's limits, 2026-12-06; `TestEveryMachineOfALargeLabWaitsInItsSync`). Excess requests get 429 with Retry-After.

The client requires an HTTPS origin, explicit server roots, and a machine certificate. Verify the
server hostname and refuse disabled verification, credentials or query strings in the origin,
redirects, and ambient proxies. Recheck the server certificate chain before sending on a reused connection and after reading
a long-poll response. Bound response reads, preserve cancellation, and leave retry/backoff
to the existing agent loop. Remote error text never becomes the client's error message.

## Consequences

- No dependency, migration, or public workload API shape changes. Real local TLS tests exercise
  both transport directions against the existing hub, including cross-machine/tenant output and
  remote socket handling.
- This ADR covers the transport component. [ADR-0027](0027-agent-enrollment-and-credentials.md)
  adds CA persistence, enrollment/renewal/revocation, configured listeners and `einsora agent`.
  A signature from a trusted CA remains insufficient without registration and revocation checks.
  Its bootstrap route permits server-authenticated TLS; Sync/Output still require verified mTLS.
- Enrollment must supply the correct regional endpoint and trust roots. There is no plaintext,
  skip-verification, or redirect fallback. Endpoint and notebook relaying runs over this transport
  ([ADR-0035](0035-relay-to-other-machines.md)).
- The current client permits about 40 seconds per call, with server writes bounded at 45 seconds;
  this fits the hub's default long poll. Request authorization is checked before dispatch; an
  authorized request already in flight can complete its store update while revocation races it,
  but cannot receive desired state after the final authorization check rejects it.

## Alternatives considered

- **Machine IDs or API tokens in headers:** easier to spoof/misbind and loses the intended
  per-machine certificate lifecycle.
- **Trust a CA signature without consulting registration:** cannot revoke active connections or
  prevent a certificate from reaching the wrong region.
- **gRPC:** unnecessary dependency; the existing bounded protocol maps directly to stdlib HTTPS.
- **Wire a permissive listener before enrollment exists:** leaves authority and certificate
  lifecycle incomplete. Keep the adapter isolated until its state-backed authorization is ready.
