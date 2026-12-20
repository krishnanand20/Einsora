import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { useNavigate } from "react-router";

import { api } from "../api/client";
import type { CreateWorkload, GpuClass, WorkloadKind } from "../api/types";
import { classesByMachines, fallbackClasses, launchableClasses, maxFallbacks, maxReplicas, modelField, runtimeFor } from "../workloads";

const kinds: { value: WorkloadKind; label: string }[] = [
  { value: "endpoint", label: "Model endpoint" },
  { value: "notebook", label: "Notebook" },
  { value: "vm", label: "GPU VM" },
];

function classOption(g: GpuClass) {
  return (
    <option key={g.id} value={g.id}>
      {g.display_name}
    </option>
  );
}

export function LaunchPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const catalog = useQuery({ queryKey: ["catalog"], queryFn: api.catalog });
  // Only to list the classes your machines have first; the form works without it.
  const machines = useQuery({ queryKey: ["machines"], queryFn: api.listMachines });
  const [kind, setKind] = useState<WorkloadKind>("endpoint");
  const [imageId, setImageId] = useState("");
  const [region, setRegion] = useState("");
  const [classId, setClassId] = useState("");
  // Fallbacks (ADR-0037), in the order ticked, and how long to wait for the class first.
  const [fallback, setFallback] = useState<string[]>([]);
  const [fallbackAfter, setFallbackAfter] = useState("");
  const create = useMutation({
    mutationFn: api.createWorkload,
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ["workloads"] });
      navigate("/");
    },
  });

  if (catalog.isPending) return <p>Loading…</p>;
  if (catalog.isError) return <p className="error">{catalog.error.message}</p>;

  const { regions } = catalog.data;
  const images = catalog.data.images.filter((i) => i.kind === kind);
  const image = images.find((i) => i.id === imageId) ?? images[0];
  const regionId = region || regions[0]?.id || "";
  const { yours, others } = classesByMachines(launchableClasses(catalog.data.gpu_classes, image, regionId), machines.data?.items);
  const gpus = [...yours, ...others];
  const gpu = gpus.find((g) => g.id === classId) ?? gpus[0];
  const runtime = gpu && kind === "endpoint" ? runtimeFor(image, gpu.accelerator) : undefined;
  const server = runtime?.server;
  const model = modelField(runtime?.model_format);
  const candidates = fallbackClasses(gpus, image, gpu);
  const chosen = fallback.filter((id) => candidates.some((g) => g.id === id));
  const cpuChosen = chosen.some((id) => candidates.find((g) => g.id === id)?.accelerator === "cpu");

  function onSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    const input: CreateWorkload = {
      name: String(f.get("name")),
      kind,
      image_id: image?.id ?? "",
      gpu_class: gpu?.id ?? "",
      gpu_count: Number(f.get("gpu_count")),
      region: regionId,
    };
    if (kind === "vm") input.ssh_public_key = String(f.get("ssh_public_key")).trim();
    if (kind === "endpoint") {
      input.model_uri = String(f.get("model_uri")).trim();
      const replicas = Number(f.get("replicas"));
      if (replicas > 1) input.replicas = replicas;
    }
    if (chosen.length > 0) {
      input.fallback = chosen;
      if (fallbackAfter) input.fallback_after = fallbackAfter;
    }
    create.mutate(input);
  }

  return (
    <section>
      <h1>Launch</h1>
      <form className="form" onSubmit={onSubmit}>
        <label>
          Type
          <select
            value={kind}
            onChange={(e) => {
              setKind(e.target.value as WorkloadKind);
              setImageId("");
              setClassId("");
            }}
          >
            {kinds.map((k) => (
              <option key={k.value} value={k.value}>
                {k.label}
              </option>
            ))}
          </select>
        </label>
        <label>
          Name
          <input name="name" required pattern="[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?" placeholder="my-llm" />
        </label>
        {regions.length > 1 && (
          <label>
            Region
            <select value={regionId} onChange={(e) => setRegion(e.target.value)}>
              {regions.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.display_name} ({r.id})
                </option>
              ))}
            </select>
          </label>
        )}
        <label>
          Image
          <select value={image?.id ?? ""} onChange={(e) => setImageId(e.target.value)}>
            {images.map((i) => (
              <option key={i.id} value={i.id} title={i.description}>
                {i.display_name}
              </option>
            ))}
          </select>
        </label>
        <div className="row">
          <label>
            Runs on
            <select value={gpu?.id ?? ""} onChange={(e) => setClassId(e.target.value)}>
              {yours.length === 0 ? (
                gpus.map(classOption)
              ) : (
                <>
                  <optgroup label="On your machines">{yours.map(classOption)}</optgroup>
                  {others.length > 0 && <optgroup label="Other classes">{others.map(classOption)}</optgroup>}
                </>
              )}
            </select>
          </label>
          <label>
            Count
            <input name="gpu_count" type="number" min={1} max={8} defaultValue={1} />
          </label>
        </div>
        {gpus.length === 0 && <p className="muted">Nothing in this region can run this image.</p>}
        {server && <p className="muted">Served by {server} on this hardware.</p>}
        {gpu && candidates.length > 0 && (
          <fieldset className="fallbacks">
            <legend>If it&apos;s busy</legend>
            <p className="muted">
              Other classes it may run on instead, tried in the order you tick them. With none ticked, it waits for{" "}
              {gpu.display_name}. Its timeline and usage always say what it ran on.
            </p>
            {candidates.map((g) => {
              const n = chosen.indexOf(g.id);
              return (
                <label key={g.id} className="check">
                  <input
                    type="checkbox"
                    checked={n >= 0}
                    disabled={n < 0 && chosen.length >= maxFallbacks}
                    onChange={() => setFallback(n >= 0 ? chosen.filter((id) => id !== g.id) : [...chosen, g.id])}
                  />
                  {g.display_name}
                  {n >= 0 && <span className="muted"> (#{n + 1})</span>}
                </label>
              );
            })}
            <label>
              Use them
              <select value={fallbackAfter} disabled={chosen.length === 0} onChange={(e) => setFallbackAfter(e.target.value)}>
                <option value="">at once</option>
                <option value="5m">after waiting 5 minutes</option>
                <option value="15m">after waiting 15 minutes</option>
                <option value="1h">after waiting an hour</option>
                <option value="6h">after waiting 6 hours</option>
              </select>
            </label>
            {cpuChosen && <p className="muted">CPU classes are much slower than GPUs: fine for small models and light notebooks.</p>}
          </fieldset>
        )}
        {kind === "vm" && (
          <label>
            SSH public key
            <textarea name="ssh_public_key" required rows={3} placeholder="ssh-ed25519 AAAA… you@laptop" />
          </label>
        )}
        {kind === "endpoint" && (
          <label>
            {model.label}
            <input name="model_uri" required placeholder={model.placeholder} />
          </label>
        )}
        {kind === "endpoint" && (
          <label>
            Replicas
            <input name="replicas" type="number" min={1} max={maxReplicas} defaultValue={1} />
            <span className="muted">
              Copies of the endpoint, each with its own {gpu?.display_name ?? "GPUs"}, on different machines when there&apos;s
              room. If one can&apos;t answer, requests go to another. All of them must fit your limits.
            </span>
          </label>
        )}
        {create.isError && <p className="error">{create.error.message}</p>}
        <button type="submit" disabled={create.isPending || !gpu}>
          {create.isPending ? "Launching…" : "Launch"}
        </button>
      </form>
    </section>
  );
}
