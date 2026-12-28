# Networking

## Solo and Lab (node agents)

| Concern | Design | Status |
|---|---|---|
| Control plane address | Solo binds to `127.0.0.1` by default (`EINSORA_HTTP_ADDR`). In a Lab, agents connect to a listener of its own (`EINSORA_AGENT_LISTEN_ADDR`), and the dashboard and workloads are served to other computers over HTTPS ([ADR-0036](../adr/0036-opening-workloads-from-other-computers.md)), on the LAN or a WireGuard interface. | Built ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md), ADR-0036) |
| Agents joining | Each agent **dials out** to the control plane: one long-polled call, `POST /agent/v1/sync` over HTTPS with mutual TLS ([ADR-0016](../adr/0016-agent-protocol-and-machine-placement.md)), so it works behind home routers, NAT, and CGNAT. No inbound ports are opened on machines. In Solo, the agent runs inside the control plane's process, with no network at all. | Built ([ADR-0026](../adr/0026-agent-https-transport.md)) |
| Enrolment | A one-time token from the dashboard, after which the agent gets its own certificate, revocable per machine and renewed by the agent itself | Built ([ADR-0027](../adr/0027-agent-enrollment-and-credentials.md), [ADR-0028](../adr/0028-automatic-agent-certificate-renewal.md)) |
| Reaching your workloads | Through the access proxy on the control plane's machine, at `w-<id>.localhost`, authenticated per user ([ADR-0017](../adr/0017-local-workload-access-and-native-drivers.md)). **Workloads on other machines** are reached through their agent's **relay**: a second outbound connection over its mutual TLS, carrying one HTTP/2 stream per connection, only to a ready workload's own socket ([ADR-0035](../adr/0035-relay-to-other-machines.md)). **From other computers** ([ADR-0036](../adr/0036-opening-workloads-from-other-computers.md)): with `EINSORA_ACCESS_URL`, workloads open at `w-<id>.<a domain of yours>` (a wildcard DNS record pointing at the control plane), over HTTPS from the proxy's own wildcard certificate or a trusted proxy in front; see [lab-agents.md](../runbooks/lab-agents.md#open-workloads-from-other-computers). **VMs over SSH** ([ADR-0046](../adr/0046-ssh-into-vms-from-other-computers.md)): `einsora ssh` goes through a WebSocket to the VM's own host there, and the same relay, so no SSH port opens anywhere. | Built |
| Guest egress (non-owners) | No access to the host, the LAN, or private and link-local ranges. On Linux, each VM has a /30 NAT network of its own, from 10.213.0.0/16 or another range the machine isn't using, and a filter on every frame ([ADR-0045](../adr/0045-linux-vms-with-libvirt.md)). On a Mac, each VM's network ends in a process of its own, which checks each destination before it connects ([ADR-0047](../adr/0047-linux-vms-on-macs.md)). **Community workloads have no internet by default** (ADR-0014). | Built for `libvirt` and `macos-vz` VMs, whoever owns them; no-internet pools planned |
| Owner workloads | Normal network access, like any app on the machine | — |
| Labs across sites | Optional WireGuard between sites. Agents still dial out, so sites don't need public IPs. | Planned |

## Datacenter (Kubernetes)

### Address plan (defaults; change per site)

| Range | Use | Set in |
|---|---|---|
| 10.0.10.0/24 | Node network | inventory `node_ip` |
| 10.0.10.200–220 | MetalLB pool (Gateway and LoadBalancer IPs) | `deploy/environments/*.yaml` |
| 10.42.0.0/16 | Pod CIDR | `infra/ansible/group_vars/all/main.yml` |
| 10.43.0.0/16 | Service CIDR | same |
| 10.99.0.0/24 | WireGuard admin VPN | inventory `wireguard_address` |
| Public IPs | Gateway, and VM SSH later | ISP or colocation |

Give **each region its own non-overlapping ranges**, so regions can be linked later without
renumbering ([ADR-0009](../adr/0009-regions-global-control-plane-regional-cells.md)).

### Components

- **Cilium** provides the CNI, kube-proxy replacement, NetworkPolicy enforcement, Hubble, and Gateway API ([ADR-0007](../adr/0007-gateway-api-on-cilium.md)).
- **MetalLB** in L2 mode hands out LoadBalancer IPs on bare metal.
- **Gateway API**: one `Gateway` named `einsora` with HTTPS listeners for `api.`, `app.`, and `auth.`. cert-manager issues certificates through ACME HTTP-01.
- **WireGuard** is the intended admin path. The firewall that enforces it is a Phase 5 task.
- **Control plane versus regional entry points:** `api.`, `app.`, and `auth.` are served by the control plane. Workload traffic (`*.<region>.ep.` and `*.<region>.nb.` hosts, plus VM SSH) enters its region's own Gateway directly.
- **Inference gateway** ([ADR-0010](../adr/0010-fallbacks-cpu-placement-and-inference-failover.md)): endpoint keys ([ADR-0032](../adr/0032-endpoint-api-keys.md)) request and token counts ([ADR-0033](../adr/0033-request-and-token-counts.md)), and rate limits per key ([ADR-0034](../adr/0034-rate-limits-per-endpoint-key.md)) are built into the access proxy, for endpoints on any machine (through the relay, [ADR-0035](../adr/0035-relay-to-other-machines.md)), called from the control plane's machine or, with a domain for workloads, from anywhere over HTTPS ([ADR-0036](../adr/0036-opening-workloads-from-other-computers.md)); failover is planned. It routes by API key → tenant → endpoint, never by hostname alone.

### Tenant traffic rules

These are generated by `manifests.Tenant` for every tenant namespace.

| Direction | Allowed |
|---|---|
| Ingress | From the same namespace, and from the Gateway proxy (the Cilium `ingress` entity) |
| Egress | To the same namespace, DNS, and the model store (`einsora.dev/role: model-store`). Also the public internet (`0.0.0.0/0` minus private and link-local ranges). |

Gaps to close:

- **IPv6:** the policies are IPv4-only, so keep clusters single-stack IPv4 until that changes.
- **Node public IPs:** add a Cilium cluster-wide policy that stops tenant pods reaching nodes on their public addresses.
- **Abuse:** block port 25, rate-limit new connections, and alert on scan-like flows.

### Exposing workloads (Phase 5)

| Workload | Proposal |
|---|---|
| Endpoint | `<id>.<region>.ep.<domain>`, with a wildcard certificate per region (DNS-01), through the inference gateway |
| Notebook | `<id>.<region>.nb.<domain>`, behind an authenticating proxy (oauth2-proxy with the IdP) |
| VM SSH | A shared IP with a port per VM, or a MetalLB IP per VM, or a bastion |

### Physical network

- At least 2× 25 GbE per node, plus a 1 GbE BMC port on a separate management switch.
- Ceph wants its own VLAN or NICs at 25 GbE or more.
- Dual ISP uplinks and static public IPs per site, and check the provider's DDoS protection.
- Multi-node training (InfiniBand or RoCE) is out of scope until there's demand.
