import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router";

import { api } from "../api/client";
import type { CreatedAgentEnrollment, CreateAgentEnrollmentInput } from "../api/types";
import { enrollmentCommand, enrollmentPath, enrollmentStatus } from "../enrollments";

export function AgentEnrollmentsPage() {
  const client = useQueryClient();
  const [params, setParams] = useSearchParams();
  const machineId = params.get("machine") ?? "";
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const machines = useQuery({ queryKey: ["machines"], queryFn: api.listMachines });
  const enrollments = useQuery({
    queryKey: ["agent-enrollments"],
    queryFn: api.listAgentEnrollments,
    refetchInterval: (q) => q.state.data?.items.some((e) => enrollmentStatus(e, new Date()) === "pending") ? 5_000 : false,
  });
  // Passwords and one-time tokens never enter mutation variables/results. Clear the form
  // ref as the request starts; only the in-flight request and secret display retain them.
  const pendingInput = useRef<CreateAgentEnrollmentInput | null>(null);
  const requestController = useRef<AbortController | null>(null);
  const [created, setCreated] = useState<{ enrollment: CreatedAgentEnrollment; renewal: boolean } | null>(null);
  const [createError, setCreateError] = useState<string | null>(null);
  const [copyMessage, setCopyMessage] = useState("");
  const [revokeId, setRevokeId] = useState<string | null>(null);
  const [now, setNow] = useState(() => new Date());
  const create = useMutation({
    gcTime: 0,
    networkMode: "always", // an offline browser must fail the request, never queue its password
    retry: false,
    mutationFn: async () => {
      const input = pendingInput.current;
      pendingInput.current = null;
      if (!input) throw new Error("No enrollment request is pending.");
      requestController.current = new AbortController();
      const enrollment = await api.createAgentEnrollment(input, requestController.current.signal);
      setCreated({ enrollment, renewal: Boolean(input.machine_id) });
    },
    onError: (err) => setCreateError(err.message),
    onSettled: () => {
      requestController.current = null;
      create.reset();
      void client.invalidateQueries({ queryKey: ["agent-enrollments"] });
    },
  });

  useEffect(() => () => {
    pendingInput.current = null;
    requestController.current?.abort();
  }, []);
  const revoke = useMutation({
    mutationFn: api.revokeAgentEnrollment,
    onSuccess: (_data, id) => {
      setRevokeId(null);
      if (created?.enrollment.id === id) setCreated(null);
    },
    onSettled: () => client.invalidateQueries({ queryKey: ["agent-enrollments"] }),
  });

  useEffect(() => setNow(new Date()), [enrollments.data]);

  // Update expiry labels once at the nearest deadline, without polling completed enrollments.
  useEffect(() => {
    const deadlines = enrollments.data?.items.map((e) => Date.parse(e.expires_at)).filter((at) => at > Date.now()) ?? [];
    if (deadlines.length === 0) return;
    const timer = setTimeout(() => setNow(new Date()), Math.min(...deadlines) - Date.now() + 10);
    return () => clearTimeout(timer);
  }, [enrollments.data, now]);
  useEffect(() => {
    if (!created) return;
    const timer = setTimeout(() => setCreated(null), Math.max(0, Date.parse(created.enrollment.expires_at) - Date.now()));
    return () => clearTimeout(timer);
  }, [created]);

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (create.isPending || pendingInput.current) return;
    const form = event.currentTarget;
    const fields = new FormData(form);
    const password = String(fields.get("password") ?? "");
    const input: CreateAgentEnrollmentInput = machineId
      ? { machine_id: machineId, password }
      : { name: String(fields.get("name") ?? "").trim(), password };
    const field = form.elements.namedItem("password");
    if (field instanceof HTMLInputElement) field.value = "";
    setCreateError(null);
    setCopyMessage("");
    pendingInput.current = input;
    create.mutate();
  }

  async function copy() {
    if (!created) return;
    try {
      if (!navigator.clipboard) throw new Error("clipboard unavailable");
      await navigator.clipboard.writeText(created.enrollment.token);
      setCopyMessage("Token copied. Keep it private.");
    } catch {
      setCopyMessage("Copy is unavailable. Select and copy the token above.");
    }
  }

  if (me.isPending || machines.isPending || enrollments.isPending) return <p>Loading…</p>;
  if (me.isError) return <p className="error">{me.error.message}</p>;
  if (machines.isError) return <p className="error">{machines.error.message}</p>;
  if (enrollments.isError) return <p className="error">{enrollments.error.message}</p>;

  const settings = enrollments.data;
  const machine = machines.data.items.find((m) => m.id === machineId);
  const canCreate = me.data.auth_mode === "local" || me.data.auth_mode === "dev";
  const targetError = machineId && !machine?.agent_certificate
    ? "Network machine not found in this account."
    : machine && machine.region !== settings.region
      ? `This machine is in ${machine.region}. Use that region's dashboard to renew its certificate.`
      : null;
  const revoking = settings.items.find((e) => e.id === revokeId);
  return (
    <section>
      <Link to="/machines">← Machines</Link>
      <h1 className="page-heading">Agent enrollment</h1>
      <p className="muted">
        Add a Mac or Linux machine to your account, or renew an existing machine's certificate. Machines stay private.
        Notebooks and endpoints on these machines open like local ones, through each machine's relay: from a browser on the control-plane host, or from any computer once workloads have a domain of their own (<code>EINSORA_ACCESS_URL</code>).
      </p>

      {!settings.enabled && (
        <p className="notice">Network enrollment is disabled. Ask the operator to configure the regional agent listener.</p>
      )}
      {!canCreate && (
        <p className="notice">Creating enrollment tokens needs a local account session and password. The operator can also use <code>einsora enroll-token</code> on the control-plane host.</p>
      )}

      {created ? (
        <div className="notice" aria-labelledby="new-enrollment-title">
          <h2 id="new-enrollment-title">{created.renewal ? "Renew" : "Join"} {created.enrollment.name}</h2>
          <p><strong>Copy this token now.</strong> It is shown once and expires {new Date(created.enrollment.expires_at).toLocaleString()}.</p>
          <code className="secret" data-testid="enrollment-token">{created.enrollment.token}</code>
          <p>
            <button onClick={() => void copy()}>Copy token</button>{" "}
            <button onClick={() => { setCreated(null); setCopyMessage(""); }}>Done</button>
          </p>
          <p role="status">{copyMessage}</p>
          <p>Region: <strong>{created.enrollment.region}</strong> · Machine ID: <code>{created.enrollment.machine_id}</code></p>
          <p>
            {created.renewal && "Stop the agent first and keep its existing state directory. "}
            On the worker with Einsora installed, run these commands in bash or zsh, then paste the token at the prompt.
            Add <code>-state-dir</code> if you use a custom directory.
          </p>
          <pre className="command"><code>{enrollmentCommand(created.enrollment, created.renewal)}</code></pre>
          <p className="muted">
            The token stays out of command arguments and shell history. The agent verifies the server and CA fingerprint
            before sending it. Reconnects use its saved identity; renewal preserves the machine ID and workload data.
          </p>
        </div>
      ) : settings.enabled && canCreate && (
        <form className="form enrollment-form" onSubmit={submit}>
          <label>
            Action
            <select value={machineId} disabled={create.isPending} onChange={(e) => { setCreateError(null); setParams(e.target.value ? { machine: e.target.value } : {}); }}>
              <option value="">Add a new machine</option>
              {machines.data.items.filter((m) => m.agent_certificate).map((m) => (
                <option key={m.id} value={m.id}>Renew {m.name} · {m.region}</option>
              ))}
              {machineId && !machine && <option value={machineId}>Unknown machine</option>}
            </select>
          </label>
          {targetError ? <p className="error">{targetError}</p> : (
            <>
              {machineId ? <p>Renew <strong>{machine?.name}</strong>, preserving its machine ID and saved workloads.</p> : (
                <label>Machine name<input name="name" required maxLength={40} placeholder="gpu-worker" disabled={create.isPending} /></label>
              )}
              <p className="muted">Region: <strong>{settings.region}</strong>. The token fixes the machine's owner and region.</p>
              {me.data.auth_mode === "local" && (
                <label>Your password<input name="password" type="password" autoComplete="current-password" required disabled={create.isPending} /></label>
              )}
              <button type="submit" disabled={create.isPending}>{create.isPending ? "Creating…" : machineId ? "Create renewal token" : "Create enrollment token"}</button>
            </>
          )}
          {createError && <p className="error" role="alert">{createError}</p>}
        </form>
      )}

      <h2>Enrollment history</h2>
      <p className="muted">Tokens last 15 minutes. Used tokens can recover the same certificate with the original key until expiry. Revoking a token does not revoke an issued machine certificate.</p>
      {revoking && (
        <div className="notice" role="group" aria-label="Confirm token revocation">
          <p>Revoke the enrollment token for <strong>{revoking.name}</strong>? It will no longer enroll or recover a certificate.</p>
          <button className="danger" disabled={revoke.isPending} onClick={() => revoke.mutate(revoking.id)}>Confirm token revocation</button>{" "}
          <button disabled={revoke.isPending} onClick={() => { setRevokeId(null); revoke.reset(); }}>Cancel</button>
        </div>
      )}
      {revoke.isError && <p className="error" role="alert">{revoke.error.message}</p>}
      {settings.items.length === 0 ? <p className="muted">No enrollment tokens yet.</p> : (
        <div className="table-wrap">
          <table>
            <thead><tr><th>Machine</th><th>Region</th><th>Status</th><th>Expires</th><th>Actions</th></tr></thead>
            <tbody>{settings.items.map((e) => {
              const status = enrollmentStatus(e, now);
              return (
                <tr key={e.id} id={`enrollment-${e.id}`}>
                  <td title={e.machine_id}>{e.name}</td><td>{e.region}</td><td>{status}</td>
                  <td>{new Date(e.expires_at).toLocaleString()}</td>
                  <td className="actions">
                    {status !== "expired" && status !== "revoked" && (
                      <button className="danger" disabled={revoke.isPending} onClick={() => { setRevokeId(e.id); revoke.reset(); }}>Revoke token for {e.name}</button>
                    )}
                    {e.used_at && machines.data.items.some((m) => m.id === e.machine_id && m.agent_certificate) && (
                      <Link to={enrollmentPath(e.machine_id)}>Renew certificate</Link>
                    )}
                  </td>
                </tr>
              );
            })}</tbody>
          </table>
        </div>
      )}
    </section>
  );
}
