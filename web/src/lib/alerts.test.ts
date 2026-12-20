import { describe, expect, it } from "vitest";
import type { RuleSpec } from "../api/types";
import {
  channelTarget,
  describeMatchers,
  describeWeekly,
  fmtRuleValue,
  fmtUptime,
  fromLocalInput,
  isDuration,
  parseLabels,
  formatLabels,
  ruleProblems,
  silenceStatus,
  splitList,
  toLocalInput,
  uptimeClass,
} from "./alerts";

const rule: RuleSpec = {
  name: "slow",
  kind: "red",
  signal: "p95",
  window: "5m",
  for: "2m",
  op: ">",
  threshold: 500,
  severity: "warning",
  channels: [],
};

describe("rules", () => {
  it("accepts server durations", () => {
    for (const d of ["5m", "90s", "1h30m", "2d", "1d12h"]) expect(isDuration(d)).toBe(true);
    for (const d of ["", "5", "m", "5 minutes", "1.5h"]) expect(isDuration(d)).toBe(false);
  });
  it("lists draft problems", () => {
    expect(ruleProblems(rule)).toEqual([]);
    expect(ruleProblems({ ...rule, name: " ", window: "x", threshold: NaN })).toHaveLength(3);
    expect(ruleProblems({ ...rule, kind: "metric" })).toEqual(["Choose a metric."]);
    expect(ruleProblems({ ...rule, for: "" })).toEqual([]);
  });
  it("formats values by signal", () => {
    expect(fmtRuleValue(rule, 812)).toBe("812ms");
    expect(fmtRuleValue({ kind: "red", signal: "error_rate" }, 0.0512)).toBe("5.12%");
    expect(fmtRuleValue({ kind: "red", signal: "rate" }, 2)).toBe("2.00/s");
    expect(fmtRuleValue({ kind: "log" }, 12)).toBe("12");
  });
  it("parses label filters", () => {
    expect(parseLabels("host=a, state = used ,bad,=x")).toEqual({ host: "a", state: "used" });
    expect(formatLabels({ host: "a", state: "used" })).toBe("host=a, state=used");
    expect(splitList(" ops, ,mail ")).toEqual(["ops", "mail"]);
  });
});

describe("silences", () => {
  it("describes weekly windows", () => {
    expect(describeWeekly({ days: [6, 0], start: "22:00", end: "02:00", timezone: "Europe/Berlin" })).toBe(
      "Weekends 22:00–02:00 (Europe/Berlin)",
    );
    expect(describeWeekly({ days: [1, 2, 3, 4, 5], start: "01:00", end: "01:00", timezone: "" })).toBe(
      "Weekdays from 01:00, 24h (UTC)",
    );
    expect(describeWeekly({ days: [3], start: "01:00", end: "02:00", timezone: "UTC" })).toBe(
      "Wed 01:00–02:00 (UTC)",
    );
  });
  it("describes matchers", () => {
    expect(describeMatchers({ comment: "" })).toBe("everything");
    expect(describeMatchers({ comment: "", kind: "rule", service: "pay*", incident_id: 3 })).toBe(
      "rule alerts · service pay* · incident #3",
    );
  });
  it("derives a status", () => {
    const now = Date.parse("2026-03-02T10:00:00Z");
    const base = { active: false, starts_at: "2026-03-01T00:00:00Z" };
    expect(silenceStatus({ ...base, active: true }, now)).toBe("active");
    expect(silenceStatus({ ...base, ends_at: "2026-03-02T09:00:00Z" }, now)).toBe("expired");
    expect(silenceStatus({ ...base, starts_at: "2026-03-03T00:00:00Z" }, now)).toBe("scheduled");
    expect(
      silenceStatus({ ...base, weekly: { days: [0], start: "01:00", end: "02:00", timezone: "UTC" } }, now),
    ).toBe("waiting");
  });
  it("round-trips datetime-local values", () => {
    const iso = "2026-03-02T10:15:00.000Z";
    expect(fromLocalInput(toLocalInput(iso))).toBe(iso);
    expect(fromLocalInput("")).toBeUndefined();
    expect(toLocalInput(undefined)).toBe("");
  });
});

describe("uptime", () => {
  it("formats uptime without rounding up to 100%", () => {
    expect(fmtUptime(1)).toBe("100%");
    expect(fmtUptime(0.99999)).toBe("99.99%");
    expect(fmtUptime(0.9512)).toBe("95.1%");
    expect(fmtUptime(null)).toBe("–");
    expect(uptimeClass(0.9995)).toBe("ok");
    expect(uptimeClass(0.995)).toBe("warn");
    expect(uptimeClass(0.5)).toBe("err");
  });
  it("describes channel targets without secrets", () => {
    expect(
      channelTarget({
        name: "m",
        type: "email",
        to: ["a@x"],
        smtp_host: "smtp",
        incidents: false,
        enabled: true,
        source: "api",
      }),
    ).toBe("a@x via smtp");
    expect(
      channelTarget({
        name: "s",
        type: "slack",
        url: "<redacted>",
        incidents: true,
        enabled: true,
        source: "config",
      }),
    ).toBe("webhook URL set");
  });
});
