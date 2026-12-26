import { describe, expect, it } from "vitest";

import { filenameFromDisposition, safeNext, toApiError, workloadPath } from "./api/client";
import type { CatalogImage, GpuClass, WorkloadState } from "./api/types";
import {
  availableActions,
  canMoveBack,
  canOpen,
  canSSH,
  classShown,
  describeChange,
  fallbackClasses,
  fallbackShown,
  groupReplicas,
  isReplica,
  isSettling,
  restartShown,
  classesByMachines,
  launchableClasses,
  modelField,
  moveBackEffect,
  movingBack,
  movingBackText,
  replicasOf,
  runtimeFor,
} from "./workloads";

describe("availableActions", () => {
  const s = (state: WorkloadState) => ({ state });
  it("matches the control plane's lifecycle rules", () => {
    expect(availableActions(s("running"))).toEqual(["stop", "delete"]);
    expect(availableActions(s("stopped"))).toEqual(["start", "delete"]);
    expect(availableActions(s("failed"))).toEqual(["start", "delete"]);
    expect(availableActions(s("pending"))).toEqual(["delete"]);
    expect(availableActions(s("deleting"))).toEqual([]);
  });

  it("counts an endpoint's replicas, which stop and start with it (ADR-0038)", () => {
    // Its own is still waiting, a replica runs: stopping stops both.
    expect(availableActions(s("pending"), [s("running")])).toEqual(["stop", "delete"]);
    // All waiting: stopping keeps any of them from being placed later.
    expect(availableActions(s("pending"), [s("queued")])).toEqual(["stop", "delete"]);
    expect(availableActions(s("stopped"), [s("stopped")])).toEqual(["start", "delete"]);
    // Its own failed while a replica runs: both apply.
    expect(availableActions(s("failed"), [s("running")])).toEqual(["stop", "start", "delete"]);
    expect(availableActions(s("deleting"), [s("running")])).toEqual(["stop"]);
  });

  it("offers stop to call off a restart: one to move back (ADR-0039), or on its own (ADR-0040)", () => {
    expect(availableActions({ state: "stopping", restarting: true })).toEqual(["stop", "delete"]);
    expect(availableActions({ state: "stopping" })).toEqual(["delete"]);
    expect(availableActions({ state: "failed", restart_at: "2026-03-01T10:00:20Z" })).toEqual(["stop", "start", "delete"]);
    expect(availableActions(s("stopped"), [{ state: "failed", restart_at: "2026-03-01T10:00:20Z" }])).toEqual([
      "stop",
      "start",
      "delete",
    ]);
  });
});

describe("replicas", () => {
  const ep = { id: "e", state: "running" as const };
  const r3 = { id: "r3", replica_of: "e", replica: 3, state: "failed" as const };
  const r2 = { id: "r2", replica_of: "e", replica: 2, state: "running" as const };
  const nb = { id: "n", state: "running" as const };
  const orphan = { id: "o", replica_of: "gone", replica: 2, state: "deleting" as const };

  it("lists each endpoint's replicas under it, by number, and hides none", () => {
    expect(groupReplicas([r3, nb, r2, ep, orphan]).map((w) => w.id)).toEqual(["n", "e", "r2", "r3", "o"]);
  });

  it("tells replicas apart and collects their states", () => {
    expect(isReplica(r2)).toBe(true);
    expect(isReplica({ replica_of: undefined })).toBe(false);
    expect(replicasOf([ep, r2, r3, nb], "e").map((r) => r.state)).toEqual(["running", "failed"]);
  });
});

describe("isSettling", () => {
  it("polls only while the controller is working", () => {
    expect(isSettling({ state: "provisioning" })).toBe(true);
    expect(isSettling({ state: "running" })).toBe(false);
    expect(isSettling({ state: "failed" })).toBe(false);
  });

  it("polls while a failed replica waits to restart on its own", () => {
    expect(isSettling({ state: "failed", restart_at: "2026-03-01T10:00:20Z" })).toBe(true);
  });
});

describe("restartShown", () => {
  const when = (at: string) => at;
  it("says when a failed replica restarts on its own", () => {
    expect(restartShown({ restarts: 2, restart_at: "2026-03-01T10:00:20Z" }, when)).toBe(
      "Restarts on its own at 2026-03-01T10:00:20Z (restart 2 in a row).",
    );
  });
  it("says how many times in a row it has", () => {
    expect(restartShown({ restarts: 1 }, when)).toBe("Restarted on its own 1 time in a row.");
    expect(restartShown({ restarts: 5 }, when)).toBe("Restarted on its own 5 times in a row.");
    expect(restartShown({}, when)).toBeNull();
  });
});

describe("canOpen", () => {
  it("opens only running notebooks that are on a machine", () => {
    const m = "6f1c2d3e-0000-4000-8000-000000000001";
    expect(canOpen({ kind: "notebook", state: "running", machine_id: m })).toBe(true);
    expect(canOpen({ kind: "notebook", state: "provisioning", machine_id: m })).toBe(false);
    expect(canOpen({ kind: "notebook", state: "running" })).toBe(false);
    expect(canOpen({ kind: "endpoint", state: "running", machine_id: m })).toBe(false);
    expect(canOpen({ kind: "vm", state: "running", machine_id: m })).toBe(false);
  });
});

describe("canSSH", () => {
  it("is for running VMs that are on a machine", () => {
    const m = "6f1c2d3e-0000-4000-8000-000000000001";
    expect(canSSH({ kind: "vm", state: "running", machine_id: m })).toBe(true);
    expect(canSSH({ kind: "vm", state: "stopped", machine_id: m })).toBe(false);
    expect(canSSH({ kind: "vm", state: "running" })).toBe(false);
    expect(canSSH({ kind: "notebook", state: "running", machine_id: m })).toBe(false);
  });
});

describe("toApiError", () => {
  it("reads the API error envelope", () => {
    const err = toApiError(409, { error: { code: "quota_exceeded", message: "l40s quota" } });
    expect(err.code).toBe("quota_exceeded");
    expect(err.message).toBe("l40s quota");
  });

  it("falls back for non-API responses", () => {
    expect(toApiError(502, undefined).message).toContain("502");
  });

  it("shows the request ID so users can find the exact log lines", () => {
    const err = toApiError(500, { error: { code: "internal", message: "internal error", request_id: "abc-123" } });
    expect(err.requestId).toBe("abc-123");
    expect(err.message).toContain("request ID abc-123");
    expect(toApiError(502, undefined, "from-header").requestId).toBe("from-header");
  });
});

describe("filenameFromDisposition", () => {
  it("uses the server's file name", () => {
    expect(filenameFromDisposition("attachment; filename=einsora-llm-1.json", "x.json")).toBe("einsora-llm-1.json");
    expect(filenameFromDisposition('attachment; filename="a b.json"', "x.json")).toBe("a b.json");
  });

  it("never lets the server choose a directory", () => {
    expect(filenameFromDisposition('attachment; filename="../../etc/evil.json"', "x.json")).toBe("evil.json");
  });

  it("falls back when there's no header", () => {
    expect(filenameFromDisposition(null, "fallback.json")).toBe("fallback.json");
  });
});

describe("workloadPath", () => {
  it("encodes the ID so it can't reach another API path", () => {
    expect(workloadPath("abc", "/events")).toBe("/v1/workloads/abc/events");
    expect(workloadPath("../../v1/catalog?", "/export")).toBe("/v1/workloads/..%2F..%2Fv1%2Fcatalog%3F/export");
  });
});

describe("describeChange", () => {
  it("shows state changes and notes", () => {
    expect(describeChange({ id: 1, to: "pending", reason: "created", at: "" })).toBe("∅ → pending");
    expect(describeChange({ id: 2, from: "pending", to: "queued", reason: "waiting", at: "" })).toBe("pending → queued");
    expect(describeChange({ id: 3, from: "pending", to: "pending", reason: "retrying", at: "" })).toBe("still pending");
  });
});

describe("filenameFromDisposition with bad encoding", () => {
  it("falls back instead of throwing", () => {
    expect(filenameFromDisposition("attachment; filename*=UTF-8''%E0%A4%A", "x.json")).toBe("x.json");
  });
});

describe("classShown", () => {
  it("shows what actually runs, and never hides a fallback", () => {
    expect(classShown({ gpu_class: "l40s-48gb", gpu_count: 2 })).toBe("2 × l40s-48gb");
    expect(classShown({ gpu_class: "l40s-48gb", gpu_count: 2, placed_class: "l40s-48gb" })).toBe("2 × l40s-48gb");
    expect(classShown({ gpu_class: "l40s-48gb", gpu_count: 1, placed_class: "cpu-16c-64g" })).toBe(
      "1 × cpu-16c-64g (requested l40s-48gb)",
    );
  });
});

describe("launchableClasses", () => {
  const cls = (id: string, accelerator: GpuClass["accelerator"], regions: string[], supports_vm = false): GpuClass => ({
    id,
    display_name: id,
    accelerator,
    vram_gb: 1,
    supports_vm,
    regions,
  });
  const classes = [cls("l40s", "nvidia", ["local"], true), cls("mac", "apple", ["local"]), cls("fra", "nvidia", ["eu-fra-1"])];
  const endpoint: CatalogImage = {
    id: "ep",
    display_name: "ep",
    kind: "endpoint",
    description: "",
    runtimes: [
      { accelerators: ["nvidia"], server: "vllm" },
      { accelerators: ["apple"], server: "mlx" },
    ],
  };
  const vm: CatalogImage = { ...endpoint, kind: "vm", runtimes: [{ accelerators: ["nvidia"] }] };

  it("lists the classes your machines have first (ADR-0044)", () => {
    const mac = { accelerators: [{ kind: "apple" as const, model: "Apple M3 Pro", count: 1, memory_mib: 36864, gpu_class: "mac" }] };
    const tiny = { accelerators: [{ kind: "nvidia" as const, model: "NVIDIA GeForce GT 1030", count: 1, memory_mib: 2048 }] };
    const ids = (s: { yours: GpuClass[]; others: GpuClass[] }) => [s.yours.map((g) => g.id), s.others.map((g) => g.id)];
    expect(ids(classesByMachines(classes, [mac, tiny]))).toEqual([["mac"], ["l40s", "fra"]]);
    expect(ids(classesByMachines(classes, [tiny]))).toEqual([[], ["l40s", "mac", "fra"]]);
    expect(ids(classesByMachines(classes, undefined))).toEqual([[], ["l40s", "mac", "fra"]]);
  });

  it("offers only what can run the image in the region", () => {
    expect(launchableClasses(classes, endpoint, "local").map((g) => g.id)).toEqual(["l40s", "mac"]);
    expect(launchableClasses(classes, endpoint, "eu-fra-1").map((g) => g.id)).toEqual(["fra"]);
    expect(launchableClasses(classes, vm, "local").map((g) => g.id)).toEqual(["l40s"]);
  });

  it("names the server for each accelerator", () => {
    expect(runtimeFor(endpoint, "apple")?.server).toBe("mlx");
    expect(runtimeFor(endpoint, "cpu")).toBeUndefined();
  });

  it("asks for a model in the format the server loads", () => {
    expect(modelField("gguf").placeholder).toMatch(/^hf:\/\/[^:]+:Q8_0$/);
    expect(modelField("gguf").label).toContain("quantization");
    expect(modelField("safetensors").label).toBe("Model (safetensors)");
    expect(modelField(undefined).label).toBe("Model (safetensors)");
  });
});

describe("fallbacks", () => {
  const cls = (id: string, accelerator: GpuClass["accelerator"]): GpuClass => ({
    id,
    display_name: id,
    accelerator,
    vram_gb: 1,
    supports_vm: false,
    regions: ["local"],
  });
  const [nvidia, apple, cpu] = [cls("l40s", "nvidia"), cls("mac", "apple"), cls("cpu", "cpu")];
  const image = (kind: CatalogImage["kind"]): CatalogImage => ({
    id: "img",
    display_name: "img",
    kind,
    description: "",
    runtimes: [
      { accelerators: ["nvidia"], server: "vllm", model_format: "safetensors" },
      { accelerators: ["apple"], server: "mlx", model_format: "safetensors" },
      { accelerators: ["cpu"], server: "llama.cpp", model_format: "gguf" },
    ],
  });

  it("offers the other classes, and for an endpoint only those that load its model's format", () => {
    expect(fallbackClasses([nvidia, apple, cpu], image("notebook"), nvidia).map((g) => g.id)).toEqual(["mac", "cpu"]);
    expect(fallbackClasses([nvidia, apple, cpu], image("endpoint"), nvidia).map((g) => g.id)).toEqual(["mac"]);
    expect(fallbackClasses([nvidia], image("notebook"), undefined)).toEqual([]);
  });

  it("says what a workload accepts, in order", () => {
    expect(fallbackShown({})).toBe("");
    expect(fallbackShown({ fallback: ["a100", "cpu"], fallback_after: "10m0s" })).toBe("if busy, a100, then cpu after 10m0s");
    expect(fallbackShown({ fallback: ["a100"], fallback_after: "0s" })).toBe("if busy, a100 at once");
  });
});

describe("safeNext", () => {
  it("returns only paths inside the dashboard", () => {
    expect(safeNext("/workloads/abc?x=1")).toBe("/workloads/abc?x=1");
    expect(safeNext(null)).toBe("/");
    expect(safeNext("https://evil.example")).toBe("/");
    expect(safeNext("//evil.example")).toBe("/");
    expect(safeNext("/\\evil.example")).toBe("/");
  });
});

describe("moving back from a fallback", () => {
  const on = (state: "running" | "provisioning" | "pending" | "stopping", placed?: string, restarting = false) => ({
    state,
    gpu_class: "l40s-48gb",
    placed_class: placed,
    restarting,
  });
  it("is offered for what runs on a fallback, and not while it already moves", () => {
    expect(canMoveBack(on("running", "a100-80gb"))).toBe(true);
    expect(canMoveBack(on("provisioning", "cpu-4c-16g"))).toBe(true);
    expect(canMoveBack(on("running", "l40s-48gb"))).toBe(false);
    expect(canMoveBack(on("pending"))).toBe(false);
    expect(canMoveBack(on("stopping", "a100-80gb", true))).toBe(false);
    expect(canMoveBack(on("running", "a100-80gb", true))).toBe(false);
  });
  it("is offered on an endpoint when any of its replicas runs on a fallback", () => {
    expect(canMoveBack(on("running", "l40s-48gb"), [on("running", "l40s-48gb"), on("running", "a100-80gb")])).toBe(true);
    expect(canMoveBack(on("running", "l40s-48gb"), [on("running", "l40s-48gb")])).toBe(false);
  });
  it("says what it does before it's done", () => {
    expect(moveBackEffect({ kind: "notebook", gpu_class: "l40s-48gb" })).toContain("losing what's in memory");
    expect(moveBackEffect({ kind: "endpoint", gpu_class: "l40s-48gb" })).toContain("unavailable while they start");
  });
  it("says what a workload moving back is doing, until it runs again", () => {
    expect(movingBackText({ state: "stopping", gpu_class: "l40s-48gb" })).toBe(
      "Moving back to l40s-48gb: it stops where it runs, then starts again, on l40s-48gb if that has room.",
    );
    for (const state of ["pending", "queued", "provisioning"] as const) {
      expect(movingBackText({ state, gpu_class: "l40s-48gb" })).toBe(
        "Moving back to l40s-48gb: it's starting again, on l40s-48gb if that has room.",
      );
    }
  });

  it("marks what's moving back", () => {
    expect(movingBack({ restarting: true })).toBe(true);
    expect(movingBack({ replaces: "r" })).toBe(true);
    expect(movingBack({})).toBe(false);
  });
});
