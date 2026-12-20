import { describe, expect, it } from "vitest";
import { describeAudit, flattenSettings, fmtTokenRate, parseTokenRate, rateInput } from "./admin";
import type { AuditEntry } from "../api/types";

describe("token rates", () => {
  it("formats default, unlimited and limits", () => {
    expect(fmtTokenRate(0)).toBe("default");
    expect(fmtTokenRate(-1)).toBe("unlimited");
    expect(fmtTokenRate(500)).toBe("500/s");
    expect(fmtTokenRate(5 * 1024 * 1024, true)).toBe("5.0 MiB/s");
  });
  it("parses rate fields", () => {
    expect(parseTokenRate("")).toBe(0);
    expect(parseTokenRate("default")).toBe(0);
    expect(parseTokenRate("Unlimited")).toBe(-1);
    expect(parseTokenRate("2000")).toBe(2000);
    expect(parseTokenRate("5MiB", true)).toBe(5 * 1024 * 1024);
    expect(parseTokenRate("1.5k", true)).toBe(1536);
    expect(parseTokenRate("5MiB")).toBeNull();
    expect(parseTokenRate("-5")).toBeNull();
    expect(parseTokenRate("abc")).toBeNull();
    expect(parseTokenRate("5 parsecs", true)).toBeNull();
  });
  it("round-trips through the input text", () => {
    for (const n of [0, -1, 42]) expect(parseTokenRate(rateInput(n))).toBe(n);
  });
});

describe("audit descriptions", () => {
  const e = (action: string, details: Record<string, unknown>, outcome: AuditEntry["outcome"] = "success") =>
    ({ id: 1, ts: "", actor_kind: "user", actor: "root@x.io", action, details, outcome }) as AuditEntry;
  it("describes known actions", () => {
    expect(describeAudit(e("auth.login", {}))).toBe("signed in");
    expect(describeAudit(e("auth.login", { reason: "invalid email or password" }, "failure"))).toBe(
      "failed sign-in (invalid email or password)",
    );
    expect(describeAudit(e("user.role", { email: "v@x.io", from: "viewer", to: "admin" }))).toBe(
      "changed v@x.io from viewer to admin",
    );
    expect(describeAudit(e("token.create", { kind: "ingest", name: "web", prefix: "nexi_abcd" }))).toBe(
      "created ingest token web (nexi_abcd…)",
    );
    expect(
      describeAudit(e("admin.request", { method: "DELETE", route: "DELETE /api/v1/slos/{id}", status: 204 })),
    ).toBe("DELETE /api/v1/slos/{id} → 204");
  });
  it("falls back to the action", () => {
    expect(describeAudit(e("backup.create", {}))).toBe("backup.create");
  });
});

describe("settings", () => {
  it("flattens nested config into sorted dotted paths", () => {
    expect(
      flattenSettings({
        server: { http: { listen: ":8080", trusted_proxies: [] }, ai: { api_key: "<redacted>" } },
      }),
    ).toEqual([
      ["server.ai.api_key", "<redacted>"],
      ["server.http.listen", ":8080"],
      ["server.http.trusted_proxies", ""],
    ]);
    expect(flattenSettings({ a: [{ b: 1 }, { b: 2 }], c: {} })).toEqual([
      ["a[0].b", "1"],
      ["a[1].b", "2"],
      ["c", "{}"],
    ]);
  });
});
