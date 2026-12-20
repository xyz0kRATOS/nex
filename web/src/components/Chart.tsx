import { useEffect, useRef } from "react";
import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import { useTheme } from "../lib/theme";

export interface ChartSeries {
  label: string;
  /** CSS colour or a palette index (0-7). */
  color?: string | number;
  dash?: boolean;
  fill?: boolean;
}

interface Props {
  /** x values in unix seconds, then one y array per series (null = gap). */
  data: [number[], ...(number | null)[][]];
  series: ChartSeries[];
  height?: number;
  yFormat?: (v: number) => string;
  /** Fixed y range minimum (e.g. 0). */
  yMin?: number;
  /** x-axis bounds in unix seconds so empty periods still show. */
  xRange?: [number, number];
  /** Vertical markers (unix seconds) such as deploys or restarts. */
  markers?: { t: number; label: string; color?: string }[];
  onSelect?: (fromSec: number, toSec: number) => void;
  /** Connect lines across empty buckets (sampled metrics). */
  spanGaps?: boolean;
}

const PALETTE = ["--c1", "--c2", "--c3", "--c4", "--c5", "--c6", "--c7", "--c8"];

function cssVar(name: string): string {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim();
}

/** Canvas needs real colours: turn "var(--x)" into its value. */
function resolveColor(c: string): string {
  const m = /^var\((--[\w-]+)\)$/.exec(c.trim());
  return m?.[1] ? cssVar(m[1]) : c;
}

/**
 * Hover targets for markers: thin transparent strips over the plot whose
 * native tooltip is the marker label (canvas lines can't have one).
 */
function drawMarkerHandles(u: uPlot, markers: { t: number; label: string }[]) {
  u.over.querySelectorAll(".chart-marker").forEach((el) => el.remove());
  for (const m of markers) {
    const x = u.valToPos(m.t, "x");
    if (!isFinite(x) || x < 0 || x > u.over.clientWidth) continue;
    const el = document.createElement("div");
    el.className = "chart-marker";
    el.style.left = `${x}px`;
    el.title = m.label;
    u.over.appendChild(el);
  }
}

export function paletteColor(i: number): string {
  return cssVar(PALETTE[i % PALETTE.length] ?? "--c1");
}

/** uPlot time-series chart that follows the theme and its container width. */
export function Chart({
  data,
  series,
  height = 180,
  yFormat,
  yMin,
  xRange,
  markers,
  onSelect,
  spanGaps = false,
}: Props) {
  const ref = useRef<HTMLDivElement>(null);
  const plot = useRef<uPlot | null>(null);
  const [theme] = useTheme();

  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const axis = cssVar("--chart-axis");
    const grid = cssVar("--chart-grid");
    const fmt = yFormat ?? ((v: number) => String(v));
    const opts: uPlot.Options = {
      width: el.clientWidth || 400,
      height,
      cursor: { drag: { x: !!onSelect, y: false }, points: { size: 6 } },
      legend: { show: series.length > 1 || true, live: true },
      scales: {
        x: { time: true, ...(xRange ? { range: () => xRange } : {}) },
        y: {
          range: (_u, min, max) => {
            const lo = yMin ?? min;
            const hi = max === lo ? lo + 1 : max;
            return [lo, hi + (hi - lo) * 0.08];
          },
        },
      },
      axes: [
        { stroke: axis, grid: { stroke: grid, width: 1 }, ticks: { stroke: grid } },
        {
          stroke: axis,
          grid: { stroke: grid, width: 1 },
          ticks: { stroke: grid },
          // Wide enough for the longest label (e.g. "38.1 MiB").
          size: (_u, vals) =>
            Math.max(40, Math.max(0, ...(vals ?? []).map((v) => String(v ?? "").length)) * 7 + 16),
          values: (_u, vals) => vals.map((v) => (v == null ? "" : fmt(v))),
        },
      ],
      series: [
        {},
        ...series.map((s, i) => {
          const color = typeof s.color === "string" ? resolveColor(s.color) : paletteColor(s.color ?? i);
          return {
            label: s.label,
            stroke: color,
            width: 1.5,
            dash: s.dash ? [4, 4] : undefined,
            fill: s.fill ? color + "22" : undefined,
            spanGaps,
            points: { show: false },
            value: (_u: uPlot, v: number | null) => (v == null ? "–" : fmt(v)),
          };
        }),
      ],
      hooks: {
        setSelect: onSelect
          ? [
              (u: uPlot) => {
                if (u.select.width > 2) {
                  const a = u.posToVal(u.select.left, "x");
                  const b = u.posToVal(u.select.left + u.select.width, "x");
                  onSelect(a, b);
                }
                u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
              },
            ]
          : [],
        draw: markers?.length
          ? [
              (u: uPlot) => {
                const ctx = u.ctx;
                ctx.save();
                for (const m of markers) {
                  const x = Math.round(u.valToPos(m.t, "x", true));
                  if (x < u.bbox.left || x > u.bbox.left + u.bbox.width) continue;
                  ctx.strokeStyle = m.color ?? cssVar("--warn");
                  ctx.setLineDash([3, 3]);
                  ctx.lineWidth = 1;
                  ctx.beginPath();
                  ctx.moveTo(x, u.bbox.top);
                  ctx.lineTo(x, u.bbox.top + u.bbox.height);
                  ctx.stroke();
                }
                ctx.restore();
                drawMarkerHandles(u, markers);
              },
            ]
          : [],
      },
    };
    plot.current = new uPlot(opts, data as uPlot.AlignedData, el);
    const ro = new ResizeObserver(() => {
      if (plot.current && el.clientWidth > 0) plot.current.setSize({ width: el.clientWidth, height });
    });
    ro.observe(el);
    return () => {
      ro.disconnect();
      plot.current?.destroy();
      plot.current = null;
    };
    // Rebuilding on any input keeps the wrapper simple; charts are small.
  }, [data, series, height, yFormat, yMin, xRange, markers, onSelect, spanGaps, theme]);

  return <div className="chart" ref={ref} />;
}

export { alignSeries } from "./chartData";
