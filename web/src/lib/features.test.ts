import { describe, expect, it } from "vitest";
import { absoluteSearch, shareUrl } from "./share";
import {
  addPanel,
  clampSize,
  defaultPanel,
  movePanel,
  movePanelTo,
  newPanelId,
  panelGridStyle,
  parseDashboardImport,
  reduceValues,
  removePanel,
  resizePanel,
} from "./dashboard";
import { eventMarkers } from "./markers";
import type { DashboardPanel, DeployCheck, NexEvent } from "../api/types";

const qs = (s: Record<string, unknown>) =>
  new URLSearchParams(Object.entries(s).map(([k, v]) => [k, String(v)])).toString();

describe("share links", () => {
  const now = 1_800_000_000_000;
  it("pins relative ranges to absolute times", () => {
    expect(absoluteSearch({ range: "1h", q: "error" }, now)).toEqual({
      q: "error",
      from: now - 3_600_000,
      to: now,
    });
  });
  it("defaults to the last hour and drops live tail", () => {
    expect(absoluteSearch({ live: 1 }, now)).toEqual({ from: now - 3_600_000, to: now });
  });
  it("keeps absolute ranges", () => {
    expect(absoluteSearch({ from: 1000, to: 2000, name: "cpu" }, now)).toEqual({
      name: "cpu",
      from: 1000,
      to: 2000,
    });
  });
  it("builds a full URL", () => {
    expect(shareUrl("https://nex.example", "/logs", { range: "15m", q: "x" }, now, qs)).toBe(
      `https://nex.example/logs?q=x&from=${now - 900_000}&to=${now}`,
    );
    expect(shareUrl("http://h", "/a", {}, now, (s) => "?" + qs(s))).toBe(
      `http://h/a?from=${now - 3_600_000}&to=${now}`,
    );
  });
});

const panel = (id: string, w = 4, h = 2): DashboardPanel => ({
  id,
  type: "logs",
  title: id,
  w,
  h,
  logs: { q: "" },
});

describe("dashboard layout", () => {
  it("clamps sizes", () => {
    expect(clampSize({ w: 40, h: 0 })).toEqual({ w: 12, h: 1 });
    expect(clampSize({ w: Number.NaN, h: 9 })).toEqual({ w: 1, h: 6 });
    expect(panelGridStyle({ w: 6, h: 2 })).toEqual({ gridColumn: "span 6", gridRow: "span 2" });
  });
  it("adds panels with unique ids", () => {
    expect(newPanelId([panel("p1"), panel("p3")])).toBe("p4");
    expect(newPanelId([panel("p3"), panel("x")])).toBe("p4");
    const ps = addPanel([panel("p1")], defaultPanel("metric"));
    expect(ps.map((p) => p.id)).toEqual(["p1", "p2"]);
    expect(ps[1]?.metric?.agg).toBe("avg");
  });
  it("moves, resizes and removes", () => {
    const ps = [panel("a"), panel("b"), panel("c")];
    expect(movePanel(ps, "a", -1)).toBe(ps);
    expect(movePanel(ps, "a", 1).map((p) => p.id)).toEqual(["b", "a", "c"]);
    expect(movePanel(ps, "c", 1)).toBe(ps);
    expect(movePanelTo(ps, "c", "a").map((p) => p.id)).toEqual(["c", "a", "b"]);
    expect(movePanelTo(ps, "a", "c").map((p) => p.id)).toEqual(["b", "c", "a"]);
    expect(resizePanel(ps, "b", 20, -5)[1]).toMatchObject({ w: 12, h: 1 });
    expect(removePanel(ps, "b").map((p) => p.id)).toEqual(["a", "c"]);
  });
  it("imports exported dashboards", () => {
    const out = parseDashboardImport(
      JSON.stringify({
        name: " Ops ",
        spec: { range: "6h", panels: [{ type: "logs", w: 99, logs: { q: "x" } }] },
      }),
    );
    expect(out.name).toBe("Ops");
    expect(out.spec.range).toBe("6h");
    expect(out.spec.panels[0]).toMatchObject({ id: "p1", w: 12, h: 1, title: "" });
    const dup = parseDashboardImport(JSON.stringify({ panels: [panel("a"), panel("a")] }));
    expect(dup.name).toBe("Imported dashboard");
    expect(dup.spec.panels.map((p) => p.id)).toEqual(["p1", "p2"]);
    expect(() => parseDashboardImport("nope")).toThrow("not valid JSON");
    expect(() => parseDashboardImport("{}")).toThrow("missing panels");
    expect(() => parseDashboardImport(JSON.stringify({ panels: [{ type: "pie" }] }))).toThrow("unknown type");
  });
  it("reduces values for stat tiles", () => {
    const v = [1, null, 3, Number.NaN, 2];
    expect(reduceValues(v, "last")).toBe(2);
    expect(reduceValues(v, "avg")).toBe(2);
    expect(reduceValues(v, "sum")).toBe(6);
    expect(reduceValues(v, "min")).toBe(1);
    expect(reduceValues(v, "max")).toBe(3);
    expect(reduceValues([], "avg")).toBeNull();
  });
});

describe("event markers", () => {
  const ev = (kind: string, time: string, title: string): NexEvent => ({ kind, time, title, service: "api" });
  it("filters kinds, sorts and flags regressions", () => {
    const events = [
      ev("deploy", "2026-01-01T00:10:00Z", "v2"),
      ev("oom", "2026-01-01T00:05:00Z", "killed"),
      ev("deploy", "2026-01-01T00:00:00Z", "v1"),
    ];
    const checks: DeployCheck[] = [
      {
        event: events[0]!,
        before: { calls: 100, errors: 0, error_rate: 0, p95_ms: 10 },
        after: { calls: 100, errors: 10, error_rate: 0.1, p95_ms: 10 },
        verdict: "regression",
        reasons: ["error rate 0.00% → 10.00%"],
        window_seconds: 900,
      },
    ];
    const m = eventMarkers(events, ["deploy"], checks);
    expect(m.map((x) => x.t)).toEqual([
      Date.parse("2026-01-01T00:00:00Z") / 1000,
      Date.parse("2026-01-01T00:10:00Z") / 1000,
    ]);
    expect(m[0]?.color).toBeUndefined();
    expect(m[1]?.color).toBe("var(--err)");
    expect(m[1]?.label).toContain("regression: error rate");
    expect(eventMarkers(events, ["deploy", "oom"])).toHaveLength(3);
  });
});
