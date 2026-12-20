import { describe, expect, it } from "vitest";
import { errClass, fmtBytes, fmtMs, fmtNum, fmtPct, fmtPctAuto, fmtRate, fmtUnit } from "./format";
import { apiRange, durationMs, parseRange, resolveRange, stepFor } from "./time";
import { alignSeries } from "../components/chartData";
import { safeRedirect, ssoLoginHref } from "./redirect";

describe("format", () => {
  it("formats latencies", () => {
    expect(fmtMs(0.25)).toBe("250µs");
    expect(fmtMs(4.25)).toBe("4.3ms");
    expect(fmtMs(812)).toBe("812ms");
    expect(fmtMs(1500)).toBe("1.50s");
    expect(fmtMs(undefined)).toBe("–");
  });
  it("formats ratios, rates, numbers and bytes", () => {
    expect(fmtPct(0.4)).toBe("40.0%");
    expect(fmtPct(0.0004)).toBe("<0.1%");
    expect(fmtRate(0.05)).toBe("3.0/min");
    expect(fmtRate(5.678)).toBe("5.68/s");
    expect(fmtNum(12345)).toBe("12.3k");
    expect(fmtNum(2_500_000)).toBe("2.5M");
    expect(fmtBytes(1536)).toBe("1.5 KiB");
    expect(fmtBytes(512)).toBe("512 B");
    expect(fmtUnit(0.5, "1")).toBe("50.0%");
    expect(fmtUnit(1024 * 1024, "By")).toBe("1.0 MiB");
  });
  it("adapts percentage precision for axes", () => {
    expect(fmtPctAuto(0)).toBe("0%");
    expect(fmtPctAuto(0.0005)).toBe("0.050%");
    expect(fmtPctAuto(0.001)).toBe("0.10%");
    expect(fmtPctAuto(0.025)).toBe("2.5%");
    expect(fmtPctAuto(0.4)).toBe("40%");
  });
  it("colours error rates", () => {
    expect(errClass(0.1)).toBe("err");
    expect(errClass(0.02)).toBe("warn");
    expect(errClass(0)).toBe("");
  });
});

describe("time ranges", () => {
  it("parses durations and URL params", () => {
    expect(durationMs("15m")).toBe(900_000);
    expect(durationMs("7d")).toBe(604_800_000);
    expect(durationMs("bad")).toBe(0);
    expect(parseRange({})).toEqual({ range: "1h" });
    expect(parseRange({ range: "6h" })).toEqual({ range: "6h" });
    expect(parseRange({ range: "nonsense" })).toEqual({ range: "1h" });
    expect(parseRange({ from: "1000", to: "2000" })).toEqual({ from: 1000, to: 2000 });
    expect(parseRange({ from: "2000", to: "1000" })).toEqual({ range: "1h" });
  });
  it("builds API params and resolves windows", () => {
    expect(apiRange({ range: "15m" })).toEqual({ from: "now-15m", to: "now" });
    expect(apiRange({ from: 1, to: 2 })).toEqual({ from: "1", to: "2" });
    expect(resolveRange({ range: "1h" }, 10_000_000)).toEqual([10_000_000 - 3_600_000, 10_000_000]);
    expect(stepFor({ range: "1h" })).toBe("1m");
    expect(stepFor({ range: "7d" })).toBe("2h");
  });
});

describe("alignSeries", () => {
  it("unions timestamps and fills gaps with null", () => {
    const [xs, a, b] = alignSeries([
      [
        [1, 10],
        [3, 30],
      ],
      [
        [2, 20],
        [3, 31],
      ],
    ]);
    expect(xs).toEqual([1, 2, 3]);
    expect(a).toEqual([10, null, 30]);
    expect(b).toEqual([null, 20, 31]);
  });
});

describe("safeRedirect", () => {
  it("allows app paths only", () => {
    expect(safeRedirect("/logs?q=x")).toBe("/logs?q=x");
    expect(safeRedirect("//evil.example")).toBe("/services");
    expect(safeRedirect("https://evil.example")).toBe("/services");
    expect(safeRedirect(undefined)).toBe("/services");
  });
  it("rejects paths a browser would resolve to another host", () => {
    expect(safeRedirect("/\\evil.example")).toBe("/services");
    expect(safeRedirect("/\t/evil.example")).toBe("/services");
    expect(safeRedirect("/\n\\evil.example/x")).toBe("/services");
  });
  it("never redirects back to the login page", () => {
    expect(safeRedirect("/login")).toBe("/services");
    expect(safeRedirect("/login?redirect=%2Flogin")).toBe("/services");
  });
  it("builds the single sign-on link with a safe next", () => {
    expect(ssoLoginHref("/api/v1/auth/oidc/login", "/logs?q=a b")).toBe(
      "/api/v1/auth/oidc/login?next=%2Flogs%3Fq%3Da%2520b",
    );
    expect(ssoLoginHref("/api/v1/auth/oidc/login", "//evil.example")).toBe(
      "/api/v1/auth/oidc/login?next=%2Fservices",
    );
  });
});
