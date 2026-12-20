# Add a machine or node

Every machine belongs to one region (ADR-0009), so use that region's inventory and environment file.

## Lab: add an agent machine

[lab-agents.md](lab-agents.md) has every step and setting; in short:

1. Install the same Einsora version on the machine (see [00-quickstart.md](00-quickstart.md), or [mac-host.md](mac-host.md) for a Mac).
2. On the control plane: **Machines → Agent enrollment** in the dashboard, or `einsora enroll-token`, makes a token, shown once.
3. On the new machine, with the token in `EINSORA_ENROLLMENT_TOKEN`, run `einsora agent -server <url> -ca-sha256 <fingerprint>` ([worker host](lab-agents.md#worker-host)). The agent dials out, so no ports need opening.
4. **Check:** the machine shows Online, with the right CPU, RAM, and accelerators (NVIDIA GPUs, or the Apple GPU and its unified memory). Every NVIDIA GPU with 4 GB or more and every Apple Silicon Mac gets a class by its memory, with nothing to configure ([ADR-0044](../adr/0044-every-detected-gpu-gets-a-class.md)).
5. **Burn-in** if it has a GPU: `einsora-ml burnin` (CUDA on NVIDIA, Metal on a Mac; see [ml/README.md](../../ml/README.md#burn-in-a-gpu)).
6. **Sharing level:** new machines are **private**; sharing them comes with Phase 4 (ADR-0014).

## Datacenter: add a Kubernetes node

**CPU worker nodes** (for CPU instances and fallback, ADR-0010) and control-plane CPU servers skip the
`iommu` role, the GPU steps, and the GPU burn-in. Check that their CPU capacity shows up for the CPU classes instead.

1. **Before racking:** firmware updates and BIOS settings as in [01, step 1](01-node-bootstrap.md#1-biosuefi).
2. **Install Ubuntu** as in 01, step 2.
3. **Inventory:** add the host to `infra/ansible/inventory/hosts.yml`:
   - under `k3s_servers` if you're growing to 3 servers for HA, otherwise under `k3s_agents`
   - set `gpu_workload_config` for its role (container or vm-passthrough)
   - add its WireGuard key to the vault
4. **Ansible**, limited to the new host:
   ```bash
   ansible-playbook site.yml --limit <new-host> --check --diff --ask-vault-pass
   ansible-playbook site.yml --limit <new-host> --ask-vault-pass -e iommu_allow_reboot=true
   ```
5. **Join check:** `kubectl get nodes` shows the node Ready, with GPU Operator pods running on it.
6. **Burn-in** on every GPU ([02, burn-in](02-gpu-passthrough.md#burn-in-required-before-anyone-else-uses-a-gpu)). If a GPU fails, keep the node out of service: cordon it and arrange a repair or replacement.
7. **Capacity:** if the node has a new GPU model, add a GPU class to `deploy/catalog.yaml` (the Datacenter's catalog) and the device to `gpuPassthrough.devices`.
   The controller picks up capacity automatically. Verify that its next admission pass uses the new GPUs.
8. **Storage:** with Longhorn, raise `storage.replicas` once there are at least 3 nodes, and check that existing volumes rebuild. With Ceph, check that new OSDs joined and wait for `HEALTH_OK`.
9. **Watch the first week:** XID and ECC errors, temperatures under real load, and power draw against the circuit budget.

## Removing a node or machine

1. **Tell the affected users first**, then stop or move their workloads. Datacenter: `kubectl cordon <node>`. Lab: disable the machine in the dashboard.
2. Datacenter: `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`.
3. Datacenter storage: for Ceph, mark the node's OSDs out and wait for rebalance. For Longhorn, evict its replicas.
4. Remove it: `kubectl delete node <node>` and remove the host from inventory, or revoke the agent's certificate in the dashboard.
