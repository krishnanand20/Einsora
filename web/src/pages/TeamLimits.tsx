import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";

import { api } from "../api/client";
import type { Member, Quota, QuotaChange, Role } from "../api/types";
import { parseLimit } from "../usage";

const notALimit = "A limit is a whole number of GPUs, or empty for none.";

/**
 * A team's GPU limits, for its admins (ADR-0030): the team's quota (the instance's owner sets it),
 * the cap per person, and accounts' own limits, which replace the cap for them.
 */
export function TeamLimits({ role, members }: { role: Role; members: Member[] }) {
  const queryClient = useQueryClient();
  const quotas = useQuery({ queryKey: ["quotas"], queryFn: api.quotas });
  const [formError, setFormError] = useState<string | null>(null);
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["quotas"] });
  const change = useMutation({
    mutationFn: ({ gpuClass, ch }: { gpuClass: string; ch: QuotaChange }) => api.changeQuota(gpuClass, ch),
    onSettled: refresh,
  });
  const own = useMutation({
    mutationFn: ({ id, gpuClass, max }: { id: string; gpuClass: string; max: number | null }) =>
      api.setAccountLimit(id, gpuClass, max),
    onSettled: refresh,
  });
  const owner = role === "owner";

  function onSave(e: FormEvent<HTMLFormElement>, q: Quota) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    const ch: QuotaChange = {};
    if (owner) {
      const team = parseLimit(String(f.get("team")));
      if (team === undefined || team === null) return setFormError("The team's limit is a whole number of GPUs.");
      if (team !== q.team.max_gpus) ch.max_gpus = team;
    }
    const perPerson = parseLimit(String(f.get("per_person")));
    if (perPerson === undefined) return setFormError(notALimit);
    if (perPerson !== q.per_person_max_gpus) ch.per_person_max_gpus = perPerson;
    setFormError(null);
    if (Object.keys(ch).length > 0) change.mutate({ gpuClass: q.gpu_class, ch });
  }

  function onOwn(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    const max = parseLimit(String(f.get("max")));
    if (max === undefined || max === null) return setFormError("An account's own limit is a whole number of GPUs.");
    setFormError(null);
    own.mutate({ id: String(f.get("member")), gpuClass: String(f.get("class")), max });
  }

  const rows = quotas.data?.items ?? [];
  return (
    <>
      <h2>GPU limits</h2>
      <p className="muted">
        Each counts the GPUs of a class held at once. {owner ? "You set" : "The instance's owner sets"} the team's limit;
        the team's admins may cap what each person holds (empty: no cap), and give an account its own limit instead.
        The strictest limit applies.
      </p>
      {quotas.isError && <p className="error">{quotas.error.message}</p>}
      {formError && <p className="error">{formError}</p>}
      {change.isError && <p className="error">{change.error.message}</p>}
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Class</th>
              <th>In use</th>
              <th>Team limit</th>
              <th>Per person</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows.map((q) => (
              <tr key={`${q.gpu_class}/${q.team.max_gpus}/${q.per_person_max_gpus}`}>
                <td>{q.gpu_class}</td>
                <td>{q.team.in_use}</td>
                <td>
                  {owner ? (
                    <input form={`limits-${q.gpu_class}`} name="team" inputMode="numeric" size={4}
                      defaultValue={q.team.max_gpus} aria-label={`Team limit for ${q.gpu_class}`} />
                  ) : (
                    q.team.max_gpus
                  )}
                </td>
                <td>
                  <input form={`limits-${q.gpu_class}`} name="per_person" inputMode="numeric" size={4} placeholder="none"
                    defaultValue={q.per_person_max_gpus ?? ""} aria-label={`Limit per person for ${q.gpu_class}`} />
                </td>
                <td className="actions">
                  <form id={`limits-${q.gpu_class}`} onSubmit={(e) => onSave(e, q)}>
                    <button type="submit" disabled={change.isPending}>
                      save
                    </button>
                  </form>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <h3>Own limits</h3>
      {own.isError && <p className="error">{own.error.message}</p>}
      {(quotas.data?.accounts ?? []).length > 0 && (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Member</th>
                <th>Class</th>
                <th>Holds</th>
                <th>Own limit</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {(quotas.data?.accounts ?? []).map((a) => (
                <tr key={`${a.user_id}/${a.gpu_class}`}>
                  <td>{a.email}</td>
                  <td>{a.gpu_class}</td>
                  <td>{a.in_use}</td>
                  <td>{a.max_gpus}</td>
                  <td className="actions">
                    <button
                      className="danger"
                      disabled={own.isPending}
                      title="The cap per person applies to them again"
                      onClick={() => own.mutate({ id: a.user_id, gpuClass: a.gpu_class, max: null })}
                    >
                      remove
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <form className="form" onSubmit={onOwn}>
        <div className="row">
          <label>
            Member
            <select name="member" required>
              {members.map((m) => (
                <option key={m.id} value={m.id}>
                  {m.email}
                </option>
              ))}
            </select>
          </label>
          <label>
            Class
            <select name="class" required>
              {rows.map((q) => (
                <option key={q.gpu_class} value={q.gpu_class}>
                  {q.gpu_class}
                </option>
              ))}
            </select>
          </label>
          <label>
            Own limit
            <input name="max" inputMode="numeric" size={4} required placeholder="2" />
          </label>
        </div>
        <button type="submit" disabled={own.isPending}>
          Set own limit
        </button>
      </form>
    </>
  );
}
