import type { Accelerator, CatalogImage, GpuClass, Workload, WorkloadEvent, WorkloadState } from "./api/types";

export type Action = "stop" | "start" | "delete";

/**
 * Which buttons to show. Mirrors the checks in controlplane/internal/service/service.go: an
 * endpoint's stop and start apply to its replicas too (ADR-0038), so their states count, and stopping
 * one with replicas stops those still waiting as well.
 */
export function availableActions(state: WorkloadState, replicaStates: WorkloadState[] = []): Action[] {
  const all = [state, ...replicaStates];
  const stoppable: WorkloadState[] =
    replicaStates.length > 0 ? ["pending", "queued", "provisioning", "running"] : ["provisioning", "running"];
  const actions: Action[] = [];
  if (all.some((s) => stoppable.includes(s))) actions.push("stop");
  if (all.some((s) => s === "stopped" || s === "failed")) actions.push("start");
  if (state !== "deleting" && state !== "deleted") actions.push("delete");
  return actions;
}

/** The most replicas an endpoint runs. Mirrors domain.MaxReplicas. */
export const maxReplicas = 8;

/** Whether w is one of an endpoint's other replicas, managed only through the endpoint (ADR-0038). */
export function isReplica(w: Pick<Workload, "replica_of">): boolean {
  return !!w.replica_of;
}

/**
 * The list in the order shown: each endpoint followed by its replicas, by number. A replica whose
 * endpoint isn't listed stays where it was, so nothing is hidden.
 */
export function groupReplicas<T extends Pick<Workload, "id" | "replica_of" | "replica">>(items: T[]): T[] {
  const listed = new Set(items.map((w) => w.id));
  const byEndpoint = new Map<string, T[]>();
  for (const w of items) {
    if (w.replica_of && listed.has(w.replica_of)) {
      byEndpoint.set(w.replica_of, [...(byEndpoint.get(w.replica_of) ?? []), w]);
    }
  }
  const out: T[] = [];
  for (const w of items) {
    if (w.replica_of && listed.has(w.replica_of)) continue;
    out.push(w, ...(byEndpoint.get(w.id) ?? []).sort((a, b) => (a.replica ?? 0) - (b.replica ?? 0)));
  }
  return out;
}

/** The states of endpoint id's other replicas, from a list. */
export function replicaStates(items: Pick<Workload, "replica_of" | "state">[], id: string): WorkloadState[] {
  return items.filter((w) => w.replica_of === id).map((w) => w.state);
}

/** Whether the dashboard can open a workload in the browser: a running notebook on a machine (ADR-0017). */
export function canOpen(w: Pick<Workload, "kind" | "state" | "machine_id">): boolean {
  return w.kind === "notebook" && w.state === "running" && !!w.machine_id;
}

/** States where the controller is still working, so the list should poll. */
export function isSettling(state: WorkloadState): boolean {
  return ["pending", "queued", "provisioning", "stopping", "deleting"].includes(state);
}

/** How a timeline entry reads: a state change, or a note that leaves the state as it was. */
export function describeChange(e: WorkloadEvent): string {
  if (e.from === e.to) return `still ${e.to}`;
  return `${e.from ?? "∅"} → ${e.to}`;
}

/**
 * What a workload runs on (ADR-0010): the placed class, saying so when it differs from the class
 * requested (an opt-in fallback), or the requested class before it's admitted. Never hide a fallback.
 */
export function classShown(w: Pick<Workload, "gpu_class" | "gpu_count" | "placed_class">): string {
  const placed = w.placed_class ?? w.gpu_class;
  const shown = `${w.gpu_count} × ${placed}`;
  return placed === w.gpu_class ? shown : `${shown} (requested ${w.gpu_class})`;
}

/** The most fallbacks a launch may list. Mirrors domain.MaxFallbacks. */
export const maxFallbacks = 4;

/**
 * The classes a launch on chosen may fall back to (ADR-0037): the others it could launch on, and,
 * for an endpoint, only those whose server loads the same model format, since it has one model.
 */
export function fallbackClasses(launchable: GpuClass[], image: CatalogImage | undefined, chosen: GpuClass | undefined): GpuClass[] {
  if (!chosen) return [];
  const format = runtimeFor(image, chosen.accelerator)?.model_format;
  return launchable.filter(
    (g) => g.id !== chosen.id && (image?.kind !== "endpoint" || runtimeFor(image, g.accelerator)?.model_format === format),
  );
}

/** What a workload accepts if its class is busy, or "" if it waits for its class only. */
export function fallbackShown(w: Pick<Workload, "fallback" | "fallback_after">): string {
  if (!w.fallback?.length) return "";
  const after = w.fallback_after && w.fallback_after !== "0s" ? ` after ${w.fallback_after}` : " at once";
  return `if busy, ${w.fallback.join(", then ")}${after}`;
}

/** The runtime an image uses on an accelerator: the first that supports it. Mirrors catalog.Image.RuntimeFor. */
export function runtimeFor(image: CatalogImage | undefined, accelerator: Accelerator) {
  return image?.runtimes.find((r) => r.accelerators.includes(accelerator));
}

/** What the launch form asks for as an endpoint's model, by the format its server loads. */
export function modelField(format: string | undefined): { label: string; placeholder: string } {
  if (format === "gguf") {
    return {
      label: "Model (GGUF: name one quantization, or an S3 prefix holding one model)",
      placeholder: "hf://Qwen/Qwen3-0.6B-GGUF:Q8_0",
    };
  }
  return { label: "Model (safetensors)", placeholder: "hf://Qwen/Qwen2.5-0.5B-Instruct" };
}

/**
 * The classes a launch can use: offered in the region, able to host VMs if it's a VM, and with a
 * runtime for the image. The API checks the same; this only keeps impossible choices off the form.
 */
export function launchableClasses(
  classes: GpuClass[],
  image: CatalogImage | undefined,
  region: string,
): GpuClass[] {
  return classes.filter(
    (g) =>
      g.regions.includes(region) &&
      (image?.kind !== "vm" || g.supports_vm) &&
      runtimeFor(image, g.accelerator) !== undefined,
  );
}
