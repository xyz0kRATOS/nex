import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { PRESETS, rangeLabel, resolveRange } from "../lib/time";
import { REFRESH_OPTIONS, setRefresh, useRefresh } from "../lib/refresh";
import { useRange } from "../lib/hooks";

function toLocalInput(ms: number): string {
  const d = new Date(ms - new Date().getTimezoneOffset() * 60_000);
  return d.toISOString().slice(0, 16);
}

export function TimeRangePicker() {
  const { range, setRange } = useRange();
  const refresh = useRefresh();
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const [f, t] = resolveRange(range);
  const [from, setFrom] = useState(toLocalInput(f));
  const [to, setTo] = useState(toLocalInput(t));
  const box = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (box.current && !box.current.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [open]);

  return (
    <div className="rel" ref={box} style={{ display: "flex", gap: 6 }}>
      <button
        className="btn"
        onClick={() => {
          const [a, b] = resolveRange(range);
          setFrom(toLocalInput(a));
          setTo(toLocalInput(b));
          setOpen(!open);
        }}
        title="Time range"
      >
        🕒 {rangeLabel(range)}
      </button>
      <button className="btn" title="Refresh now" onClick={() => void qc.invalidateQueries()}>
        ↻
      </button>
      <select
        className="select"
        value={refresh}
        title="Auto-refresh"
        onChange={(e) => setRefresh(Number(e.target.value))}
      >
        {REFRESH_OPTIONS.map((o) => (
          <option key={o.ms} value={o.ms}>
            {o.ms ? `Auto ${o.label}` : "Auto off"}
          </option>
        ))}
      </select>
      {open && (
        <div className="popover" style={{ right: 0, top: 36, width: 300 }}>
          <div className="help" style={{ marginBottom: 6 }}>
            Relative
          </div>
          <div style={{ display: "grid", gridTemplateColumns: "repeat(3, 1fr)", gap: 6 }}>
            {PRESETS.map((p) => (
              <button
                key={p}
                className={`btn ${range.range === p ? "active" : ""}`}
                onClick={() => {
                  setRange({ range: p });
                  setOpen(false);
                }}
              >
                Last {p}
              </button>
            ))}
          </div>
          <div className="help" style={{ margin: "12px 0 6px" }}>
            Absolute
          </div>
          <div className="field" style={{ marginBottom: 6 }}>
            <label htmlFor="range-from">From</label>
            <input
              id="range-from"
              className="input"
              type="datetime-local"
              value={from}
              onChange={(e) => setFrom(e.target.value)}
            />
          </div>
          <div className="field" style={{ marginBottom: 10 }}>
            <label htmlFor="range-to">To</label>
            <input
              id="range-to"
              className="input"
              type="datetime-local"
              value={to}
              onChange={(e) => setTo(e.target.value)}
            />
          </div>
          <button
            className="btn primary"
            style={{ width: "100%" }}
            onClick={() => {
              const a = new Date(from).getTime();
              const b = new Date(to).getTime();
              if (isFinite(a) && isFinite(b) && b > a) {
                setRange({ from: a, to: b });
                setOpen(false);
              }
            }}
          >
            Apply
          </button>
        </div>
      )}
    </div>
  );
}
