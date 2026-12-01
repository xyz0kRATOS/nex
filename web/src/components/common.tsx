import type { ReactNode } from "react";
import { ApiError } from "../api/client";

export function Loading({ label = "Loading" }: { label?: string }) {
  return (
    <div className="empty">
      <span className="spinner" /> {label}…
    </div>
  );
}

export function ErrorBox({ error }: { error: unknown }) {
  const msg = error instanceof ApiError || error instanceof Error ? error.message : String(error);
  return <div className="error-box">{msg}</div>;
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="empty">{children}</div>;
}

export function Severity({ text }: { text: string }) {
  const t = text || "–";
  return <span className={`badge sev-${text}`}>{t.padEnd(5, " ")}</span>;
}

export function Panel({
  title,
  sub,
  actions,
  children,
  bodyClass = "panel-body",
}: {
  title?: ReactNode;
  sub?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
  bodyClass?: string;
}) {
  return (
    <section className="panel">
      {title && (
        <div className="panel-head">
          {title}
          {sub && <span className="sub">{sub}</span>}
          {actions && <span style={{ marginLeft: "auto", display: "flex", gap: 6 }}>{actions}</span>}
        </div>
      )}
      <div className={bodyClass}>{children}</div>
    </section>
  );
}

export function Stat({
  label,
  value,
  hint,
  cls,
}: {
  label: string;
  value: ReactNode;
  hint?: ReactNode;
  cls?: string;
}) {
  return (
    <div className="panel stat">
      <div className="label">{label}</div>
      <div className={`value ${cls ?? ""}`}>{value}</div>
      {hint && <div className="hint">{hint}</div>}
    </div>
  );
}
