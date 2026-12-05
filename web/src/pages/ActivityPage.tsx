import { useInfiniteQuery, useMutation, useQuery } from "@tanstack/react-query";
import { useState } from "react";

import { actionLabel, resultShown } from "../activity";
import { api } from "../api/client";
import { seesTeam } from "../teams";
import { period, type PeriodName } from "../usage";

/**
 * The team's activity log (ADR-0031): who did what through the API, refused actions too, newest
 * first, each with the request ID that finds the operator's log lines. A member sees their own.
 * Never a password, a token, or a request's body.
 */
export function ActivityPage() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const log = useInfiniteQuery({
    queryKey: ["activity"],
    queryFn: ({ pageParam }) => api.activity(pageParam),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next_before,
  });
  const [name, setName] = useState<PeriodName>("this-month");
  const download = useMutation({
    mutationFn: () => {
      const p = period(name, new Date());
      return api.exportActivity(p.from, p.to);
    },
    onSuccess: ({ blob, filename }) => {
      const url = URL.createObjectURL(blob);
      const link = document.createElement("a");
      link.href = url;
      link.download = filename;
      link.click();
      URL.revokeObjectURL(url);
    },
  });
  const entries = log.data?.pages.flatMap((p) => p.items) ?? [];
  const team = seesTeam(me.data?.role);

  return (
    <section>
      <div className="section-head">
        <h1>Activity</h1>
        <div className="head-actions">
          <select aria-label="Period to download" value={name} onChange={(e) => setName(e.target.value as PeriodName)}>
            <option value="this-month">This month</option>
            <option value="last-month">Last month</option>
            <option value="last-30-days">Last 30 days</option>
          </select>
          <button disabled={download.isPending} onClick={() => download.mutate()}>
            {download.isPending ? "Preparing…" : "Download log"}
          </button>
        </div>
      </div>
      <p className="muted">
        {team ? "What everyone in your team did" : "What you did"} through Einsora, including what was refused. Each entry
        has the request ID an operator can use to find the server's log lines. Passwords, tokens, and what was typed
        into forms are never recorded.
      </p>
      {download.isError && <p className="error">{download.error.message}</p>}
      {log.isError && <p className="error">{log.error.message}</p>}
      {log.isSuccess && entries.length === 0 ? (
        <p className="muted">Nothing yet.</p>
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>When</th>
                <th>Who</th>
                <th>Action</th>
                <th>Target</th>
                <th>Detail</th>
                <th>Result</th>
                <th>Request ID</th>
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => (
                <tr key={e.id}>
                  <td>{new Date(e.at).toLocaleString()}</td>
                  <td>
                    {e.actor}
                    <div className="muted">{e.credential}</div>
                  </td>
                  <td>
                    {actionLabel(e.action)}
                    <div className="muted">
                      <code>{e.action}</code>
                    </div>
                  </td>
                  <td>{e.target ?? ""}</td>
                  <td>{e.detail ?? ""}</td>
                  <td className={e.error ? "error" : undefined}>{resultShown(e)}</td>
                  <td>
                    <code>{e.request_id}</code>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {log.hasNextPage && (
        <p>
          <button disabled={log.isFetchingNextPage} onClick={() => void log.fetchNextPage()}>
            {log.isFetchingNextPage ? "Loading…" : "Load older"}
          </button>
        </p>
      )}
    </section>
  );
}
