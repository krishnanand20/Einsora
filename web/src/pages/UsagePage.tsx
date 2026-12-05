import { useQuery } from "@tanstack/react-query";
import { useState } from "react";

import { api } from "../api/client";
import { seesTeam } from "../teams";
import { hours, limitShown, period, type PeriodName, totals } from "../usage";

const periods: { name: PeriodName; label: string }[] = [
  { name: "this-month", label: "This month" },
  { name: "last-month", label: "Last month" },
  { name: "last-30-days", label: "Last 30 days" },
];

/**
 * What you may hold, and what ran (ADR-0030): your GPU limits, and hours of use, yours or, for a
 * team's admins, everyone's in the team. Hours only: Einsora is free, and nothing here is money.
 */
export function UsagePage() {
  const [name, setName] = useState<PeriodName>("this-month");
  const p = period(name, new Date());
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const quotas = useQuery({ queryKey: ["quotas"], queryFn: api.quotas });
  const usage = useQuery({ queryKey: ["usage", p.from, p.to], queryFn: () => api.usage(p.from, p.to) });
  const owner = me.data?.role === "owner" && me.data.auth_mode === "local";
  const teams = useQuery({
    queryKey: ["usage-teams", p.from, p.to],
    queryFn: () => api.teamsUsage(p.from, p.to),
    enabled: owner,
  });
  const requests = useQuery({
    queryKey: ["usage-requests", p.from, p.to],
    queryFn: () => api.inferenceUsage(p.from, p.to),
  });
  const team = seesTeam(me.data?.role);
  const rows = usage.data?.items ?? [];
  const sum = totals(rows);

  return (
    <section>
      <h1>Usage</h1>
      <p className="muted">
        Limits count the GPUs of a class held at once, by workloads that are pending, queued, starting, running, or
        stopping. Usage is hours of what ran, on the class it ran on; an hour counts once it has ended. Einsora is free:
        none of this is money.
      </p>

      <h2>Limits</h2>
      {quotas.isError && <p className="error">{quotas.error.message}</p>}
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Class</th>
              <th>Team in use</th>
              <th>Team limit</th>
              <th>Per person</th>
              {me.data?.auth_mode === "local" && (
                <>
                  <th>You hold</th>
                  <th>Your limit</th>
                </>
              )}
            </tr>
          </thead>
          <tbody>
            {(quotas.data?.items ?? []).map((q) => (
              <tr key={q.gpu_class}>
                <td>{q.gpu_class}</td>
                <td>{q.team.in_use}</td>
                <td>{q.team.max_gpus}</td>
                <td>{limitShown(q.per_person_max_gpus)}</td>
                {me.data?.auth_mode === "local" && (
                  <>
                    <td>{q.you?.in_use ?? "—"}</td>
                    <td>
                      {q.you ? limitShown(q.you.max_gpus) : "—"}
                      {q.you?.own && <span className="muted"> (yours alone)</span>}
                    </td>
                  </>
                )}
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <div className="section-head">
        <h2>{team ? "Hours in your team" : "Your hours"}</h2>
        <div className="head-actions">
          <select aria-label="Period" value={name} onChange={(e) => setName(e.target.value as PeriodName)}>
            {periods.map((x) => (
              <option key={x.name} value={x.name}>
                {x.label}
              </option>
            ))}
          </select>
        </div>
      </div>
      <p className="muted">
        {p.from} to {p.to}, UTC.
      </p>
      {usage.isError && <p className="error">{usage.error.message}</p>}
      {usage.isSuccess && rows.length === 0 ? (
        <p className="muted">Nothing ran in this period.</p>
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                {team && <th>Person</th>}
                <th>Class</th>
                <th>Region</th>
                <th>Workloads</th>
                <th>Hours</th>
                <th>GPU-hours</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => (
                <tr key={`${r.user_id ?? "-"}/${r.gpu_class}/${r.region}`}>
                  {team && <td>{r.email || <span className="muted">no account</span>}</td>}
                  <td>{r.gpu_class}</td>
                  <td>{r.region}</td>
                  <td>{r.workloads}</td>
                  <td>{hours(r.seconds)}</td>
                  <td>{hours(r.gpu_seconds)}</td>
                </tr>
              ))}
              <tr>
                <td colSpan={team ? 4 : 3}>
                  <strong>Total</strong>
                </td>
                <td>
                  <strong>{hours(sum.seconds)}</strong>
                </td>
                <td>
                  <strong>{hours(sum.gpu_seconds)}</strong>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      )}

      <h2>Model requests</h2>
      <p className="muted">
        Requests to {team ? "your team's" : "your"} model endpoints in the same period, by key or API token. Tokens are
        as the model server reported them; a stream reports them only when the client asks (
        <code>stream_options.include_usage</code>), and is otherwise counted as unreported, never guessed. Limited
        requests were refused for being over their key's rate limit: they never reached the model.
      </p>
      {requests.isError && <p className="error">{requests.error.message}</p>}
      {requests.isSuccess && requests.data.items.length === 0 ? (
        <p className="muted">No model requests in this period.</p>
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Endpoint</th>
                <th>Credential</th>
                {team && <th>Account</th>}
                <th>Requests</th>
                <th>Errors</th>
                <th>Prompt tokens</th>
                <th>Completion tokens</th>
                <th>Unreported</th>
                <th>Limited</th>
              </tr>
            </thead>
            <tbody>
              {(requests.data?.items ?? []).map((r) => (
                <tr key={`${r.workload_id}/${r.via}/${r.key_id ?? r.account}`}>
                  <td>{r.workload}</td>
                  <td>
                    {r.via === "endpoint_key" ? (
                      <>
                        key {r.key_name} <code>{r.key_prefix}…</code>
                      </>
                    ) : (
                      "API token"
                    )}
                  </td>
                  {team && <td>{r.account}</td>}
                  <td>{r.requests}</td>
                  <td>{r.errors}</td>
                  <td>{r.prompt_tokens}</td>
                  <td>{r.completion_tokens}</td>
                  <td>{r.unreported}</td>
                  <td>{r.limited}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {owner && (
        <>
          <h2>Every team</h2>
          {teams.isError && <p className="error">{teams.error.message}</p>}
          {teams.isSuccess && teams.data.items.length === 0 ? (
            <p className="muted">Nothing ran in this period.</p>
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>Team</th>
                    <th>Class</th>
                    <th>Workloads</th>
                    <th>Hours</th>
                    <th>GPU-hours</th>
                  </tr>
                </thead>
                <tbody>
                  {(teams.data?.items ?? []).map((r) => (
                    <tr key={`${r.team.slug}/${r.gpu_class}`}>
                      <td>{r.team.name}</td>
                      <td>{r.gpu_class}</td>
                      <td>{r.workloads}</td>
                      <td>{hours(r.seconds)}</td>
                      <td>{hours(r.gpu_seconds)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      )}
    </section>
  );
}
