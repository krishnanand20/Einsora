import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type { FormEvent } from "react";

import { api } from "../api/client";
import { useSwitchTeam } from "../switchTeam";

/**
 * Every team on this instance, for its owner (ADR-0029): create one, or switch to act in it. Your
 * actions in a team are recorded as yours in its timelines.
 */
export function TeamsPage() {
  const queryClient = useQueryClient();
  const switchTeam = useSwitchTeam();
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const teams = useQuery({ queryKey: ["teams"], queryFn: api.listTeams });
  const create = useMutation({
    mutationFn: api.createTeam,
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["teams"] }),
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    create.mutate({
      slug: String(f.get("slug")).trim(),
      name: String(f.get("name")).trim() || undefined,
      trusted: f.get("trusted") === "on",
      gpus: Number(f.get("gpus")) || undefined,
    });
    e.currentTarget.reset();
  }

  return (
    <section>
      <h1>Teams</h1>
      <p className="muted">
        A team has its own members, workloads, machines, and GPU limits; nobody outside it sees them, except you, the
        instance's owner. Switch to a team to invite people into it and see its workloads.
      </p>

      <h2>New team</h2>
      <form className="form" onSubmit={onSubmit}>
        <div className="row">
          <label>
            Short name
            <input name="slug" required maxLength={40} placeholder="cs101" title="lowercase letters, digits, and -" />
          </label>
          <label>
            Display name
            <input name="name" maxLength={80} placeholder="CS 101" />
          </label>
          <label>
            GPUs of each class at once
            <input name="gpus" type="number" min={1} defaultValue={2} />
          </label>
        </div>
        <label>
          <input name="trusted" type="checkbox" /> Trusted: my own people, who may run workloads natively on the team's
          machines, without strong isolation between them
        </label>
        <p className="muted">
          Machines belong to one team, so a new team uses only machines enrolled into it (switch to it, then Machines →
          Agent enrollment). An invited team gets strong isolation: it can run VMs, on Macs and Linux machines, and
          nothing else there yet. Sharing your own machines with other teams comes later.
        </p>
        {create.isError && <p className="error">{create.error.message}</p>}
        {create.isSuccess && (
          <p>
            Created {create.data.name}.{" "}
            <button className="link" onClick={() => void switchTeam(create.data.slug)}>
              Switch to it
            </button>
          </p>
        )}
        <button type="submit" disabled={create.isPending}>
          Create team
        </button>
      </form>

      <h2>All teams</h2>
      {teams.isError && <p className="error">{teams.error.message}</p>}
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Short name</th>
              <th>Tier</th>
              <th>Created</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {(teams.data?.items ?? []).map((t) => (
              <tr key={t.slug}>
                <td>{t.name}</td>
                <td>
                  <code>{t.slug}</code>
                </td>
                <td>{t.tier === "trusted" ? "trusted" : "invited"}</td>
                <td>{new Date(t.created_at).toLocaleString()}</td>
                <td className="actions">
                  {t.slug === me.data?.tenant ? (
                    <span className="muted">acting here</span>
                  ) : (
                    <button onClick={() => void switchTeam(t.slug)}>Switch to</button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}
