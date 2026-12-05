import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";

import { api } from "../api/client";
import type { CreatedEndpointKey } from "../api/types";
import { maxRequestsPerMinute, parseRateLimit, rateLimitShown } from "../endpointKeys";

const expiries = [
  { days: 30, label: "30 days" },
  { days: 90, label: "90 days" },
  { days: 365, label: "1 year" },
  { days: 0, label: "Never" },
];

function when(at?: string) {
  return at ? new Date(at).toLocaleString() : "—";
}

/**
 * An endpoint's keys (ADR-0032): give an app access to this model, and nothing else in Einsora,
 * without an API token, with an optional rate limit (ADR-0034). A new key is shown once and kept only
 * in this page's memory.
 */
export function EndpointKeys({ workloadId }: { workloadId: string }) {
  const queryClient = useQueryClient();
  const keys = useQuery({ queryKey: ["endpoint-keys", workloadId], queryFn: () => api.endpointKeys(workloadId) });
  const [created, setCreated] = useState<CreatedEndpointKey | null>(null);
  const [copied, setCopied] = useState(false);
  const [formError, setFormError] = useState("");
  const [editing, setEditing] = useState<{ id: string; text: string; error: string } | null>(null);
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["endpoint-keys", workloadId] });
  const create = useMutation({
    mutationFn: ({ name, days, rpm }: { name: string; days: number; rpm: number }) =>
      api.createEndpointKey(workloadId, name, days, rpm),
    onSuccess: (k) => {
      setCreated(k);
      setCopied(false);
      void refresh();
    },
  });
  const revoke = useMutation({
    mutationFn: (keyId: string) => api.revokeEndpointKey(workloadId, keyId),
    onSettled: refresh,
  });
  const setLimit = useMutation({
    mutationFn: ({ keyId, rpm }: { keyId: string; rpm: number }) => api.setEndpointKeyLimit(workloadId, keyId, rpm),
    onSuccess: () => setEditing(null),
    onSettled: refresh,
  });

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    const rpm = parseRateLimit(String(f.get("rpm")));
    if (typeof rpm !== "number") {
      setFormError(rpm.error);
      return;
    }
    setFormError("");
    create.mutate({ name: String(f.get("name")).trim(), days: Number(f.get("days")), rpm });
    e.currentTarget.reset();
  }

  function saveLimit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!editing) return;
    const rpm = parseRateLimit(editing.text);
    if (typeof rpm !== "number") {
      setEditing({ ...editing, error: rpm.error });
      return;
    }
    setLimit.mutate({ keyId: editing.id, rpm });
  }

  return (
    <>
      <h2>API keys</h2>
      <p className="muted">
        A key lets an app call this model, and nothing else: not your other workloads, not Einsora's API. It works
        while it hasn't expired or been revoked, and while the person who made it is still allowed to see this endpoint.
        A rate limit caps the requests a minute it may send, in bursts of up to that many; over it, the app is told to
        retry later (429), and the request counts as limited on the Usage page.
      </p>
      {created && (
        <div className="notice">
          <p>
            <strong>Copy the key for {created.name} now.</strong> It won't be shown again.
          </p>
          <code className="secret">{created.key}</code>
          <p>
            <button onClick={() => void navigator.clipboard?.writeText(created.key).then(() => setCopied(true))}>
              {copied ? "Copied" : "Copy key"}
            </button>{" "}
            <button onClick={() => setCreated(null)}>Done</button>
          </p>
        </div>
      )}
      <form className="form" onSubmit={onSubmit}>
        <div className="row">
          <label>
            Name
            <input name="name" required maxLength={64} placeholder="my app" />
          </label>
          <label>
            Expires
            <select name="days" defaultValue={90}>
              {expiries.map((e) => (
                <option key={e.days} value={e.days}>
                  {e.label}
                </option>
              ))}
            </select>
          </label>
          <label>
            Requests a minute
            <input name="rpm" inputMode="numeric" pattern="[0-9]*" placeholder="no limit" />
          </label>
        </div>
        {formError && <p className="error">{formError}</p>}
        {create.isError && <p className="error">{create.error.message}</p>}
        <button type="submit" disabled={create.isPending}>
          Create key
        </button>
      </form>
      {keys.isError && <p className="error">{keys.error.message}</p>}
      {revoke.isError && <p className="error">{revoke.error.message}</p>}
      {setLimit.isError && <p className="error">{setLimit.error.message}</p>}
      {(keys.data?.items ?? []).length > 0 && (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>Key</th>
                <th>Made by</th>
                <th>Created</th>
                <th>Expires</th>
                <th>Last used</th>
                <th>Limit</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {(keys.data?.items ?? []).map((k) => (
                <tr key={k.id}>
                  <td>{k.name}</td>
                  <td>
                    <code>{k.prefix}…</code>
                  </td>
                  <td>{k.created_by}</td>
                  <td>{when(k.created_at)}</td>
                  <td>{k.expires_at ? when(k.expires_at) : "never"}</td>
                  <td>{when(k.last_used_at)}</td>
                  <td>
                    {editing?.id === k.id ? (
                      <form className="actions" onSubmit={saveLimit}>
                        <input
                          aria-label={`Requests a minute for ${k.name}`}
                          inputMode="numeric"
                          pattern="[0-9]*"
                          placeholder={`0-${maxRequestsPerMinute}`}
                          value={editing.text}
                          onChange={(e) => setEditing({ ...editing, text: e.target.value, error: "" })}
                          autoFocus
                        />
                        <button type="submit" disabled={setLimit.isPending}>
                          save
                        </button>
                        <button type="button" onClick={() => setEditing(null)}>
                          cancel
                        </button>
                      </form>
                    ) : (
                      rateLimitShown(k.requests_per_minute)
                    )}
                    {editing?.id === k.id && editing.error && <p className="error">{editing.error}</p>}
                  </td>
                  <td className="actions">
                    {k.revoked_at ? (
                      <span className="muted">revoked {when(k.revoked_at)}</span>
                    ) : (
                      <>
                        <button
                          onClick={() =>
                            setEditing({ id: k.id, text: k.requests_per_minute > 0 ? String(k.requests_per_minute) : "", error: "" })
                          }
                        >
                          limit
                        </button>
                        <button className="danger" disabled={revoke.isPending} onClick={() => revoke.mutate(k.id)}>
                          revoke
                        </button>
                      </>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}
