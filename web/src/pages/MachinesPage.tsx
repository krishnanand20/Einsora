import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router";

import { api } from "../api/client";
import { enrollmentPath } from "../enrollments";
import { gpusShown, memoryShown, seenAgo, systemShown } from "../machines";
import { seesTeam } from "../teams";

/**
 * Your machines: what each has, whether it's online, and how many of your workloads it holds. A
 * machine joins when Einsora runs on it; its status comes from when its agent was last seen.
 */
export function MachinesPage() {
  const client = useQueryClient();
  const [revokeId, setRevokeId] = useState<string | null>(null);
  const revoke = useMutation({
    mutationFn: api.revokeAgentCertificate,
    onSuccess: () => setRevokeId(null),
    onSettled: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: ["machines"] }),
        client.invalidateQueries({ queryKey: ["agent-enrollments"] }),
      ]);
    },
  });
  const machines = useQuery({
    queryKey: ["machines"],
    queryFn: api.listMachines,
  });
  // Only a team's admins add, renew, or revoke its machines (ADR-0029); the API decides.
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const manages = seesTeam(me.data?.role);

  if (machines.isPending) return <p>Loading…</p>;
  if (machines.isError) return <p className="error">{machines.error.message}</p>;

  const now = new Date();
  const items = machines.data.items;
  const revoking = items.find((m) => m.id === revokeId);
  return (
    <section>
      <div className="section-head">
        <h1>Machines</h1>
        <div className="head-actions">
          <button disabled={machines.isFetching} onClick={() => void machines.refetch()}>{machines.isFetching ? "Refreshing…" : "Refresh"}</button>
          {manages && <Link className="button" to={enrollmentPath()}>Agent enrollment</Link>}
        </div>
      </div>
      <p className="muted">
        The machines your workloads run on. A machine is online when its agent was seen in the last 3 minutes. Every
        machine is private to your team; sharing with other teams comes later. Whoever runs a machine can see what runs
        on it. Your team's admins add and revoke machines. Network agents also need a valid, unrevoked certificate.
        Refresh to update machine health.
      </p>
      {revoking && (
        <div className="notice" role="group" aria-label="Confirm agent revocation">
          <h2>Revoke agent access for {revoking.name}?</h2>
          <p>
            This blocks reconnection and new placement, and cancels pending renewal tokens.
            Programs already running on the host may continue. Workloads follow the offline grace period;
            recovery needs a fresh renewal token.
          </p>
          <button className="danger" disabled={revoke.isPending} onClick={() => revoke.mutate(revoking.id)}>Confirm agent revocation</button>{" "}
          <button disabled={revoke.isPending} onClick={() => { setRevokeId(null); revoke.reset(); }}>Cancel</button>
        </div>
      )}
      {revoke.isError && <p className="error" role="alert">{revoke.error.message}</p>}
      {items.length === 0 ? (
        <p className="muted">
          No machines yet. Running <code>einsora up</code> on a Mac or Linux PC registers it here.
        </p>
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>Status</th>
                <th>System</th>
                <th>CPUs</th>
                <th>Memory</th>
                <th>GPUs</th>
                <th>Region</th>
                <th>Your workloads</th>
                <th>Last seen</th>
                <th>Agent certificate</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {items.map((m) => (
                <tr key={m.id} id={`machine-${m.id}`}>
                  <td>{m.name}</td>
                  <td>
                    <span className={m.status === "online" ? "state state-running" : "state state-stopped"}>
                      {m.status}
                    </span>
                  </td>
                  <td>{systemShown(m)}</td>
                  <td>{m.cpus || "unknown"}</td>
                  <td>{memoryShown(m.memory_mib)}</td>
                  <td>{gpusShown(m)}</td>
                  <td>{m.region}</td>
                  <td>{m.workloads}</td>
                  <td title={m.last_seen_at ? new Date(m.last_seen_at).toLocaleString() : undefined}>
                    {seenAgo(m.last_seen_at, now)}
                  </td>
                  <td>
                    {m.agent_certificate ? (
                      <>
                        <span className={m.agent_certificate.status === "active" ? "state state-running" : "state state-failed"}>
                          {m.agent_certificate.status === "not_yet_valid" ? "not yet valid" : m.agent_certificate.status}
                        </span>
                        <small className="certificate-date">Expires {new Date(m.agent_certificate.expires_at).toLocaleString()}</small>
                        {m.agent_certificate.revoked_at && <small className="certificate-date">Revoked {new Date(m.agent_certificate.revoked_at).toLocaleString()}</small>}
                      </>
                    ) : <span className="muted">Local agent</span>}
                  </td>
                  <td className="actions">
                    {manages && m.agent_certificate && (
                      <>
                        <Link to={enrollmentPath(m.id)}>Renew {m.name}</Link>
                        {m.agent_certificate.status !== "revoked" && (
                          <button className="danger" disabled={revoke.isPending} onClick={() => { setRevokeId(m.id); revoke.reset(); }}>Revoke {m.name}</button>
                        )}
                      </>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
