// Dashboard layout and panel helpers (pure, unit tested). Panels flow in a
// 12-column CSS grid in array order; each spans w columns and h rows.

import type { DashboardPanel, DashboardSpec, PanelType, Reducer } from "../api/types";

export const GRID_COLS = 12;
export const MAX_ROWS = 6;
export const ROW_PX = 110;
export const MAX_PANELS = 50;

const clamp = (v: number, lo: number, hi: number) => Math.min(hi, Math.max(lo, Math.round(v) || lo));

/** Panel with its size forced into the grid's bounds. */
export function clampSize<P extends { w: number; h: number }>(p: P): P {
  return { ...p, w: clamp(p.w, 1, GRID_COLS), h: clamp(p.h, 1, MAX_ROWS) };
}

/** An id not used by any panel: p1, p2, ... */
export function newPanelId(panels: DashboardPanel[]): string {
  const used = new Set(panels.map((p) => p.id));
  for (let i = panels.length + 1; ; i++) if (!used.has(`p${i}`)) return `p${i}`;
}

export function addPanel(panels: DashboardPanel[], p: Omit<DashboardPanel, "id">): DashboardPanel[] {
  if (panels.length >= MAX_PANELS) return panels;
  return [...panels, clampSize({ ...p, id: newPanelId(panels) })];
}

export function replacePanel(panels: DashboardPanel[], p: DashboardPanel): DashboardPanel[] {
  return panels.map((x) => (x.id === p.id ? clampSize(p) : x));
}

export function removePanel(panels: DashboardPanel[], id: string): DashboardPanel[] {
  return panels.filter((p) => p.id !== id);
}

/** Move a panel one place earlier (-1) or later (+1) in the flow. */
export function movePanel(panels: DashboardPanel[], id: string, dir: -1 | 1): DashboardPanel[] {
  const i = panels.findIndex((p) => p.id === id);
  const j = i + dir;
  if (i < 0 || j < 0 || j >= panels.length) return panels;
  const out = [...panels];
  [out[i], out[j]] = [out[j]!, out[i]!];
  return out;
}

/** Move panel `id` to the position of panel `target` (drag and drop). */
export function movePanelTo(panels: DashboardPanel[], id: string, target: string): DashboardPanel[] {
  const from = panels.findIndex((p) => p.id === id);
  const to = panels.findIndex((p) => p.id === target);
  if (from < 0 || to < 0 || from === to) return panels;
  const out = [...panels];
  const [p] = out.splice(from, 1);
  out.splice(to, 0, p!);
  return out;
}

export function resizePanel(panels: DashboardPanel[], id: string, dw: number, dh: number): DashboardPanel[] {
  return panels.map((p) => (p.id === id ? clampSize({ ...p, w: p.w + dw, h: p.h + dh }) : p));
}

/** CSS grid placement for a panel. */
export function panelGridStyle(p: { w: number; h: number }): { gridColumn: string; gridRow: string } {
  const c = clampSize(p);
  return { gridColumn: `span ${c.w}`, gridRow: `span ${c.h}` };
}

const TYPES: PanelType[] = ["metric", "red", "logs", "stat"];

/** A new panel of a type with sensible defaults. */
export function defaultPanel(type: PanelType): Omit<DashboardPanel, "id"> {
  switch (type) {
    case "metric":
      return { type, title: "", w: 6, h: 2, metric: { name: "", agg: "avg", group_by: "service" } };
    case "red":
      return { type, title: "", w: 4, h: 2, red: { service: "", show: "rate" } };
    case "logs":
      return { type, title: "", w: 6, h: 2, logs: { q: "level:>=error" } };
    case "stat":
      return {
        type,
        title: "",
        w: 3,
        h: 1,
        stat: { source: "red", reduce: "avg" },
        red: { service: "", show: "errors" },
      };
  }
}

/** Parse an exported dashboard ({name, spec} or a bare spec); throws with a readable message. */
export function parseDashboardImport(text: string): { name: string; spec: DashboardSpec } {
  let raw: unknown;
  try {
    raw = JSON.parse(text);
  } catch {
    throw new Error("not valid JSON");
  }
  if (!raw || typeof raw !== "object") throw new Error("expected a JSON object");
  const obj = raw as { name?: unknown; spec?: unknown; panels?: unknown };
  const spec = (obj.spec ?? obj) as { panels?: unknown; range?: unknown };
  if (!Array.isArray(spec.panels)) throw new Error("missing panels");
  if (spec.panels.length > MAX_PANELS) throw new Error(`at most ${MAX_PANELS} panels`);
  const panels: DashboardPanel[] = [];
  for (const [i, p] of (spec.panels as Partial<DashboardPanel>[]).entries()) {
    if (!p || typeof p !== "object" || !TYPES.includes(p.type as PanelType))
      throw new Error(`panel ${i + 1}: unknown type`);
    panels.push(
      clampSize({
        ...p,
        id: typeof p.id === "string" && p.id ? p.id : `p${i + 1}`,
        title: p.title ?? "",
      } as DashboardPanel),
    );
  }
  // Duplicate ids from hand-edited files: renumber.
  if (new Set(panels.map((p) => p.id)).size !== panels.length) panels.forEach((p, i) => (p.id = `p${i + 1}`));
  const name = typeof obj.name === "string" && obj.name.trim() ? obj.name.trim() : "Imported dashboard";
  return { name, spec: { panels, ...(typeof spec.range === "string" ? { range: spec.range } : {}) } };
}

/** Reduce a series to one number (null without values). */
export function reduceValues(values: (number | null | undefined)[], r: Reducer): number | null {
  const v = values.filter((x): x is number => typeof x === "number" && isFinite(x));
  if (!v.length) return null;
  switch (r) {
    case "last":
      return v[v.length - 1]!;
    case "sum":
      return v.reduce((a, b) => a + b, 0);
    case "min":
      return Math.min(...v);
    case "max":
      return Math.max(...v);
    default:
      return v.reduce((a, b) => a + b, 0) / v.length;
  }
}
