import type { ReactNode } from "react";
import { Link, Outlet, useNavigate } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import { useTheme } from "../lib/theme";
import { useMe } from "../lib/auth";
import { TimeRangePicker } from "./TimeRangePicker";
import { OpenIncidentsPill } from "../pages/Incidents";
import { CopyLinkButton } from "./Share";
import type { AIInfo } from "../api/types";

const NAV = [
  { to: "/incidents", label: "Incidents", icon: "◆" },
  { to: "/alerts", label: "Alerts", icon: "⚑" },
  { to: "/uptime", label: "Uptime", icon: "◷" },
  { to: "/services", label: "Services", icon: "◉" },
  { to: "/map", label: "Service map", icon: "⌘" },
  { to: "/logs", label: "Logs", icon: "≡" },
  { to: "/errors", label: "Errors", icon: "⚠" },
  { to: "/browser", label: "Browser", icon: "◫" },
  { to: "/traces", label: "Traces", icon: "⇶" },
  { to: "/metrics", label: "Metrics", icon: "∿" },
  { to: "/infra", label: "Infrastructure", icon: "▣" },
  { to: "/dashboards", label: "Dashboards", icon: "▦" },
  { to: "/slos", label: "SLOs", icon: "◎" },
  { to: "/ask", label: "Ask", icon: "?", ai: true },
] as const;

/** Admin pages, shown to admins only (the server enforces access). */
const ADMIN_NAV = [
  { to: "/admin/users", label: "Users", icon: "☺" },
  { to: "/admin/tokens", label: "API tokens", icon: "⚿" },
  { to: "/admin/audit", label: "Audit log", icon: "☰" },
  { to: "/admin/settings", label: "Settings", icon: "⚙" },
] as const;

/** Sidebar shell for all signed-in pages. */
export function Layout() {
  const [theme, setTheme] = useTheme();
  const me = useMe();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const ai = useQuery({
    queryKey: ["ai-info"],
    queryFn: () => api.get<AIInfo>("/ai"),
    staleTime: 10 * 60_000,
  });

  const logout = async () => {
    await api.post("/auth/logout").catch(() => undefined);
    qc.clear();
    void navigate({ to: "/login" });
  };

  return (
    <div className="app">
      <nav className="sidebar">
        <div className="brand">
          <span className="brand-mark">n</span> nex
        </div>
        <OpenIncidentsPill />
        {NAV.filter((n) => !("ai" in n) || ai.data?.enabled).map((n) => (
          <Link
            key={n.to}
            to={n.to}
            search={(prev: Record<string, unknown>) => ({ range: prev.range, from: prev.from, to: prev.to })}
            className="nav-link"
            activeProps={{ className: "nav-link active" }}
          >
            <span style={{ width: 16, textAlign: "center" }}>{n.icon}</span> {n.label}
          </Link>
        ))}
        {me.data?.role === "admin" && (
          <>
            <div className="nav-section">Admin</div>
            {ADMIN_NAV.map((n) => (
              <Link key={n.to} to={n.to} className="nav-link" activeProps={{ className: "nav-link active" }}>
                <span style={{ width: 16, textAlign: "center" }}>{n.icon}</span> {n.label}
              </Link>
            ))}
          </>
        )}
        <div className="sidebar-foot">
          <button className="btn" onClick={() => setTheme(theme === "dark" ? "light" : "dark")}>
            {theme === "dark" ? "☀ Light theme" : "☾ Dark theme"}
          </button>
          {me.data && (
            <>
              <span className="truncate" title={me.data.email}>
                {me.data.email}
              </span>
              <button className="btn" onClick={() => void logout()}>
                Sign out
              </button>
            </>
          )}
        </div>
      </nav>
      <main className="main">
        <Outlet />
      </main>
    </div>
  );
}

/** Page frame: title bar with the time picker, then scrollable content. */
export function Page({
  title,
  actions,
  noTime,
  children,
}: {
  title: ReactNode;
  actions?: ReactNode;
  noTime?: boolean;
  children: ReactNode;
}) {
  return (
    <>
      <header className="topbar">
        <h1>{title}</h1>
        <span className="spacer" />
        {actions}
        <CopyLinkButton />
        {!noTime && <TimeRangePicker />}
      </header>
      <div className="content">{children}</div>
    </>
  );
}
