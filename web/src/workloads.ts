import type { Accelerator, CatalogImage, GpuClass, Machine, Workload, WorkloadEvent, WorkloadState } from "./api/types";

export type Action = "stop" | "start" | "delete";

type Actionable = Pick<Workload, "state" | "restarting" | "replaces" | "restart_at">;

/**
 * Which buttons to show. Mirrors the checks in controlplane/internal/service/service.go: an
 * endpoint's stop and start apply to its replicas too (ADR-0038), so their states count, and stopping
 * one with replicas stops those still waiting as well. Stopping also ends a move back not yet begun
 * (ADR-0039) and calls off a restart on its own (ADR-0040).
 */
export function availableActions(w: Actionable, replicas: Actionable[] = []): Action[] {
  const all = [w, ...replicas];
  const stoppable: WorkloadState[] =
    replicas.length > 0 ? ["pending", "queued", "provisioning", "running"] : ["provisioning", "running"];
  const ends = (r: Actionable) =>
    (!!r.restarting && r.state === "stopping") || (!!r.replaces && r.state !== "deleting") || !!r.restart_at;
  const actions: Action[] = [];
  if (all.some((r) => stoppable.includes(r.state) || ends(r))) actions.push("stop");
  if (all.some((r) => r.state === "stopped" || r.state === "failed")) actions.push("start");
  if (w.state !== "deleting" && w.state !== "deleted") actions.push("delete");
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

/** An endpoint's other replicas among items, whose states count for its buttons (ADR-0038). */
export function replicasOf<T extends Pick<Workload, "replica_of" | "state">>(items: T[], id: string): T[] {
  return items.filter((w) => w.replica_of === id);
}

type Placed = Pick<Workload, "state" | "gpu_class" | "placed_class" | "restarting">;

function onFallback(w: Placed): boolean {
  return (w.state === "provisioning" || w.state === "running") && !!w.placed_class && w.placed_class !== w.gpu_class && !w.restarting;
}

/**
 * Whether w, or one of an endpoint's replicas, runs on a fallback and can be moved back to the class
 * it asked for (ADR-0039). Mirrors the checks in controlplane/internal/service/moveback.go.
 */
export function canMoveBack(w: Placed, replicas: Placed[] = []): boolean {
  return onFallback(w) || replicas.some(onFallback);
}

/** What moving back does, said before it's done: it restarts, so nothing is lost by surprise. */
export function moveBackEffect(w: Pick<Workload, "kind" | "gpu_class">): string {
  if (w.kind === "endpoint") {
    return `Its replicas on a fallback stop, then start again on ${w.gpu_class}. It's unavailable while they start unless another replica runs on ${w.gpu_class}. It moves back by itself when it can do so without a pause.`;
  }
  return `It stops, then starts again on ${w.gpu_class} if that has room, losing what's in memory; its disk is kept. It isn't moved by itself for that reason.`;
}

/**
 * What a workload moving back by starting again is doing: it's moving back until it runs again, on the
 * class it asked for if that has room (ADR-0039).
 */
export function movingBackText(w: Pick<Workload, "state" | "gpu_class">): string {
  const doing = w.state === "stopping" ? "it stops where it runs, then starts again" : "it's starting again";
  return `Moving back to ${w.gpu_class}: ${doing}, on ${w.gpu_class} if that has room.`;
}

/** Whether w is moving back from a fallback: restarting to, or a replica taking another's place (ADR-0039). */
export function movingBack(w: Pick<Workload, "restarting" | "replaces">): boolean {
  return !!w.restarting || !!w.replaces;
}

/** Whether the dashboard can open a workload in the browser: a running notebook on a machine (ADR-0017). */
export function canOpen(w: Pick<Workload, "kind" | "state" | "machine_id">): boolean {
  return w.kind === "notebook" && w.state === "running" && !!w.machine_id;
}

/** Whether `einsora ssh` can log in to a workload: a running VM on a machine (ADR-0046). */
export function canSSH(w: Pick<Workload, "kind" | "state" | "machine_id">): boolean {
  return w.kind === "vm" && w.state === "running" && !!w.machine_id;
}

/** States where the controller is still working, so the list should poll. */
export function isSettling(w: Pick<Workload, "state" | "restart_at">): boolean {
  return ["pending", "queued", "provisioning", "stopping", "deleting"].includes(w.state) || !!w.restart_at;
}

/**
 * What a replica's restarts on its own (ADR-0040) come to: when a failed one starts again, or how
 * many times in a row it has. `when` formats the time.
 */
export function restartShown(
  w: Pick<Workload, "restarts" | "restart_at">,
  when: (at: string) => string = (at) => new Date(at).toLocaleString(),
): string | null {
  const n = w.restarts ?? 0;
  if (w.restart_at) return `Restarts on its own at ${when(w.restart_at)} (restart ${n} in a row).`;
  if (n > 0) return `Restarted on its own ${n} ${n === 1 ? "time" : "times"} in a row.`;
  return null;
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
/**
 * Splits classes into those your machines' GPUs run as (ADR-0044), first, and the rest, each in
 * catalog order. Without machines that have GPUs (a Datacenter, or none joined yet), all are others.
 */
export function classesByMachines(
  classes: GpuClass[],
  machines: Pick<Machine, "accelerators">[] | undefined,
): { yours: GpuClass[]; others: GpuClass[] } {
  const ids = new Set((machines ?? []).flatMap((m) => m.accelerators.flatMap((a) => (a.gpu_class ? [a.gpu_class] : []))));
  return { yours: classes.filter((g) => ids.has(g.id)), others: classes.filter((g) => !ids.has(g.id)) };
}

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
