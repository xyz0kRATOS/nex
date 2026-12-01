import { describe, expect, it } from "vitest";
import type { Span } from "../api/types";
import { buildRows, exceptionOf, rulerTicks } from "./waterfall";

const base = Date.parse("2026-12-01T10:00:00Z");
function span(
  id: string,
  parent: string | undefined,
  startMs: number,
  dur = 10,
  extra: Partial<Span> = {},
): Span {
  return {
    span_id: id,
    parent_span_id: parent,
    service: "svc",
    name: id,
    kind: "server",
    start: new Date(base + startMs).toISOString(),
    duration_ms: dur,
    status: "unset",
    resource: { service: "svc" },
    ...extra,
  };
}

describe("buildRows", () => {
  const spans = [
    span("c2", "root", 30),
    span("root", undefined, 0, 100),
    span("c1", "root", 10),
    span("g", "c1", 12),
  ];

  it("orders depth-first by start time with offsets", () => {
    const rows = buildRows(spans);
    expect(rows.map((r) => `${r.span.span_id}@${r.depth}`)).toEqual(["root@0", "c1@1", "g@2", "c2@1"]);
    expect(rows.map((r) => r.offset)).toEqual([0, 10, 12, 30]);
    expect(rows[0]?.descendants).toBe(3);
  });

  it("hides the subtree of collapsed spans", () => {
    const rows = buildRows(spans, new Set(["c1"]));
    expect(rows.map((r) => r.span.span_id)).toEqual(["root", "c1", "c2"]);
    expect(rows[1]?.hasChildren).toBe(true);
  });

  it("treats spans with a missing parent as roots and survives self-parents", () => {
    const rows = buildRows([span("a", "missing", 0), span("b", "b", 5)]);
    expect(rows.map((r) => r.depth)).toEqual([0, 0]);
  });
});

describe("rulerTicks", () => {
  it("picks round steps", () => {
    expect(rulerTicks(100)).toEqual([0, 20, 40, 60, 80, 100]);
    expect(rulerTicks(18)).toEqual([0, 5, 10, 15]);
    expect(rulerTicks(0)).toEqual([0]);
  });
});

describe("exceptionOf", () => {
  it("reads the OTel exception event", () => {
    const s = span("x", undefined, 0, 1, {
      events: [
        { name: "exception", time: 0, attrs: { "exception.type": "ValueError", "exception.message": "bad" } },
      ],
    });
    expect(exceptionOf(s)).toEqual({ type: "ValueError", message: "bad", stacktrace: undefined });
    expect(exceptionOf(span("y", undefined, 0))).toBeNull();
  });
});
