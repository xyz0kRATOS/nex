import { describe, expect, it } from "vitest";
import type { IncidentAction } from "../api/types";
import { actionTitle, evidenceTarget, incidentWindow, kindLabel, mergeFeed, signalValue } from "./incidents";

describe("evidenceTarget", () => {
  const w = { from: "1000", to: "2000" };
  it("maps each evidence type to a dashboard route", () => {
    expect(evidenceTarget({ type: "logs", label: "", params: { ...w, q: "service:a" } })).toEqual({
      to: "/logs",
      params: {},
      search: { from: 1000, to: 2000, q: "service:a" },
    });
    expect(
      evidenceTarget({ type: "traces", label: "", params: { ...w, service: "a", errors: "1" } }).search,
    ).toEqual({ from: 1000, to: 2000, service: "a", errors: true, sort: undefined });
    expect(evidenceTarget({ type: "trace", label: "", params: { id: "ab" } })).toMatchObject({
      to: "/traces/$id",
      params: { id: "ab" },
    });
    expect(evidenceTarget({ type: "service", label: "", params: { ...w, name: "pay" } })).toMatchObject({
      to: "/services/$name",
      params: { name: "pay" },
    });
    expect(evidenceTarget({ type: "edge", label: "", params: { parent: "a", child: "b" } }).search).toEqual({
      from: undefined,
      to: undefined,
      parent: "a",
      child: "b",
    });
    expect(evidenceTarget({ type: "metric", label: "", params: { ...w, name: "cpu" } }).to).toBe("/metrics");
  });
});

describe("incidentWindow", () => {
  it("pads an incident and keeps at least 20 minutes", () => {
    const start = Date.UTC(2026, 0, 1, 10, 0, 30);
    const [from, to] = incidentWindow({ started_at: new Date(start).toISOString() }, start + 60_000);
    expect(from).toBe(Date.UTC(2026, 0, 1, 9, 45));
    expect(to - from).toBe(20 * 60_000);
    const resolved = new Date(start + 3_600_000).toISOString();
    const [, to2] = incidentWindow(
      { started_at: new Date(start).toISOString(), resolved_at: resolved },
      start + 7_200_000,
    );
    expect(to2).toBe(start + 3_600_000 + 5 * 60_000);
  });
});

describe("signal formatting", () => {
  it("uses natural units", () => {
    expect(kindLabel("oom_kill")).toBe("Out of memory");
    expect(kindLabel("x")).toBe("x");
    expect(signalValue("error_rate", 0.25)).toContain("%");
    expect(signalValue("latency", 420)).toContain("ms");
    expect(signalValue("throughput_drop", 5)).toBe("5/min");
  });
});

describe("incident workflow", () => {
  const action = (id: number, ts: string, kind: IncidentAction["kind"], body?: string): IncidentAction => ({
    id,
    incident_id: 1,
    ts,
    actor: "ann@x.io",
    kind,
    body,
  });
  it("merges detected events and actions in time order", () => {
    const feed = mergeFeed(
      [
        { ts: 100, kind: "anomaly", title: "a" },
        { ts: 300, kind: "recovery", title: "r" },
      ],
      [
        action(1, new Date(200_000).toISOString(), "ack"),
        action(2, new Date(300_000).toISOString(), "resolve"),
      ],
    );
    expect(feed.map((f) => (f.kind === "entry" ? f.entry.title : f.action.kind))).toEqual([
      "a",
      "ack",
      "r",
      "resolve",
    ]);
    expect(feed[1]!.ts).toBe(200);
  });
  it("titles actions", () => {
    expect(actionTitle(action(1, "", "ack"))).toBe("Acknowledged by ann@x.io");
    expect(actionTitle(action(1, "", "assign", "bob@x.io"))).toBe("Assigned to bob@x.io by ann@x.io");
    expect(actionTitle(action(1, "", "unassign", "bob@x.io"))).toBe("Unassigned bob@x.io by ann@x.io");
    expect(actionTitle(action(1, "", "postmortem", "https://x"))).toBe("Postmortem linked by ann@x.io");
    expect(actionTitle(action(1, "", "postmortem"))).toBe("Postmortem unlinked by ann@x.io");
    expect(actionTitle(action(1, "", "reopen"))).toBe("Reopened by ann@x.io");
  });
  it("links to incidents", () => {
    expect(evidenceTarget({ type: "incident", label: "", params: { id: "7" } })).toEqual({
      to: "/incidents/$id",
      params: { id: "7" },
      search: {},
    });
  });
});
