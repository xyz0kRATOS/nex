// Helpers for the admin pages (users, tokens, audit log, settings).
import type { AuditEntry, TokenRates } from "../api/types";
import { fmtBytes } from "./format";

/** A token rate: 0 is the server.limits default, negative is unlimited. */
export function fmtTokenRate(n: number, bytes = false): string {
  if (n < 0) return "unlimited";
  if (n === 0) return "default";
  return bytes ? `${fmtBytes(n)}/s` : `${n}/s`;
}

export function fmtTokenRates(r: TokenRates): string {
  return `logs ${fmtTokenRate(r.logs)} · spans ${fmtTokenRate(r.spans)} · points ${fmtTokenRate(r.points)} · bytes ${fmtTokenRate(r.bytes, true)}`;
}

const sizeUnits: Record<string, number> = {
  "": 1,
  b: 1,
  k: 1024,
  kb: 1024,
  kib: 1024,
  m: 1024 ** 2,
  mb: 1024 ** 2,
  mib: 1024 ** 2,
  g: 1024 ** 3,
  gb: 1024 ** 3,
  gib: 1024 ** 3,
};

/**
 * Parses a rate field: "" or "default" → 0, "unlimited" → -1, a positive
 * number (bytes also take a size such as 5MiB). Returns null when invalid.
 */
export function parseTokenRate(s: string, bytes = false): number | null {
  const v = s.trim().toLowerCase();
  if (v === "" || v === "default" || v === "0") return 0;
  if (v === "unlimited" || v === "-1") return -1;
  const m = /^(\d+(?:\.\d+)?)\s*([a-z]*)$/.exec(v);
  if (!m) return null;
  const unit = m[2] ?? "";
  if (!bytes && unit !== "") return null;
  const mult = sizeUnits[unit];
  if (mult === undefined) return null;
  const n = Math.round(Number(m[1]) * mult);
  return n > 0 && Number.isSafeInteger(n) ? n : null;
}

/** The text shown in a rate field for a stored value. */
export function rateInput(n: number): string {
  if (n < 0) return "unlimited";
  if (n === 0) return "";
  return String(n);
}

const str = (v: unknown) => (typeof v === "string" || typeof v === "number" ? String(v) : "");

/** A one-line, human description of an audit entry. */
export function describeAudit(e: AuditEntry): string {
  const d = e.details ?? {};
  const email = str(d.email);
  switch (e.action) {
    case "auth.login":
      return e.outcome === "success" ? "signed in" : `failed sign-in${d.reason ? ` (${str(d.reason)})` : ""}`;
    case "auth.logout":
      return "signed out";
    case "user.create":
      return `created ${str(d.role) || "user"} ${email}`;
    case "user.delete":
      return `deleted user ${email}`;
    case "user.role":
      return `changed ${email} from ${str(d.from)} to ${str(d.to)}`;
    case "user.password_reset":
      return `reset the password of ${email}`;
    case "user.sessions_revoke":
      return `signed ${email} out everywhere${d.revoked !== undefined ? ` (${str(d.revoked)} sessions)` : ""}`;
    case "token.create":
      return `created ${str(d.kind)} token ${str(d.name)}${d.prefix ? ` (${str(d.prefix)}…)` : ""}`;
    case "token.revoke":
      return `revoked token ${str(d.name)}${d.prefix ? ` (${str(d.prefix)}…)` : ""}`;
    case "token.rates":
      return `changed the rate limits of token ${str(d.name)}`;
    case "admin.request":
      return `${str(d.method)} ${str(d.route).replace(/^[A-Z]+ /, "")}${d.status ? ` → ${str(d.status)}` : ""}`;
  }
  return e.action;
}

/** Audit filters as API query parameters (empty values dropped by the client). */
export interface AuditFilters {
  actor: string;
  action: string;
  outcome: string;
  since: string;
}

export function auditParams(f: AuditFilters): Record<string, string> {
  return { actor: f.actor.trim(), action: f.action.trim(), outcome: f.outcome, since: f.since };
}

/** Flattens nested settings into [dotted.path, value] rows. */
export function flattenSettings(obj: unknown, prefix = ""): [string, string][] {
  if (obj === null || obj === undefined) return [[prefix, ""]];
  if (Array.isArray(obj)) {
    if (obj.every((v) => typeof v !== "object" || v === null)) return [[prefix, obj.map(String).join(", ")]];
    return obj.flatMap((v, i) => flattenSettings(v, `${prefix}[${i}]`));
  }
  if (typeof obj === "object") {
    const entries = Object.entries(obj as Record<string, unknown>);
    if (!entries.length) return [[prefix, "{}"]];
    return entries
      .sort(([a], [b]) => a.localeCompare(b))
      .flatMap(([k, v]) => flattenSettings(v, prefix ? `${prefix}.${k}` : k));
  }
  return [[prefix, String(obj)]];
}
