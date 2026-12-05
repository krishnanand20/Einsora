import { describe, expect, it } from "vitest";

import { parseRateLimit, rateLimitShown } from "./endpointKeys";

describe("endpoint key rate limits", () => {
  it("shows a limit, or none", () => {
    expect(rateLimitShown(0)).toBe("none");
    expect(rateLimitShown(60)).toBe("60 / min");
  });

  it("reads a typed limit", () => {
    expect(parseRateLimit("")).toBe(0);
    expect(parseRateLimit(" 0 ")).toBe(0);
    expect(parseRateLimit("600")).toBe(600);
    expect(parseRateLimit("100000")).toBe(100_000);
    for (const bad of ["-1", "1.5", "abc", "100001", "1e3"]) {
      expect(parseRateLimit(bad)).toHaveProperty("error");
    }
  });
});
