# Join a machine to a Lab

This implements the first network-agent part of Phase 2 ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md)).
Local TLS tests cover enrollment, reconnects, renewal and revocation, on SQLite and (in CI) on Postgres.
All of it was verified live on 2026-12-20 between a Mac and a Linux machine, each as the control plane:
enrollment, notebooks and endpoints through the relay, renewal by hand, and revocation. Notebooks and endpoints on every joined machine open from
the dashboard through the control plane: each agent keeps a relay to it over the same listener, with
nothing to configure and no port opened on the worker ([ADR-0035](../adr/0035-relay-to-other-machines.md)).
They open in a browser on the control-plane host, and from any other computer once you give workloads
a domain ([below](#open-workloads-from-other-computers), [ADR-0036](../adr/0036-opening-workloads-from-other-computers.md)).

## Control-plane host

Use a persistent installation with local authentication: SQLite, or Postgres for a larger Lab
([below](#on-postgres-a-larger-lab)). Choose a DNS name or IP that the
other machines can reach directly. The agent listener terminates TLS itself; its port is separate
from the dashboard and access proxy. The example assumes you already installed Einsora and set up
the owner account; change `lab.example` to the real address.

```sh
export EINSORA_AGENT_LISTEN_ADDR=0.0.0.0:8443
export EINSORA_AGENT_URL=https://lab.example:8443
einsora up -no-open
```

In another terminal on this host, with the same data-directory, database and listener settings:

```sh
einsora enroll-token -name gpu-worker -tenant home
```

The JSON response shows a token once, its fifteen-minute expiry, the machine ID, server URL and
CA fingerprint. Transfer it privately to the machine's operator. The database keeps only the token
hash. An API bearer token cannot create an enrollment token; a password-confirmed browser session
can use **Machines → Agent enrollment** to create a join token or select an existing machine
for renewal. Enter the current account password. The token is shown once with worker commands,
its fixed region and expiry; it is cleared on Done, navigation or expiry. Enrollment history
contains no secrets. The Machines page shows certificate expiry/status and confirmed revocation.

Keep `agent-ca/<region>/authority.json` in backups: it's beside the SQLite database, in the data
directory with Postgres, or in the configured `EINSORA_AGENT_CA_DIR`. Each region has its own CA directory. Do not replace it to fix a failed TLS connection;
restore the original authority. Permissions must remain `0700` for the directory and `0600` for
the authority file. Existing unsafe files are refused.

## On Postgres (a larger Lab)

SQLite writes one transaction at a time: plenty for a few people and machines. With many people
working at once, or many machines, run the Lab on Postgres ([ADR-0043](../adr/0043-a-lab-on-postgres.md)).
It's still one control-plane machine: the others reach it at `EINSORA_AGENT_URL` only, and it keeps the
agent CA in its data directory.

1. Create an empty Postgres database and a user that owns it. Already running Einsora on SQLite?
   Move its data across first ([backup and restore](backup-and-restore.md#4-move-up-to-postgres-a-larger-lab)).
2. Put the password in `~/.pgpass` (mode `0600`) rather than in the URL; native workloads can't read
   that file. Use `sslmode=verify-full` when the database is on another machine.
3. Start Einsora with the database's URL:

   ```sh
   export EINSORA_DATABASE_URL='postgres://einsora@db.lab.example:5432/einsora?sslmode=verify-full'
   export EINSORA_AGENT_LISTEN_ADDR=0.0.0.0:8443
   export EINSORA_AGENT_URL=https://lab.example:8443
   einsora up -no-open
   ```

   Expected: it migrates the database (once, when several start together), then prints
   `database: Postgres, from EINSORA_DATABASE_URL` under its address. It never prints or logs the URL.
   On an empty database, create the owner with `einsora setup -email you@example.com` and the same
   `EINSORA_DATABASE_URL`. `machine-id`, the drivers' state, and `agent-ca/<region>` stay in the data
   directory (`EINSORA_DATA_DIR`, or this OS's usual place); `EINSORA_AGENT_STATE_DIR` and
   `EINSORA_AGENT_CA_DIR` override them. To run it in the background, add each setting to the service:
   `einsora service install -env EINSORA_DATABASE_URL -env EINSORA_AGENT_LISTEN_ADDR -env EINSORA_AGENT_URL`.

Run one control plane per database. Once machines have joined, another `einsora up` with the agent
listener on a different host, without this one's agent CA, refuses to start; without the listener it
would wait as a standby, and the other machines couldn't reach it if it took over. Failing over
between hosts is the Datacenter profile's. Einsora refuses a database that a newer version has used: run that version, or
restore a backup made with this one. pgx keeps up to the larger of 4 and the CPU count of connections;
add `pool_max_conns=16` to the URL's query for more.

## Worker host

Install the same Einsora version. On a Mac, install uv for native workloads (VMs need nothing more); on Linux, prepare the
local rootful Docker Engine and NVIDIA toolkit if using NVIDIA, and libvirt to run VMs
([setup](00-quickstart.md#run-a-vm-on-linux)); an invited team's machines run only VMs. Use a separate state directory from
any Solo installation and run one agent on the host. Read the token into the environment privately;
the example prompts without placing it in shell history or command arguments.

```sh
printf 'Enrollment token: '
read -r -s EINSORA_ENROLLMENT_TOKEN
printf '\n'
export EINSORA_ENROLLMENT_TOKEN
einsora agent -server https://lab.example:8443 -ca-sha256 <ca_sha256>
unset EINSORA_ENROLLMENT_TOKEN
```

`read -s` is supported by bash and zsh. Use the exact server URL and fingerprint from token creation.
The agent verifies both before sending the token. It keeps its identity and workload data under
the usual Einsora data directory's `agent/` subdirectory; `-state-dir <absolute-path>` or
`EINSORA_AGENT_STATE_DIR` selects another private location. Drivers use `EINSORA_AGENT_DRIVERS`,
`EINSORA_AGENT_RUN_DIR`, `EINSORA_DOCKER_SOCKET` and `EINSORA_LIBVIRT_SOCKET` as for Solo. No service is installed.

After enrollment, restart with `einsora agent` (and the same state-directory override, if any).
No token, server URL or fingerprint is needed. If the first enrollment response was lost, retry
with the original token before it expires; the pending key is already saved. Do not delete the
identity or workload directory to retry. A lost or expired token needs a fresh operator token. If the machine was already registered before
the response was lost, mint it with `-machine <original-machine-id>` from the original token response.

`einsora machines` shows the registered machine after its first inventory report, with the class each GPU runs as
(ADR-0044; `no class` for a card below 4 GB, or one your team may not use). Placement still
uses ownership, region, driver isolation and explicit compute classes; joining never enables sharing.
Use the normal workload API/CLI to launch and read `einsora logs <workload>` and its timeline.
Open its notebooks and endpoints from the dashboard, as for local ones: on the control-plane host, or
from any computer once workloads have a domain (next section). The agent's log says `relay connected`;
while it reconnects, a workload there answers that it isn't ready on its machine.

## Open workloads from other computers

Out of the box a workload opens at `w-<id>.localhost:8090`, which only a browser on the control-plane
host reaches. To open notebooks and call endpoints from other computers, give workloads a domain
([ADR-0036](../adr/0036-opening-workloads-from-other-computers.md)). Each workload then has its own
host, `w-<id>.ws.example.net`, so its pages can't use the dashboard's session or another workload's.

**1. A domain for workloads.** Prefer a registrable domain of its own (`example-ws.net`), not a
subdomain of the dashboard's: under one domain, the dashboard and workloads share a site. Einsora
still keeps them apart (the dashboard refuses its session on requests from other pages, and the
proxy's own cookie can't be planted), but a separate domain also keeps a workload from filling the
dashboard's domain with cookies until it refuses your browser (HTTP 431). Workloads under one domain
can still do that to each other, and set cookies in each other's apps. Point a wildcard record at the control-plane host:

```
*.ws.example.net.  A  203.0.113.10        ; the control-plane host, or the proxy in front of it
```

On a LAN with no public DNS, a local resolver can answer the wildcard (dnsmasq:
`address=/ws.lab.home/192.168.1.10`).

**2. A wildcard certificate**, for `*.ws.example.net`. A wildcard needs a DNS-01 challenge, so use an
ACME client with your DNS provider's plugin: certbot (`--dns-<provider>`), lego, or acme.sh. Einsora
doesn't fetch certificates itself, and a certificate per workload would publish every workload's ID
in public Certificate Transparency logs. The files must be readable by the user Einsora runs as;
certbot's `--deploy-hook` can copy them somewhere private to that user after each renewal.

**3a. Einsora serves HTTPS itself.** On the control-plane host:

```sh
export EINSORA_ACCESS_URL=https://ws.example.net:8090
export EINSORA_ACCESS_ADDR=0.0.0.0:8090
export EINSORA_ACCESS_TLS_CERT_FILE=/home/einsora/tls/ws.example.net/fullchain.pem
export EINSORA_ACCESS_TLS_KEY_FILE=/home/einsora/tls/ws.example.net/privkey.pem
# The dashboard and API, for browsers on other computers too (a certificate for its own name):
export EINSORA_HTTP_ADDR=0.0.0.0:8080
export EINSORA_TLS_CERT_FILE=/home/einsora/tls/einsora.example.com/fullchain.pem
export EINSORA_TLS_KEY_FILE=/home/einsora/tls/einsora.example.com/privkey.pem
einsora up -no-open
```

Leave the port out of `EINSORA_ACCESS_URL` if browsers reach the proxy on 443 (a port forward, or
`EINSORA_ACCESS_ADDR=0.0.0.0:443` where Einsora may bind it). The log says
`access proxy listening … https=true workloads_open_at=https://w-<id>.ws.example.net:8090`, and
`TLS certificate loaded` with its names and expiry. Renewed files are picked up within seconds,
with no restart; a renewal for other names is kept out, and a certificate within 14 days of
expiring, or a key file other users can read, is logged as a warning.

**3b. Or a proxy in front serves HTTPS** (Caddy, nginx, Traefik). Einsora's proxy stays on loopback
(`EINSORA_ACCESS_ADDR`'s default), so only the proxy in front reaches it.
The proxy in front must pass the browser's `Host` on unchanged, add `X-Forwarded-For` and
`X-Forwarded-Proto`, and pass WebSocket upgrades through (kernels and `einsora ssh` use them). With Caddy, built with
your DNS provider's module for the wildcard certificate:

```
*.ws.example.net {
	tls {
		dns cloudflare {env.CF_API_TOKEN}
	}
	reverse_proxy 127.0.0.1:8090
}
```

```sh
export EINSORA_ACCESS_URL=https://ws.example.net
export EINSORA_TRUSTED_PROXIES=127.0.0.1     # the proxy's own address, never a range of clients
einsora up -no-open
```

With nginx, set `proxy_set_header Host $host;`, `X-Forwarded-For $proxy_add_x_forwarded_for`,
`X-Forwarded-Proto $scheme`, `proxy_http_version 1.1`, and the `Upgrade` and `Connection` headers.

**Plain HTTP, on a network you trust only.** `EINSORA_ACCESS_URL=http://ws.lab.home:8090`,
`EINSORA_ACCESS_ADDR=0.0.0.0:8090`, and `EINSORA_INSECURE_HTTP=true`. Anyone on that network can read
notebook sessions and API tokens, and browsers mark the pages not secure.

Einsora refuses to start with a configuration that would serve workloads to other computers over
plain HTTP without that opt-in, with an `https://` URL but neither certificate files nor a trusted
proxy, or with a certificate that doesn't cover `w-<id>.ws.example.net`. A request that arrives over
plain HTTP from another computer anyway, or through a proxy that isn't listed, is refused before its
ticket, session, or key is used.

**Check it.** Open a running notebook from the dashboard on another computer: it opens at
`https://w-<id>.ws.example.net`. Call an endpoint from anywhere:

```sh
curl https://w-<id>.ws.example.net/v1/models -H "Authorization: Bearer $EINSORA_ENDPOINT_KEY"
```

Log in to a VM, with `EINSORA_API_URL` set to the dashboard's address and `EINSORA_TOKEN` to an API token
([more](00-quickstart.md#run-a-vm-on-linux)):

```sh
einsora ssh <vm>
```

## Renew or revoke

Machine certificates last up to thirty days, and **a running agent renews its own**: two thirds
through its life (day 20), it asks the control plane for the next one over its connection, saves
it, and uses it without restarting ([ADR-0028](../adr/0028-automatic-agent-certificate-renewal.md)).
Its log says `renewed this machine's certificate`. If it can't (the control plane is unreachable),
it retries up to hourly, with a warning, and an error in the last three days.

Renew by hand only when the certificate has expired, for example after the machine was off for the
last ten days of it, or when it has been revoked. Create a renewal token on the control-plane host
for its existing machine ID:

```sh
einsora enroll-token -machine <machine-id> -tenant home
```

On the worker, privately set `EINSORA_ENROLLMENT_TOKEN` to this new token as above, then run:

```sh
einsora agent -reenroll -machine-id <machine-id>
```

Use the same state directory. Its log says `renewed this machine's certificate by hand`, and every
start of an agent logs the certificate it runs with (`valid_from`, `valid_until`). Renewal preserves
the machine ID and saved workloads while replacing the private key and certificate. `-machine-id`
must match the worker's saved identity before a request is sent. A separate pending key preserves the active key if a token is refused or a network
request fails. The old certificate stops working once renewal succeeds on the server. If the response
is lost, retry with the same token and pending key. Expired or revoked certificates recover this
way, with a fresh token.

On the control-plane host:

```sh
einsora enroll-token -list -tenant home
einsora enroll-token -revoke <enrollment-id> -tenant home
einsora enroll-token -revoke-machine <machine-id> -tenant home
```

Revoking an enrollment prevents redemption/retry. Revoking a machine also cancels its pending
renewal tokens, denies new and existing TLS sessions, and removes its placement capacity. Within
seconds its relay closes, so its endpoints answer `503` with `Retry-After`, and its workloads'
timelines say `its machine is offline; waiting for it to reconnect`. The worker's agent keeps
retrying, and its log says the control plane no longer accepts this machine's certificate (it was
revoked or replaced). Revoking doesn't remotely kill programs on the worker: its workloads run on
until the machine is renewed and its agent hears from the control plane again. After 10 minutes
offline (counted again from a restart of the control plane) the control plane counts them failed,
and their timelines say so (an endpoint's replicas
then restart on their own, and wait for a machine). To recover that machine, mint a new renewal
token after revocation. Public API revocation routes are documented in the
[API table](../architecture/control-plane.md#api).
