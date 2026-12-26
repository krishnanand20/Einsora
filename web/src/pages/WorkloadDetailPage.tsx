import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useEffect, useRef } from "react";
import { Link, useParams } from "react-router";

import { api } from "../api/client";
import { machineName } from "../machines";
import { mergeOutput, type OutputView, outputText } from "../output";
import {
  canMoveBack,
  canOpen,
  canSSH,
  classShown,
  describeChange,
  fallbackShown,
  isReplica,
  isSettling,
  maxReplicas,
  moveBackEffect,
  movingBackText,
  restartShown,
} from "../workloads";
import { EndpointKeys } from "./EndpointKeys";

/** How many pages of output one refresh reads at most; the next refresh reads on. */
const OUTPUT_ROUNDS = 20;
const OUTPUT_PAGE = 500;

/**
 * One workload: its complete timeline, its output, and a download of everything recorded about it
 * (ADR-0015, ADR-0024). Deleted workloads open too, so their history is never out of reach.
 */
export function WorkloadDetailPage() {
  const { id = "" } = useParams();
  const me = useQuery({ queryKey: ["me"], queryFn: api.me });
  const queryClient = useQueryClient();
  const workload = useQuery({
    queryKey: ["workload", id],
    queryFn: () => api.getWorkload(id, true),
    refetchInterval: (q) => (q.state.data && isSettling(q.state.data) ? 2000 : false),
  });
  const machines = useQuery({ queryKey: ["machines"], queryFn: api.listMachines });
  // An endpoint's other replicas (ADR-0038), from the list, refreshed while any is changing.
  const isEndpoint = workload.data?.kind === "endpoint" && !isReplica(workload.data);
  const replicas = useQuery({
    queryKey: ["workloads", false],
    queryFn: () => api.listWorkloads(false),
    enabled: isEndpoint,
    select: (list) => list.items.filter((r) => r.replica_of === id).sort((a, b) => (a.replica ?? 0) - (b.replica ?? 0)),
    refetchInterval: (q) => (q.state.data?.items.some((r) => r.replica_of === id && isSettling(r)) ? 2000 : false),
  });
  const scale = useMutation({
    mutationFn: (n: number) => api.scaleWorkload(id, n),
    onSettled: async () => {
      await queryClient.invalidateQueries({ queryKey: ["workloads"] });
      await queryClient.invalidateQueries({ queryKey: ["workload", id] });
    },
  });
  // Moving back from a fallback (ADR-0039): its user's choice for anything that would restart.
  const moveBack = useMutation({
    mutationFn: () => api.moveBackWorkload(id),
    onSettled: async () => {
      await queryClient.invalidateQueries({ queryKey: ["workloads"] });
      await queryClient.invalidateQueries({ queryKey: ["workload", id] });
      await queryClient.invalidateQueries({ queryKey: ["workload-events", id] });
    },
  });
  const events = useQuery({
    queryKey: ["workload-events", id],
    queryFn: () => api.workloadEvents(id),
    refetchInterval: workload.data && isSettling(workload.data) ? 2000 : false,
  });
  // Output reads on from where it got to, so each refresh fetches only what's new. It refreshes
  // while the workload runs, since that's when there's new output.
  const output = useQuery({
    queryKey: ["workload-output", id],
    queryFn: async (): Promise<OutputView> => {
      let view = queryClient.getQueryData<OutputView>(["workload-output", id]);
      let page = await api.workloadOutput(id, view?.next ?? 0);
      view = mergeOutput(view, page);
      for (let round = 1; round < OUTPUT_ROUNDS && page.items.length >= OUTPUT_PAGE; round++) {
        page = await api.workloadOutput(id, view.next);
        view = mergeOutput(view, page);
      }
      return view;
    },
    refetchInterval: workload.data && (workload.data.state === "running" || isSettling(workload.data)) ? 2000 : false,
  });
  // Keep the newest output in sight, unless the reader has scrolled up.
  const outputBox = useRef<HTMLPreElement>(null);
  const followOutput = useRef(true);
  const shownChunks = output.data?.chunks.length ?? 0;
  useEffect(() => {
    const box = outputBox.current;
    if (box && followOutput.current) box.scrollTop = box.scrollHeight;
  }, [shownChunks]);
  const download = useMutation({
    mutationFn: () => api.exportWorkload(id),
    onSuccess: ({ blob, filename }) => {
      const url = URL.createObjectURL(blob);
      const link = document.createElement("a");
      link.href = url;
      link.download = filename;
      link.click();
      URL.revokeObjectURL(url);
    },
  });

  // The tab opens on the click, so it isn't blocked as a popup, and is pointed at the one-time URL
  // once the API answers. It loses its link back here: the notebook can't steer the dashboard.
  const open = useMutation({
    mutationFn: async () => {
      const tab = window.open("about:blank", "_blank");
      try {
        const grant = await api.openWorkload(id);
        if (tab) {
          tab.opener = null;
          tab.location.href = grant.url;
        }
      } catch (err) {
        tab?.close();
        throw err;
      }
    },
  });
  const connection = useMutation({
    mutationFn: async () => ({ id, grant: await api.openWorkload(id) }),
  });

  if (workload.isPending) return <p>Loading…</p>;
  if (workload.isError) return <p className="error">{workload.error.message}</p>;
  const w = workload.data;
  const others = isEndpoint ? (replicas.data ?? []) : [];
  // An endpoint answers while any of its replicas runs on a machine.
  const serving = !isReplica(w) && [w, ...others].some((r) => r.state === "running" && !!r.machine_id);
  // A replica moves back through its endpoint (ADR-0039).
  const movable = !isReplica(w) && canMoveBack(w, others);

  function onScale(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    scale.mutate(Number(new FormData(e.currentTarget).get("replicas")));
  }

  return (
    <section>
      <p>
        <Link to="/">← Workloads</Link>
      </p>
      <div className="section-head">
        <h1>{w.name}</h1>
        <span className="actions">
          {canOpen(w) && (
            <button disabled={open.isPending} onClick={() => open.mutate()}>
              {open.isPending ? "Opening…" : "Open"}
            </button>
          )}
          {w.kind === "endpoint" && serving && (
            <button disabled={connection.isPending} onClick={() => connection.mutate()}>
              {connection.isPending ? "Loading…" : "API connection"}
            </button>
          )}
          {movable && (
            <button disabled={moveBack.isPending} onClick={() => moveBack.mutate()}>
              {moveBack.isPending ? "Moving back…" : `Move back to ${w.gpu_class}`}
            </button>
          )}
          <button disabled={download.isPending} onClick={() => download.mutate()}>
            {download.isPending ? "Preparing…" : "Download full log"}
          </button>
        </span>
      </div>
      {movable && <p className="muted">Move back: {moveBackEffect(w)}</p>}
      {w.restarting && <p>{movingBackText(w)}</p>}
      {restartShown(w) && <p>{restartShown(w)}</p>}
      {w.replaces && (
        <p>
          Moving back from a fallback: this replica is taking the place of{" "}
          <Link to={`/workloads/${w.replaces}`}>{w.replaces === w.replica_of ? "its endpoint" : "another replica"}</Link> on{" "}
          {w.gpu_class}, and isn&apos;t counted among the endpoint&apos;s replicas until that&apos;s done.
        </p>
      )}
      {moveBack.isError && <p className="error">{moveBack.error.message}</p>}
      {download.isError && <p className="error">{download.error.message}</p>}
      {open.isError && <p className="error">{open.error.message}</p>}
      {connection.isError && <p className="error">{connection.error.message}</p>}
      {connection.data?.id === id && w.kind === "endpoint" && serving && (
        <div>
          <p>OpenAI-compatible base URL: <code>{connection.data.grant.url}</code></p>
          <p>
            Send an endpoint key from <strong>API keys</strong> below (or an API token from{" "}
            <Link to="/tokens">API tokens</Link>) as <code>Authorization: Bearer &lt;key&gt;</code>. Use{" "}
            <code>/models</code> to see the model name.
          </p>
        </div>
      )}
      <p className="muted">
        {w.kind} · <span className={`state state-${w.state}`}>{w.state}</span> · {classShown(w)}
        {fallbackShown(w) && <> ({fallbackShown(w)})</>} · region {w.region}
        {w.machine_id && (
          <>
            {" "}
            · on <Link to="/machines">{machineName(machines.data?.items, w.machine_id) ?? "a machine"}</Link>
            {w.driver && <> with {w.driver}</>}
          </>
        )}{" "}
        · id {w.id}
      </p>
      {canSSH(w) && (
        <p>
          Log in from any computer that has Einsora and your SSH key: <code>einsora ssh {w.name}</code>. For{" "}
          <code>scp</code>, <code>rsync</code>, or an editor, add what <code>einsora ssh -config {w.name}</code> prints to{" "}
          <code>~/.ssh/config</code>, then use the host <code>{w.name}.einsora</code>.
        </p>
      )}
      {w.state === "deleted" && (
        <p className="muted">This workload is deleted. Its timeline and full log stay available here.</p>
      )}
      {isReplica(w) && w.replica_of && (
        <p>
          Replica {w.replica} of <Link to={`/workloads/${w.replica_of}`}>its endpoint</Link>: it&apos;s stopped, started,
          scaled, and deleted with the endpoint, and answers requests sent to the endpoint&apos;s API.
        </p>
      )}

      {isEndpoint && (
        <>
          <h2>Replicas</h2>
          <p className="muted">
            Copies of this endpoint, each on its own machine when there&apos;s room. Requests go to the least busy one on{" "}
            {w.gpu_class}, then to one on a fallback, and move to another if one can&apos;t answer. Each holds its own
            GPUs and counts against your limits.
          </p>
          {w.state !== "deleted" && w.state !== "deleting" && (
            <form className="form inline" onSubmit={onScale}>
              <label>
                Replicas
                <input
                  key={w.replicas ?? 1}
                  name="replicas"
                  type="number"
                  min={1}
                  max={maxReplicas}
                  defaultValue={w.replicas ?? 1}
                />
              </label>
              <button type="submit" disabled={scale.isPending}>
                {scale.isPending ? "Setting…" : "Set"}
              </button>
            </form>
          )}
          {scale.isError && <p className="error">{scale.error.message}</p>}
          {replicas.isError && <p className="error">{replicas.error.message}</p>}
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Replica</th>
                  <th>State</th>
                  <th>Runs on</th>
                </tr>
              </thead>
              <tbody>
                {[w, ...others].map((r) => (
                  <tr key={r.id}>
                    <td>{r.id === w.id ? "1 (this endpoint)" : <Link to={`/workloads/${r.id}`}>{r.replica}</Link>}</td>
                    <td>
                      <span className={`state state-${r.state}`}>{r.state}</span>
                    </td>
                    <td>
                      {classShown(r)}
                      {machineName(machines.data?.items, r.machine_id) && (
                        <span className="muted"> on {machineName(machines.data?.items, r.machine_id)}</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}

      {isEndpoint && w.state !== "deleted" && w.state !== "deleting" && me.data?.auth_mode === "local" && (
        <EndpointKeys workloadId={w.id} />
      )}

      <h2>Timeline</h2>
      <p className="muted">Every state change and note, when, and why. Nothing is filtered out.</p>
      {events.isError && <p className="error">{events.error.message}</p>}
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Time</th>
              <th>Change</th>
              <th>Reason</th>
            </tr>
          </thead>
          <tbody>
            {(events.data?.items ?? []).map((e) => (
              <tr key={e.id}>
                <td>{new Date(e.at).toLocaleString()}</td>
                <td>{describeChange(e)}</td>
                <td className="reason">{e.reason}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <h2>Output</h2>
      <p className="muted">
        What it printed (stdout and stderr), with anything that looks like a credential in a URL replaced by REDACTED.
        It's kept for a limited time (14 days by default); <strong>Download full log</strong> has all of it that's kept.
      </p>
      {output.isError && <p className="error">{output.error.message}</p>}
      {output.data?.notes.map((note) => (
        <p key={note} className="muted">
          {note}
        </p>
      ))}
      {output.data && output.data.hiddenChars > 0 && (
        <p className="muted">
          Showing the most recent output. Earlier output this page leaves out is in <strong>Download full log</strong>.
        </p>
      )}
      {output.data && (output.data.collected || output.data.chunks.length > 0) && (
        <pre
          className="output"
          ref={outputBox}
          onScroll={(e) => {
            const box = e.currentTarget;
            followOutput.current = box.scrollHeight - box.scrollTop - box.clientHeight < 24;
          }}
        >
          {output.data.chunks.length === 0
            ? "No output yet."
            : output.data.chunks.map((c) => (
                <span key={c.id} className={`output-${c.stream}`}>
                  {c.stream === "einsora" ? `[einsora] ${outputText(c.text)}` : outputText(c.text)}
                </span>
              ))}
        </pre>
      )}
    </section>
  );
}
