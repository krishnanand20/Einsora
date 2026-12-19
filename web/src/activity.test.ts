import { describe, expect, it } from "vitest";

import { actionLabel, resultShown } from "./activity";

describe("activity", () => {
  it("labels known actions and keeps unknown ones as they are", () => {
    expect(actionLabel("workload.create")).toBe("Launched a workload");
    expect(actionLabel("workload.scale")).toBe("Scaled an endpoint's replicas");
    expect(actionLabel("workload.move_back")).toBe("Moved a workload back from a fallback");
    expect(actionLabel("api POST /v1/something")).toBe("api POST /v1/something");
  });

  it("says whether it was done or refused, and why", () => {
    expect(resultShown({ status: 201 })).toBe("done (201)");
    expect(resultShown({ status: 404, error: "not_found" })).toBe("refused: not_found (404)");
  });
});
