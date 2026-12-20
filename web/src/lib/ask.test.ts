import { describe, expect, it } from "vitest";
import { askStopNote, toolInputSummary } from "./ask";

describe("toolInputSummary", () => {
  it("renders inputs compactly and skips empty values", () => {
    expect(
      toolInputSummary({
        service: "pay",
        from: "now-2h",
        errors_only: true,
        query: "",
        slowest: false,
        limit: 5,
      }),
    ).toBe("service=pay from=now-2h errors_only=true limit=5");
    expect(toolInputSummary(null)).toBe("");
    expect(toolInputSummary([1, 2])).toBe("");
    expect(toolInputSummary({ q: "x".repeat(300) }, 20)).toHaveLength(20);
  });
});

describe("askStopNote", () => {
  it("explains early stops", () => {
    expect(askStopNote({})).toBeNull();
    expect(askStopNote({ stopped: "max_steps" })).toMatch(/ask_max_steps/);
    expect(askStopNote({ stopped: "token_budget" })).toMatch(/ask_token_budget/);
  });
});
