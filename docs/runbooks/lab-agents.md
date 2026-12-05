# Join a machine to a Lab

This implements the first network-agent part of Phase 2 ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md)).
Local TLS/SQLite tests cover enrollment, reconnects, renewal and revocation. Verification across
real mixed Mac/Linux machines is pending. Notebooks and endpoints on every joined machine open from
the dashboard through the control plane: each agent keeps a relay to it over the same listener, with
nothing to configure and no port opened on the worker ([ADR-0035](../adr/0035-relay-to-other-machines.md)).
They open in a browser on the control-plane host; opening them from other computers is next.

## Control-plane host

Use a persistent SQLite installation with local authentication. Choose a DNS name or IP that the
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

Keep `agent-ca/<region>/authority.json` beside the database (or the configured `EINSORA_AGENT_CA_DIR`)
in backups. Each region has its own CA directory. Do not replace it to fix a failed TLS connection;
restore the original authority. Permissions must remain `0700` for the directory and `0600` for
the authority file. Existing unsafe files are refused.

## Worker host

Install the same Einsora version. On a Mac, install uv for native workloads; on Linux, prepare the
local rootful Docker Engine and NVIDIA toolkit if using NVIDIA. Use a separate state directory from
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
`EINSORA_AGENT_RUN_DIR` and `EINSORA_DOCKER_SOCKET` as for Solo. No service is installed.

After enrollment, restart with `einsora agent` (and the same state-directory override, if any).
No token, server URL or fingerprint is needed. If the first enrollment response was lost, retry
with the original token before it expires; the pending key is already saved. Do not delete the
identity or workload directory to retry. A lost or expired token needs a fresh operator token. If the machine was already registered before
the response was lost, mint it with `-machine <original-machine-id>` from the original token response.

`einsora machines` shows the registered machine after its first inventory report. Placement still
uses ownership, region, driver isolation and explicit compute classes; joining never enables sharing.
Use the normal workload API/CLI to launch and read `einsora logs <workload>` and its timeline.
Open its notebooks and endpoints from the dashboard on the control-plane host, as for local ones. The
agent's log says `relay connected`; while it reconnects, a workload there answers that it isn't ready
on its machine.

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

Use the same state directory. Renewal preserves the machine ID and saved workloads while replacing
the private key and certificate. `-machine-id` must match the worker's saved identity before a
request is sent. A separate pending key preserves the active key if a token is refused or a network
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
renewal tokens, denies new and existing TLS sessions, and removes its placement capacity. It does
not remotely kill programs on an unreachable host. The controller records offline decisions and
fails workloads after the existing grace period. To recover that machine, mint a new renewal token
after revocation. Public API revocation routes are documented in the [API table](../architecture/control-plane.md#api).
