# 0027. Enroll machines with regional tokens and persistent credentials

- **Status:** Proposed (implemented; verified live across a Mac and a Linux machine, each as the control plane, 2026-12-20)
- **Date:** 2026-11-04
- **Builds on:** [0016](0016-agent-protocol-and-machine-placement.md), [0026](0026-agent-https-transport.md)

> **Amended by [ADR-0043](0043-a-lab-on-postgres.md):** machines join over the network on Postgres
> too, with one control plane per Lab; the agent CA defaults to `einsora up`'s data directory there.

## Context

Network transport needs durable registration, bootstrap trust, revocation and recovery. A bearer
API token must not delegate a machine credential that survives that token's revocation. Losing a
response must not consume a token irrecoverably, and certificate expiry must not lose a notebook's
machine identity or saved placement.

## Decision

Enable a regional agent listener only when `EINSORA_AGENT_LISTEN_ADDR` and an advertised HTTPS
origin, `EINSORA_AGENT_URL`, are configured with the agent backend and SQLite. It runs with the
regional controller leader. Postgres has matching persistence, but networked Postgres controllers
remain disabled until routing to the regional leader is implemented and verified.

The control plane persists a dedicated P-256 CA in one private JSON envelope, with its public
certificate and PKCS#8 key. Its directory is `0700`, its file `0600`, owned by the process's user;
symbolic/hard links and unsafe permissions are refused. Writes are atomic, synced, and use an
opened directory. The CA defaults beside the database under `agent-ca/<region>/authority.json`;
`EINSORA_AGENT_CA_DIR` selects a directory for this region. Native workload sandboxes deny access
to that directory. A corrupt, expired, missing or replaced authority for registered regional
machines fails closed; restore the original CA and database together from backup.

Server leaves are signed for the advertised hostname/IP, valid up to seven days, and renewed
before expiry during TLS handshakes. Machine leaves last up to thirty days. Their only identity
is the canonical machine URI from 0026, with client-auth usage only. Issuance checks proof of
possession of a P-256 CSR key and ignores its subject, SANs and requested extensions.

Migration `00009` stores enrollment token hashes and public certificates. Tokens last fifteen
minutes and fix the tenant, machine ID, name and region. A new registration is private. The agent
supplies its CSR and platform, never its owner or region. Issuance, registration and token use are
one transaction. A used, unexpired token can retrieve the same current certificate only for the
same key. Different keys, revoked tokens, expired tokens and superseded certificates are refused.
SQLite and memory transactions serialize; Postgres takes a per-machine transaction advisory lock
before enrollment/certificate row locks and uses compare-and-swap updates.

`POST /agent/v1/enroll` bootstraps over server-authenticated TLS without a client certificate.
This listener uses `VerifyClientCertIfGiven`; supplied certificates are always verified, while
Sync/Output independently require verified mTLS. Only the enrollment route accepts a bootstrap
token. It has a 16 KiB body cap and sixteen concurrent slots. Sync/Output retain all limits and
authorization from 0026. Errors never echo credentials or CSR material.

The operator gives the agent the HTTPS origin and SHA-256 CA fingerprint from token creation.
Before sending the token, the bootstrap client verifies the pinned root, server chain, dates and
hostname in the TLS handshake. It refuses redirects and ambient proxies. This explicit verifier
replaces the system-root check for bootstrap; subsequent Sync/Output use ordinary verified TLS
with the saved root and machine certificate. There is no plaintext or verification fallback.

The agent saves its pending private key before requesting enrollment, then atomically replaces
that envelope with the issued certificate, CA and machine ID. The enrollment token comes from
`EINSORA_ENROLLMENT_TOKEN` and is never saved or placed in URLs/arguments. A restart recovers an
unfinished enrollment using the same key; an enrolled restart needs no token. Changes to the
saved server, CA pin or machine identity are refused. Join/renewal commands carry `-machine-id`,
which is checked before modifying an existing identity or sending a request. A pending renewal key
is saved separately in the private envelope; failed requests preserve the active certificate/key
and a lost response can recover the replacement using that pending key.

Token minting on the public API requires a local browser session and the current password;
API/OIDC bearer tokens cannot mint these credentials. Development authentication remains explicitly
unsafe, as elsewhere. `einsora enroll-token` also creates/list/revokes enrollment on the control-plane
host using its private database and CA, like `einsora setup`. API list/revoke operations are tenant
scoped; another tenant's enrollment, certificate or renewal target returns 404.

Manual renewal uses a fresh token for an existing owned machine. It preserves name, owner,
region, platform and machine ID, replaces the key/certificate, and immediately invalidates the old
fingerprint. Pending renewal tokens record the expected current fingerprint, so an older token
cannot roll back a later renewal. Revoking a certificate also cancels outstanding enrollment tokens
for that machine; explicit recovery requires a new token minted after revocation.

The transport checks the persisted fingerprint, validity, revocation and region on every request
and long-poll response. Cached remote capacity is checked again before placement; a revoked or
expired machine appears offline in the API. Its workloads follow the existing offline grace period
and fixed timeline reasons. Revocation cannot stop programs on an unreachable or hostile host.
An authorized in-flight store update can race revocation, as described in 0026.

## Consequences

- No new dependency or service/firewall installation. `einsora agent` runs in the foreground with
  existing drivers and a private persistent state directory; simulation remains development-only.
- A network agent never opens the business database and never turns remote worker sockets into
  local access-proxy targets. A local agent cannot adopt a network machine's ID or name.
- Backup the CA with the database and protect the agent identity envelope with its workload data.
  Private keys are never in public API responses, logs or the business store.
- Dashboard enrollment controls are built: password-confirmed minting, one-time in-memory secrets,
  history, certificate status/expiry and confirmed revocation. Passwords/tokens never enter
  query/mutation caches or browser storage; pending creation is aborted when leaving the page.
- Automatic machine-certificate renewal is built ([0028](0028-automatic-agent-certificate-renewal.md)).
  Regional leader routing with Postgres and mixed-machine live verification remain separate work.
  Notebooks and endpoints on remote machines open through the relay
  ([ADR-0035](0035-relay-to-other-machines.md)).

## Alternatives considered

- API bearer tokens as enrollment credentials would let a compromised token delegate access past revocation.
- System roots alone do not authenticate a new private CA; pin its fingerprint before transmitting the token.
- Issuing a new machine ID on expiry would strand saved placements; renew the registered identity with a fresh token.
- An in-memory token/CA would break restarts and revocation; persist hashes and keys separately.
