# 0036. Opening workloads from other computers: host names of their own, and TLS

- **Status:** Proposed (roadmap Phase 2, "access to workloads through the control plane": built)
- **Date:** 2026-12-06
- **Deciders:** Krishnanand
- **Builds on:** ADR-0017 (the access proxy), ADR-0035 (the relay)

## Context

The access proxy opens each workload at its own host, `w-<id>.localhost`, on the control plane's
loopback address (ADR-0017). Every `*.localhost` name is its own site, so no workload can use the
dashboard's session or another workload's. But `*.localhost` is always the browser's own machine:
a notebook in a Lab could run on any machine (ADR-0035), yet it opened only in a browser on the
control plane's machine. Apps on other computers couldn't call a model endpoint either.

Other computers need real host names, and HTTPS: a notebook's session, a ticket, and an API token
all cross the network. Three things have to be settled.

- **Names.** Each workload still needs a host of its own: a path on one host would put every
  workload, and maybe the dashboard, in one origin (JupyterHub's documentation says the same of user
  servers). That means a wildcard: `*.ws.example.net` in DNS, and a certificate for it.
- **Certificates.** A certificate per workload host, from an ACME CA as each opens, would publish
  every workload's ID in Certificate Transparency logs, run into the CA's rate limits, and delay each
  first open. One wildcard certificate, from a DNS-01 challenge, has none of these problems.
- **Sites.** Under a real domain, workloads are no longer separate sites. `w-a.ws.example.net` and
  `w-b.ws.example.net` are different origins of one site, `example.net`; only a domain on the Public
  Suffix List (as `github.io` is) separates its subdomains into sites, and a self-hosted install can't
  count on that. If the dashboard is under the same registrable domain, it's on that site too.
  SameSite cookies are sent between same-site hosts, and a page can set cookies for the whole domain.

Coder (`CODER_WILDCARD_ACCESS_URL`) and JupyterHub (`subdomain_host`) serve user applications the same
way: a wildcard domain, a wildcard certificate, and TLS either from the server itself or from a
reverse proxy in front.

## Decision

**`EINSORA_ACCESS_URL` names the domain workloads open under; the proxy serves HTTPS itself or
behind a trusted proxy; and it treats a page from the same site as one from anywhere else.**

- **Host names.** With `EINSORA_ACCESS_URL=https://ws.example.net`, a workload opens at
  `w-<id>.ws.example.net`, with the URL's port if it has one. The API's links (a notebook's one-time
  link, an endpoint's base URL) use it. The proxy answers workloads' hosts under that domain only,
  not `*.localhost`, and not a name that merely contains the domain. Unset, nothing changes:
  `w-<id>.localhost` on the loopback address. The URL is a scheme, a DNS name of at least two labels
  (not an IP address, and not under `localhost`), and a port: nothing else.
- **Listening.** `EINSORA_ACCESS_ADDR` may be an address other computers reach only when
  `EINSORA_ACCESS_URL` is set. Startup refuses an `https://` URL with neither the proxy's own
  certificate nor a proxy in `EINSORA_TRUSTED_PROXIES`, and a plain `http://` one without
  `EINSORA_INSECURE_HTTP=true`.
- **TLS, two ways, as the API already allows.**
  - *Its own certificate:* `EINSORA_ACCESS_TLS_CERT_FILE` and `EINSORA_ACCESS_TLS_KEY_FILE`, for
    `*.ws.example.net`. Startup refuses a certificate that doesn't cover the workloads' hosts. The
    files are looked at again, at most every 10 seconds, on new connections, so a renewal (certbot,
    lego, acme.sh) is served with no restart. A renewal caught half written, one for other names, or
    files that vanish for a moment, leave the loaded certificate in place, with a warning; a
    certificate within 14 days of expiring, and a key file other users can read, are logged as
    warnings at each load. TLS 1.2 or later. The proxy speaks HTTP/1.1 only: a
    kernel's WebSocket is an upgraded HTTP/1.1 connection, which the proxy takes over so it can close
    it when its session ends, and Jupyter Server speaks HTTP/1.1 anyway.
  - *A proxy in front* (Caddy, nginx, Traefik) that serves HTTPS, listed in
    `EINSORA_TRUSTED_PROXIES` and sending `X-Forwarded-For` and `X-Forwarded-Proto`, as for the API.
    It must pass the browser's `Host` on: the proxy routes by `Host`, and never believes
    `X-Forwarded-Host`.
  - The API and dashboard get the same option, `EINSORA_TLS_CERT_FILE` and `EINSORA_TLS_KEY_FILE`
    (with HTTP/2), so a Lab needs no other software to serve both over HTTPS. The two pairs are
    separate: the dashboard's name and the workloads' wildcard are usually different certificates.
    They can be the same files, if one certificate covers both.
- **The connection policy is the API's.** A ticket, a session, or an endpoint key or API token is used
  only over a connection the API would accept a session over: HTTPS (directly, or through a listed
  proxy), the control plane's own machine, or plain HTTP the operator allowed. Anything else, and
  anything through a proxy that isn't listed, is refused before a ticket is used, so it can be used
  again over HTTPS.
- **The session cookie can't be planted.** Over HTTPS it's `__Host-einsora_access`, `Secure`: a
  browser accepts that name only from the host itself, with no `Domain`, so another workload's page
  can't set or replace it. Over HTTPS a cookie with the plain name is ignored. If a request carries
  several, the first that's a session for this workload counts, so one planted or left over can't
  lock its user out. The workload can't set either name, in any case, and never sees them.
- **Same-site is treated as foreign.** The proxy already refused a request a browser says came from
  another origin (`Origin`, or Fetch Metadata), because a page on another port of `*.localhost` is
  same-site. It now checks `Origin` against `https://` over HTTPS, and lets through from another site,
  or from another host of the same site, only a top-level navigation by GET or HEAD
  (`Sec-Fetch-Dest: document`): a link the user followed, not a form another page submits. Another page can't put a workload in a frame under the user's session,
  whether its own headers would allow that or not.
- **The dashboard refuses its session from other sites.** A page at `w-<id>.example.net` is same-site
  with a dashboard at `einsora.example.net`, so the browser sends it the dashboard's SameSite=Strict
  session cookie. The CSRF header already kept such a page from changing anything. Now the API refuses
  the session cookie on any request a browser marks `Sec-Fetch-Site: same-site` or `cross-site`, reads
  included: the dashboard's own requests are same-origin. API tokens aren't cookies, so they still work
  from anywhere.
- **The workload sees what it saw before.** Requests reach it as if from `localhost`, as they did, and
  without what a proxy in front added (`X-Forwarded-*`, `Forwarded`, `Via`, and the like): it doesn't
  learn the browser's address, or build its own URLs from a proxy's idea of them.
- **Recommended: a domain of its own for workloads,** not a subdomain of the dashboard's
  (`einsora.example.com` for the dashboard and `*.example-ws.net` for workloads), as Google
  (`googleusercontent.com`) and GitHub (`githubusercontent.com`) keep user content apart. Under the
  same domain, the protections above hold, but the dashboard and workloads share a site.

## Consequences

- A notebook or endpoint on any machine of a Lab opens from any computer that reaches the access
  proxy, over HTTPS, and apps call endpoints at `https://w-<id>.ws.example.net/v1`. Setting it up takes
  a wildcard DNS record and a wildcard certificate (or a proxy that has one); the runbook shows
  both ways.
- Workloads under one domain are one site, which `*.localhost` workloads weren't. Requests from one
  workload's page to another's are refused, the proxy's own cookie can't be planted, and nothing is
  framed. What remains: a page can still set cookies for the whole domain, so one workload can plant
  cookies in another workload's own app (a login cookie of a Gradio app, say), and same-site pages
  can probe each other in the ways cross-site ones can't. A page can also set so many cookies for the
  domain that every host under it, the dashboard too if it shares the domain, refuses the browser's
  requests as too large until those cookies are cleared: one workload's user can lock another out
  of their workloads that way. This is listed as an open risk; the remedies are a domain of its own
  for workloads (which keeps the dashboard out of it) and a domain on the Public Suffix List, which an
  operator may register for theirs.
- Behind a proxy in front, each request passes through two proxies. The direct option avoids that.
- Plain HTTP on a trusted network stays possible (`EINSORA_INSECURE_HTTP=true`), with the plain
  cookie; browsers mark the page not secure, and anyone on that network can read sessions.
- The API refusing same-site cookie requests also stops a page on a sibling subdomain from reading the
  timing or size of dashboard responses, the cross-site leaks SameSite alone doesn't cover.
- A Kubernetes region (the Datacenter profile) has its own Gateway (ADR-0007), and still doesn't open
  workloads through the access proxy.

## Alternatives considered

- **A path per workload on one host** (`ws.example.net/w/<id>/`): no wildcard needed, but every
  workload shares an origin, so one notebook's page could read another's, and the user's session for
  it. Jupyter's own documentation calls subdomains the way to separate user servers.
- **Certificates per workload from ACME (HTTP-01 or TLS-ALPN-01):** no DNS provider API needed, but
  every workload ID goes into public CT logs, the CA's rate limits (50 certificates per registered
  domain a week at Let's Encrypt) cap how many open, and the first open waits for issuance.
- **Built-in ACME with DNS-01:** a client for every DNS provider's API (lego, for example, is a large
  dependency) and DNS credentials in the control plane. Certbot, lego, and acme.sh already do this,
  and write files the proxy reads again when they change.
- **TLS only through a proxy in front:** what the API allowed until now. Kept as one way, but a Lab
  shouldn't need extra software to serve HTTPS, and Go's standard library already has it.
- **HTTP/2 on the access proxy:** fewer connections for JupyterLab's many requests, but WebSockets over
  HTTP/2 need extended CONNECT, which Go's server doesn't enable by default and the reverse proxy
  doesn't forward, and kernel connections couldn't be closed when a session ends. A proxy in front
  can speak HTTP/2 to the browser.
- **Believing `X-Forwarded-Host` from a trusted proxy:** lets a proxy rewrite `Host`, but makes the
  host the proxy answers, and the origin it checks, a header. Every common proxy can pass `Host` on.
