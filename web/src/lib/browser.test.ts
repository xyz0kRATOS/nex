import { describe, expect, it } from "vitest";
import { fmtVital, rate, ratingClass, shares, snippet } from "./browser";

describe("web vitals ratings", () => {
  it("uses Google's thresholds", () => {
    expect(rate("lcp", 2500)).toBe("good");
    expect(rate("lcp", 2501)).toBe("needs-improvement");
    expect(rate("lcp", 4001)).toBe("poor");
    expect(rate("inp", 200)).toBe("good");
    expect(rate("inp", 600)).toBe("poor");
    expect(rate("cls", 0.1)).toBe("good");
    expect(rate("cls", 0.2)).toBe("needs-improvement");
    expect(rate("cls", 0.3)).toBe("poor");
    expect(rate("ttfb", 900)).toBe("needs-improvement");
    expect(ratingClass("good")).toBe("ok");
    expect(ratingClass("needs-improvement")).toBe("warn");
    expect(ratingClass("poor")).toBe("err");
  });
  it("formats values", () => {
    expect(fmtVital("lcp", 2412.4)).toBe("2.41 s");
    expect(fmtVital("inp", 96.6)).toBe("97 ms");
    expect(fmtVital("cls", 0.123)).toBe("0.12");
    expect(fmtVital("cls", 0.004)).toBe("0.004");
  });
});

describe("setup snippet", () => {
  it("points at the hashed script", () => {
    expect(snippet("https://nex.example.com/", "/rum/nex-rum.0123456789.js", "nexb_x")).toBe(
      '<script src="https://nex.example.com/rum/nex-rum.0123456789.js" data-key="nexb_x" async></script>',
    );
    expect(snippet("http://localhost:8080", "")).toContain("/rum/nex-rum.js");
  });
});

describe("breakdown shares", () => {
  it("folds the tail into Other", () => {
    const s = shares(
      [
        { name: "Chrome", count: 6 },
        { name: "Safari", count: 2 },
        { name: "Other", count: 1 },
        { name: "IE", count: 1 },
      ],
      3,
    );
    expect(s.map((x) => [x.name, x.count])).toEqual([
      ["Chrome", 6],
      ["Safari", 2],
      ["Other", 2],
    ]);
    expect(s[0]?.share).toBeCloseTo(0.6);
    expect(shares([])).toEqual([]);
    expect(
      shares(
        [
          { name: "a", count: 1 },
          { name: "b", count: 1 },
        ],
        1,
      ).map((x) => x.name),
    ).toEqual(["a", "Other"]);
  });
});
