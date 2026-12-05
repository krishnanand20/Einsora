import { describe, expect, it } from "vitest";

import { hours, limitShown, parseLimit, period, totals } from "./usage";

describe("usage", () => {
  it("shows hours to two decimals", () => {
    expect(hours(5400)).toBe("1.50");
    expect(hours(0)).toBe("0.00");
    expect(hours(60)).toBe("0.02");
  });

  it("names periods in UTC, both days included", () => {
    const now = new Date("2026-03-01T10:00:00Z");
    expect(period("this-month", now)).toEqual({ from: "2026-03-01", to: "2026-03-01" });
    expect(period("last-month", now)).toEqual({ from: "2026-02-01", to: "2026-02-28" });
    expect(period("last-30-days", now)).toEqual({ from: "2026-01-31", to: "2026-03-01" });
    expect(period("last-month", new Date("2026-01-15T00:00:00Z"))).toEqual({ from: "2025-12-01", to: "2025-12-31" });
  });

  it("adds rows up", () => {
    expect(totals([])).toEqual({ seconds: 0, gpu_seconds: 0 });
    expect(
      totals([
        { seconds: 3600, gpu_seconds: 7200 },
        { seconds: 60, gpu_seconds: 60 },
      ]),
    ).toEqual({ seconds: 3660, gpu_seconds: 7260 });
  });
});

describe("limits", () => {
  it("reads and shows a limit, or none", () => {
    expect(limitShown(null)).toBe("none");
    expect(limitShown(undefined)).toBe("none");
    expect(limitShown(0)).toBe("0");
    expect(parseLimit(" 2 ")).toBe(2);
    expect(parseLimit("0")).toBe(0);
    expect(parseLimit("")).toBeNull();
    expect(parseLimit("None")).toBeNull();
    expect(parseLimit("-1")).toBeUndefined();
    expect(parseLimit("1.5")).toBeUndefined();
    expect(parseLimit("lots")).toBeUndefined();
  });
});
