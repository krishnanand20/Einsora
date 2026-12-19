# web: Einsora dashboard

The dashboard, built with React, Vite, and TanStack Query. Users launch **GPU VMs**, **Jupyter
notebooks**, and **model endpoints** from a catalog-driven form, watch their state live, and stop,
start, or delete them. Each workload's page shows its full timeline (every state change and note, when,
why, and by whom) and a **Download full log** button that saves the complete export as JSON
([logs and transparency](../docs/architecture/logs-and-transparency.md)). **Show deleted** on the
workloads list brings back deleted workloads, whose pages and logs stay available. Error messages include
the request ID, so an operator can find the exact log lines.

```bash
make dev        # from the repo root: API on :8080
npm install
npm run dev     # http://localhost:5173
```

In dev mode, requests carry `X-Dev-Tenant: acme`. Set `VITE_DEV_TENANT` to act as another seeded
tenant: `globex` (untrusted), or `internal` (trusted, which also sees internal-only GPU classes).

The **Machines → Agent enrollment** page creates short-lived join and renewal tokens for the
configured region, shows each secret once, and lists enrollment history. Creating a token needs
the current password for local accounts. The Machines page shows public certificate status and
expiry, with renewal links and confirmed revocation. Refresh updates machine health; pending
enrollments refresh while waiting for a worker. Local Solo agents have no certificate controls.
Disabled enrollment and unsupported authentication are explained without offering a creation form.
Passwords and tokens stay out of the query/mutation cache, URLs and browser storage; leaving a
pending creation aborts the request. See the [Lab runbook](../docs/runbooks/lab-agents.md).

```sh
npm run typecheck
npm test
npm run build
npm run test:browser  # requires installed Chrome; CHROME_BIN can select its executable
```

The browser check uses local API fixtures and a temporary isolated Chrome profile. It checks
pending mutation caches (including offline mode), one-time secret handling, renewal commands,
errors with request IDs, confirmations, region restrictions, disabled enrollment and cancellation.
It installs no dependencies and never contacts a real control plane.

How it's served:

- **Solo:** built into the `einsora` binary (`make build`) and served by `einsora up` on localhost.
- **Datacenter:** the static build is served by nginx (see `Dockerfile`). The Gateway routes `app.<domain>` here and `api.<domain>` to the control plane.

Planned (ADR-0014, ADR-0016):

- a machine picker on the launch form (placement chooses the machine today)
- sharing settings and host disclosures (Phase 4)
