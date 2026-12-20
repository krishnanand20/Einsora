# 0028. Renew machine certificates automatically over the agent's own connection

- **Status:** Proposed (built; renewal by hand verified live across a Mac and a Linux machine with 0027, 2026-12-20; automatic renewal, on day 20, is tested with a clock, not live)
- **Date:** 2026-11-26
- **Deciders:** Krishnanand
- **Builds on:** [0026](0026-agent-https-transport.md) (mTLS transport), [0027](0027-agent-enrollment-and-credentials.md)
  (enrollment, manual renewal)

## Context

Machine certificates last thirty days (0027), and renewing one needed a fresh enrollment token,
minted by someone with the account's password, carried to the machine, and run by hand. Every
networked machine would go offline once a month until someone did. A machine that's online
already proves who it is on every request, with its current certificate.

## Decision

**An agent renews its own certificate**, over its existing mutual-TLS connection, with
`POST /agent/v1/renew`. No token is needed: the certificate the connection presents is the
credential, and the request names nothing but a certificate request (CSR) for a new key.

- **When:** two thirds through the certificate's life (day 20 of 30), leaving the last third to
  retry in. The control plane refuses renewal before halfway, so a machine can't churn through
  certificates, and refuses a request for the same key.
- **What it checks**, in one transaction: the presented certificate is the machine's current one,
  unrevoked, unexpired, and the machine is in this control plane's region. The new certificate
  keeps the machine ID, owner, name, and region, and the old fingerprint stops working at once,
  exactly as in manual renewal. The store's update itself requires the old fingerprint and no
  revocation, so a revocation that lands mid-renewal is never undone (token renewal, which also
  recovers revoked machines, is a separate update that may), and a concurrent second renewal loses
  and is refused.
- **A lost answer is recoverable.** The agent saves the new key before sending its request, and
  keeps using the old certificate until an answer arrives. If the answer is lost, the old
  certificate no longer works, so the control plane keeps the fingerprint a machine's own renewal
  replaced (`agent_certificates.previous_fingerprint`, migration `00010`; a token renewal clears it).
  A request presenting it may fetch the certificate already issued, and only for the same key;
  nothing is issued, and the old certificate authorizes nothing else. The certificate is public, and useless without the new
  key, which never left the machine.
- **The renewal route authorizes itself**, from the store, instead of the listener's usual check
  that the presented certificate is current, so that recovery works; and it skips the final
  re-check before answering, which the certificate it has just replaced would fail.
- **No restart.** The agent saves the renewed identity, then makes its connection use it: a new HTTP
  transport with the new certificate takes every new request, and requests already under way on
  old connections finish, fail authorization, and are retried. Only new connections are made with
  the new certificate, so a long poll held open over HTTP/2 can't keep the old one in use.
- **When it can't renew**, the agent retries with backoff up to hourly, logging a warning, and an
  error in the last three days. Once the certificate has expired, the machine needs manual renewal
  with a token (0027), which still works, revoked or not.

## Consequences

- Networked machines stay connected without anyone's attention, as long as they reach the control
  plane at least once in the last third of each certificate's life (ten days).
- A stolen machine key keeps renewing until the machine is revoked, as it would keep syncing.
  Revocation stops both: a revoked certificate can't renew or fetch a lost answer.
- The replaced fingerprint is kept for one generation only. A machine that loses an answer, then
  misses the following renewal too, needs manual renewal.
- An agent whose clock is far behind the control plane's sees its new certificate as not yet valid
  and retries until it is; renewal doesn't correct clocks.

## Alternatives considered

- **Keeping the old certificate valid until the new one is first used:** two live credentials per
  machine, and revocation and the transport's single-fingerprint check would both need to know
  about both. Remembering the replaced fingerprint, for one fetch-only purpose, is smaller.
- **Renewing with a long-lived refresh token:** a second secret on every machine, and the
  certificate already proves the same thing.
- **Longer certificates instead:** a stolen key would stay useful for longer, and expiry would still
  need handling.
- **Renewing during the TLS handshake, as the server's own certificate is:** the server holds its
  CA; a machine has to ask for its certificate, which needs a request.
