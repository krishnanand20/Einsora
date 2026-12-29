# AGENTS.md: controlplane/ (Go core platform)

These rules add to the root [AGENTS.md](../AGENTS.md); read that first.

This module is the `einsora` binary. It must build and run on **linux/amd64, linux/arm64, and
darwin/arm64** (rule 11): run `make build-all` from the repo root.

## Layout and dependency direction

```
cmd/einsora/            main: wiring only. Server subcommands: up (Solo: everything in one process) | service | api | controller |
                        metering | migrate | seed | dev | agent | enroll-token | backup | restore (planned: gateway). up.go: the
                        data directory per OS, Solo's defaults, and the first-run account
                        backup.go: einsora backup and restore, on einsora up's database unless EINSORA_DATABASE_URL names one (ADR-0041)
                        client.go: CLI client commands workloads | machines | catalog | launch | stop | start | delete | events | logs | export
                        client_teams.go: teams | members | invites (ADR-0029); client_quotas.go: quotas | usage (ADR-0030);
                        client_ssh.go: ssh, the user's own ssh through the access proxy to a VM (ADR-0046);
                        client_activity.go: activity (ADR-0031); client_keys.go: keys and their rate limits (ADR-0032, ADR-0034)
internal/domain/        types, the state machine, and error codes. Imports nothing internal.
internal/config/        EINSORA_* env parsing and production guards
internal/autostart/     the launchd agent and systemd user service that run `einsora up` in the background (einsora service; ADR-0023)
internal/catalog/       loads the catalog: a file, or the copy of images/catalog.yaml built into the binary (make catalog)
internal/store/         Store/Queries interfaces
  memstore/             in-memory implementation (dev and tests)
  pgstore/              Postgres implementation (pgx), plus Migrate()
  sqlitestore/          SQLite implementation for Solo and Lab (modernc.org/sqlite: pure Go, no CGO)
  storetest/            conformance suite every implementation must pass
  backup/               backups (ADR-0041): every table as JSON Lines in one zip with a manifest, written from a Source
                        and restored into a Target, which sqlitestore and pgstore provide; Tables lists what a backup holds
internal/service/       business operations, tenant-scoped; Transition() is the single path for state changes
                        teams.go: teams, roles, invites, members, and who sees which workload (ADR-0029)
                        quotas.go, usage.go: GPU limits per team, person, and account, and usage reports (ADR-0030);
                        AddClassLimits: limits for classes new to the catalog, as the API starts (ADR-0044)
                        activity.go: the activity log (ADR-0031); endpoint_keys.go: endpoint keys and their rate limits (ADR-0032, ADR-0034);
                        inference.go: model requests and tokens (ADR-0033); idempotency.go: Idempotency-Key claims and answers (ADR-0037);
                        replicas.go: an endpoint's replicas, made, scaled, and managed through the endpoint (ADR-0038);
                        moveback.go: moving back from a fallback when its user asks (ADR-0039)
internal/api/           HTTP handlers (stdlib net/http); thin, and calls the service only. teams.go: X-Einsora-Team,
                        teams, members, invites; quotas.go: GPU limits and usage reports; activity.go: what authed records;
                        endpoint_keys.go: endpoint keys and their rate limits; inference.go: model requests;
                        idempotency.go: Idempotency-Key on launch, stop, start, scale, and move back, refused elsewhere (ADR-0037)
internal/webui/         the dashboard built into the binary (make web-embed copies web/dist), with its security headers
internal/access/        the access proxy (ADR-0017): opens a running workload at w-<id>.localhost with a one-time ticket,
                        or at w-<id>.<EINSORA_ACCESS_URL's host> for other computers, with the API's transport rules (ADR-0036);
                        sessions.go: sessions end with their account, closing kernel connections (ADR-0030);
                        meter.go: counts each model request and the tokens it reported, one writer, group commit (ADR-0033);
                        limits.go: rate limits per endpoint key, and counting the requests refused (ADR-0034);
                        replicas.go: failover between an endpoint's replicas, with requests in flight and a circuit breaker (ADR-0038);
                        ssh.go: SSH connections to VMs, over a WebSocket opened with a one-time ticket (ADR-0046)
internal/auth/          authenticators: Local (API tokens and session cookies, with the CSRF check, refused from other sites), OIDC (JWT),
                        and Dev (header); Transport: what a connection may carry (HTTPS, this machine, trusted proxies)
internal/tlsfiles/      serves HTTPS from certificate and key files, read again when they change (ADR-0036)
internal/agentidentity/ machine certificate identities, regional CA/CSR issuance and pinned enrollment (no runtime or store)
internal/credential/    argon2id password hashing, and random tokens stored only as SHA-256 hashes
internal/redact/        removes credentials from URIs and free text; imports nothing internal, so the agent can use it
internal/client/        Go client for the /v1 API, used by the CLI commands (and tests); keeps exports byte-for-byte
internal/cluster/       Backend interface (runtime-neutral: Capacity, Run, Park, Observe, Delete; optionally Leader, Reachability, and Progress), labels, CheckJSONTypes
  manifests/            pure builders that return Kubernetes objects as map[string]any
  fake/                 in-memory backend
  kube/                 client-go backend with server-side apply and a kind allowlist; builds manifests from specs
  agents/               the agent backend (the hub): agents sync with it; desired state comes from the store;
                        Target: where the access proxy reaches a workload (its socket here, or its machine's relay);
                        SSH: the same for a VM's sshd, which has no token: a workload is reached one way or the other;
                        Reachable: whether a remote workload's relay is up, for its timeline
internal/controller/    reconcile loop: restart (ADR-0040) → admit (own class, then fallbacks; ADR-0037) → observe → park → remove; placement.go decides where workloads run;
                        moveback.go: moving workloads back from a fallback once their class has room (ADR-0039);
                        restart.go: restarting failed replicas on their own, with a back-off and a limit (ADR-0040);
                        trouble.go: noting when a running workload isn't running normally, and when that's over (ADR-0045);
                        progress.go: failing a start that's stuck, not one that's slow, and noting its steps (ADR-0049)
internal/agent/         the node agent: syncs with the control plane and runs workloads through drivers
  protocol/             the Sync messages, status codes, and the fixed reasons they map to
  transport/            bounded HTTPS/mTLS protocol.Conn and hub adapter (ADR-0026); registration/region/revocation authorization required;
                        relay.go: the relay, HTTP/2 over the agent's outbound connection, to remote workloads (ADR-0035)
  drivers/sim/          a driver that runs nothing (development and tests only)
  drivers/inventory/    CPUs, memory, and GPUs, per OS behind build tags
  drivers/identityfiles/ owner-only atomic key/identity envelopes (ADR-0027)
  drivers/hostlock/     one agent per machine: an OS lock (flock) on its state directory
  drivers/process/      the process supervisor for native drivers: process groups, log files, start-time checks (Unix)
  drivers/macosnative/  macos-native (darwin): JupyterLab (Apple GPU or CPU), MLX endpoints, and llama.cpp endpoints (Apple GPU or CPU;
                        a pinned release checked by SHA-256, llamacpp.go) in hashed uv environments under sandbox-exec
  drivers/docker/       docker (Linux): owner-only JupyterLab, NVIDIA vLLM, and llama.cpp (NVIDIA or CPU) through a local rootful Engine
  drivers/libvirt/      libvirt (Linux, KVM): Ubuntu VMs on CPU classes, for invited teams too, each with its own disk, network,
                        and packet filter, its sshd over vsock (ADR-0045). spec.go builds all the XML
  drivers/macosvz/      macos-vz (Apple Silicon, macOS 14+): the same VMs with Apple's Virtualization framework (ADR-0047), each with
                        two processes that the driver starts: a supervisor (einsora vm-supervisor, which confines itself to
                        supervisor.sb) and the Swift helper in helper/ (under helper.sb), which make vz-helper builds into embedded/
                        (never committed)
  drivers/vmguest/      what both VM drivers share: pinned images, cloud-init seeds, the networks no guest may reach, the SSH bridge
  drivers/vmnet/        a macos-vz VM's network in user space (gVisor's stack): which destinations it may reach, its DNS (dns.go), and
                        how much of the Mac's memory its connections may hold (held.go)
  drivers/logfile/      private output windows, durable retained offsets, and filesystem block reclamation (ADR-0025)
  drivers/pythonruntime/ shared embedded Python model policy and workers (regenerate with ml/scripts/bundle_native.py), and reading
                        what an endpoint's worker says about its start (worker.go)
internal/metering/      usage accounting: events → metered intervals → hourly usage records per attempt (no money)
internal/output/        workload output (ADR-0024): stores what agents ship, credentials removed, and trims and expires it, counting what's removed
internal/devseed/       dev tenants (acme and globex untrusted, internal trusted), with a limit for every class (0 where none is given)
internal/testutil/      fixtures: real catalog, seeded store, manual clock, self-signed server certificates, a Postgres schema per test
internal/loadtest/      load tests on SQLite: the gateway, the API, agents syncing (EINSORA_LOAD=1, make load-test)
migrations/             goose SQL files embedded into the binary: postgres/ and sqlite/, one file per version in each
(planned) internal/agent/drivers/    macoscontainer (Phase 2)
cmd/einsora/agent.go   opt-in regional TLS listener, CA persistence and remote agent command (ADR-0027)
cmd/einsora/agent_renew.go automatic machine-certificate renewal in the remote agent (ADR-0028)
cmd/einsora/agent_tokens.go local operator enrollment/renewal/revocation command
```

Allowed imports flow downward: `api → service → store, domain, credential, agentidentity`; `controller → service, cluster, store`;
`cluster/agents → agent/protocol, store, catalog`; `agent → agent/protocol, agentidentity, domain`; `access → store, credential,
domain, auth` (it finds workloads through an interface the agent backend implements; auth only for `Transport`). `api` must never import
`cluster`, `controller`, `agent`, or `access`; `agent` never imports `store` or `cluster` (an agent knows only what it's
told); and `domain` imports nothing internal.

## Rules specific to this module

- **New store method:** add it to `store.Queries`, implement it in **every** store (memstore, pgstore, and sqlitestore), and add a case to `storetest`. Tenant-scoped methods take `tenantID` and filter by it.
- **Schema change:** add `migrations/postgres/NNNNN_*.sql` and the same change in `migrations/sqlite/NNNNN_*.sql` (`TestDialectsMatch` checks both exist), and update `storetest.SchemaColumns` and `SchemaIndexes` (both stores' tests compare their schema with them). Never edit an applied migration. SQLite tables are `STRICT`, UUIDs are text, and times are fixed-width UTC text, so text order is time order (ADR-0012). Put a new table or column in `backup.Tables`, with its type, or a table in `backup.Skips` with why (`TestTablesMatchTheSchema` fails otherwise); a table goes after those it refers to. Once released, a table's place in `Tables` or `Skips` is part of the backup format: a restore checks backups against both, so retiring a table must keep older backups restorable (keep its name in `Skips`, for one).
- **API responses:** the dashboard and the Python SDK mirror every answer's JSON. A new or changed field: update `web/src/api/types.ts`, run `go test ./internal/api -run TestResponseFields -update` (a new answer the SDK reads goes in `responseShapes`), and give `sdk/python/src/einsora/types.py` the same field; the SDK's tests fail until it has it (ADR-0042). A new route an API token may use gets an SDK method too ([sdk/python/AGENTS.md](../sdk/python/AGENTS.md)).
- **libvirt's packet filter** (`libvirt/spec.go`, `filterXML`; ADR-0045) is what keeps a guest off its host and LAN. Match only `<mac>`, `<arp>`, and `<ip>`, and end with a rule that has no match at all: `<all/>`, `<tcp/>`, and `<udp/>` become iptables rules, which miss IPv6, VLAN, and other frames. After changing it, boot a real VM: `EINSORA_TEST_LIBVIRT=1 go test ./internal/agent/drivers/libvirt -run TestRealLibvirtVM -v` on a Linux machine with KVM.
- **What a Mac's VMs may reach** is decided in `vmnet` and `vmguest/networks.go`, and what their two processes may do in `macosvz/supervisor.sb` and `helper.sb` (ADR-0047). A connection is allowed only after its address is checked, and by the address, never a name. The supervisor reads what the guest sends, so it opens nothing itself: the driver opens what it needs and passes it on (`start_darwin.go`). In a sandbox profile, a rule without a filter only applies where none with a filter does, so check each change with `TestSandboxes`. After changing any of these, `macosvz/helper/`, or the seed, boot a real VM on a Mac: `make vz-helper`, then `EINSORA_TEST_MACOS_VZ=1 go test ./internal/agent/drivers/macosvz -run TestRealMacVM -v` (CI's Macs can't run VMs). The seed and the list of networks are the `libvirt` driver's too, so run its test as well.
- **SQLite runs one transaction at a time** (one connection, `BEGIN IMMEDIATE`). That replaces Postgres's row locks, so never hold a transaction open while waiting on something else, never start one inside another, and keep transactions short: another process sharing the file waits at most 15 seconds.
- **The SQLite file is private:** it and its `-wal`, `-shm`, and `-journal` files must be `0600` regular files, in a directory others can't write to. Paths are resolved to absolute file paths; `:memory:` and `file:` URIs are refused, because SQLite would read them as something other than the file that was checked. Keep `workload_events` append-only (a trigger enforces this).
- **New cluster kind:** add the builder in `manifests/`, add the GVK to `kube.allowed`, and add the RBAC rule in `deploy/charts/einsora/templates/controller.yaml`. `TestBuildersOnlyEmitAllowedKinds` fails if the allowlist is missing an entry.
- **Unstructured types:** builders may use only `map[string]any`, `[]any`, `string`, `bool`, `int64`, and `float64`. Quantities are strings (`"64Gi"`, `"2"`). `cluster.CheckJSONTypes` enforces this in tests and in the fake backend.
- **OS-specific code** (agents and drivers): only in driver packages, behind build tags (`//go:build darwin`, `//go:build linux`), with a stub for other platforms so `make build-all` stays green.
- **No CGO.** Pick pure-Go dependencies so cross-compiling stays trivial.
- **State changes:** call `service.Transition(ctx, q, &w, to, reason, now)` inside `store.InTx`. Never call `UpdateWorkloadState` directly.
- **Time:** inject `now func() time.Time`, never call `time.Now()` inside logic, and store UTC.
- **Errors:** expected failures are `domain.Errorf(code, ...)`, and their message is shown to users. Wrap everything else with `%w`; it becomes a logged 500.
- **Logging:** `log/slog` with key-value pairs. Never log passwords, tokens, session values, SSH keys, agent certificates, or model URIs that carry credentials.
- **Credentials:** store only hashes (`credential.HashPassword`, `credential.HashToken`), and show a new API token only in the response that creates it. Hash passwords outside any store transaction: argon2id is slow on purpose, and SQLite runs one transaction at a time. Errors that may echo inputs (runtime, Kubernetes, and driver errors) go through `redact.Secrets` (or its wrapper `service.RedactSecrets`) first. Request-scoped lines use `requestInfoFrom(ctx).logAttrs()` in `api`: the request ID, plus the tenant and subject once authenticated.
- **Transparency** (rule 14, ADR-0015): every controller decision gets a specific, human-readable `reason` in `service.Transition` (for example `waiting for l40s-48gb capacity: requested 2 GPU(s), 0 free`, not `queued`). A decision that doesn't change state, such as a retry, gets a note (`service.Note`). New fields a user supplied belong in the export. If a field can hold a secret, redact it in `service.ExportWorkload` and add a `Redaction` entry; never drop data silently.
- **Reasons are a fixed vocabulary.** Never put raw runtime messages or errors into a reason: they can name internal objects, describe other tenants' use of the cluster, or echo credentials. `cluster.Backend.Observe` returns fixed text, and the raw error goes to the operator's log. Only trusted tenants see free-capacity counts.
- **Agents are not trusted with policy** (ADR-0016). A machine's owner and region come from its registration, never from its agent. A driver's isolation comes from `domain.LookupDriver`, never from the agent. Inventory is bounded and validated (`Machine.Validate`, `agents.checkInventory`) before it's stored. What an agent reports reaches a timeline only as a fixed reason (`protocol.Reason`), never as its own text. Desired state is computed from the store, never kept only in memory.
- **Placement lives in `controller/placement.go`**, as pure functions with unit tests: region and sharing (`Machine.CanHost`), isolation per the trust matrix (`Machine.Permits`), and free devices, CPUs, and memory. Stores re-check `CheckPlacement` in `SetPlacement`, and agents re-check the driver, isolation, and free GPUs.
- **No money** (rule 12): `metering` is usage accounting for quotas and fairness only.
- **Activity log** (ADR-0031): `authed` records every changing request, and the reads in `recordedReads`. A new changing route gets an action name in `api.activityActions`, and its handler calls `noteActivity` with its target and a short detail, built only from checked values: never a request body, a password, or a token. A route that isn't behind `authed` (sign-in, accepting an invite) records itself with `Server.record`.
- **Roles** (ADR-0029): a member sees only their own workloads. Every service method that returns or acts on a workload checks `sees(p, w)` (`domain.Principal.Sees`, which the access proxy checks too) and answers `hiddenWorkload()` (a 404) otherwise, and lists go through `visible`. Managing a team (invites, members, limits, machines and their enrollment) starts with `requireTeamAdmin`; creating teams, and a team's quota, need the owner. Every launch and start goes through `checkQuota` with the workload's creator (ADR-0030). A principal's role comes from its account at every request, never from the client. The team a request acts in comes only from `InTeam`, which lets the owner alone name another team.

## Testing

- `go test ./...` runs everything except Postgres tests, on macOS and Linux. `make test-cp-pg` runs those too, using Docker. A Postgres test takes `testutil.PostgresURL(t)`: a new schema of its own, dropped afterwards, and a skip without `EINSORA_TEST_DATABASE_URL`. Something that runs on both stores (a Lab runs on either, ADR-0043) is tested on both.
- Use `testutil.SeededStore`, `testutil.Catalog`, and `testutil.NewClock` rather than new fixtures.
- Every new endpoint needs a cross-tenant test: tenant B gets 404 for tenant A's object.
- Prefer table-driven tests. Controller tests drive `ReconcileOnce` with `fake.Backend` and assert on states.

## Planned changes (design accepted, not in code yet)

The [roadmap's Phase 1 task breakdown](../docs/roadmap.md#task-breakdown-the-solo-foundation-next-code-change)
has the full list. Until it lands:

- **Profiles and agents (ADR-0012, ADR-0013, ADR-0016):** don't assume Kubernetes, Postgres, or Linux outside their own packages. Everything above `cluster.Backend` and `store.Store` must work with the agent backend and SQLite. Networked agents with pinned enrollment, mutual TLS, persisted credentials and manual renewal are implemented (Phase 2, ADR-0027); dashboard enrollment and automatic renewal (ADR-0028) are built, and the relay to remote workloads (ADR-0035), and opening workloads from other computers (ADR-0036); all verified live between a Mac and a Linux machine (2026-12-20).
- **Regions (ADR-0009):** don't write code that assumes one region. Every workload, machine, and usage record carries one; the controller reconciles `Options.Region` only; regional queries (`WorkloadsInStates`, `GPUsAllocated`) take a `region` parameter.
- **Fallbacks (ADR-0010, ADR-0037; built):** don't treat the requested class (`gpu_class`) as the class that runs. Capacity, usage accounting, and display use `placed_class`, which the controller's `place` step records at admission, as `controller/placement.go` chose; quotas count `Workload.QuotaClass()`. A fallback is placed only through `admitFallback`, after `service.CheckQuota` for its class, and stores refuse a class the workload didn't accept (`Workload.CheckClass`). Events carry the attempt and placement (`service.Transition` and `Note` fill them from the workload), and metering accounts each interval by its opening event's, so keep `Attempt` and the placement on `w` current before writing an event. `service.Transition` refuses provisioning or a metered state for an unplaced workload. Moving back (ADR-0039) happens in `admit`, after every waiting workload, with the room left: a move is a replica added with `Replaces` and placed in the transaction that creates it, or a workload stopped with `Restarting`, which `park` starts again and `service.Transition` clears once it runs, fails, or is removed; one endpoint moves one replica at a time, and nothing moves a notebook or VM but its user (`service.MoveBack`).
- **Replicas (ADR-0038; built):** an endpoint's other replicas are workloads with `ReplicaOf` and `Replica`. They're stopped, started, scaled, deleted, opened, and given keys only through their endpoint: a service method that acts on a workload calls `managedByEndpoint` first, and one that acts on an endpoint applies to `replicasOf` it too. Every replica's own launch, start, and scale goes through `checkQuota`, for all of them at once. Anything that counts or serves an endpoint (request counts, keys, the gateway) does so under the endpoint's ID. A replica taking another's place (`TakingPlace`, ADR-0039) isn't counted among its endpoint's replicas until the move is done. A replica that fails while it starts or runs restarts on its own (ADR-0040): `Restarts` and `RestartAt` change only through `store.SetRestart` and `ClaimRestart`, compare-and-swaps; the store clears `RestartAt` in the same update when a workload leaves failed (`UpdateWorkloadState`); a restart checks the launch rules and limits again, a user's start counts from 0, and a stop calls it off.
- **Sharing (ADR-0014):** invite lists will join `Machine.CanHost`, and per-machine trust the placement in `controller/placement.go`. Keep placement logic there, in one place.

## Commands

```bash
go run ./cmd/einsora dev        # local stack on :8080 (macOS or Linux)
go test ./...                   # tests
go vet ./... && golangci-lint run
gofmt -l .                      # must print nothing
make -C .. build-all            # cross-compile for linux/amd64, linux/arm64, darwin/arm64
make -C .. load-test            # many clients at once, on SQLite (EINSORA_LOAD_SECONDS a phase)
```
