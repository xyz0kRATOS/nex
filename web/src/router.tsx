import { useEffect } from "react";
import {
  createRootRoute,
  createRoute,
  createRouter,
  Navigate,
  Outlet,
  useLocation,
  useNavigate,
} from "@tanstack/react-router";
import { ApiError } from "./api/client";
import { Layout } from "./components/Layout";
import { Loading } from "./components/common";
import { useMe } from "./lib/auth";
import { safeRedirect } from "./lib/redirect";
import { LoginPage } from "./pages/Login";
import { ServicesPage } from "./pages/Services";
import { ServiceDetailPage } from "./pages/ServiceDetail";
import { LogsPage } from "./pages/Logs";
import { ErrorsPage } from "./pages/Errors";
import { TracePage, TracesPage } from "./pages/Traces";
import { MetricsPage } from "./pages/Metrics";
import { InfraPage } from "./pages/Infra";
import { EdgePage } from "./pages/Edge";
import { ServiceMapPage } from "./pages/ServiceMap";
import { IncidentPage, IncidentsPage } from "./pages/Incidents";
import { DashboardPage, DashboardsPage } from "./pages/Dashboards";
import { SLOPage, SLOsPage } from "./pages/SLOs";
import { LogMetricsPage } from "./pages/LogMetrics";
import { AskPage } from "./pages/Ask";
import { AlertsPage } from "./pages/Alerts";
import { UptimePage } from "./pages/Uptime";
import { BrowserPage } from "./pages/Browser";
import { AdminAuditPage, AdminSettingsPage, AdminTokensPage, AdminUsersPage } from "./pages/Admin";

// Search params are kept loose (Record<string, unknown>); pages parse what they use.
const looseSearch = (s: Record<string, unknown>) => s;

/** Redirects to /login when the session is missing or expired. */
function AuthGate() {
  const me = useMe();
  const loc = useLocation();
  const navigate = useNavigate();
  const unauthorized = me.error instanceof ApiError && me.error.status === 401;
  useEffect(() => {
    // Runs again while the navigation to /login settles: leave the redirect alone then.
    if (unauthorized && loc.pathname !== "/login")
      void navigate({ to: "/login", search: { redirect: safeRedirect(loc.pathname + loc.searchStr) } });
  }, [unauthorized, navigate, loc.pathname, loc.searchStr]);
  if (me.isPending) return <Loading label="Starting" />;
  if (unauthorized) return null;
  return <Layout />;
}

const rootRoute = createRootRoute({ component: () => <Outlet /> });

const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/login",
  component: LoginPage,
  validateSearch: looseSearch,
});

const appRoute = createRoute({ getParentRoute: () => rootRoute, id: "app", component: AuthGate });

const page = (path: string, component: () => React.ReactElement) =>
  createRoute({ getParentRoute: () => appRoute, path, component, validateSearch: looseSearch });

const routeTree = rootRoute.addChildren([
  loginRoute,
  appRoute.addChildren([
    createRoute({ getParentRoute: () => appRoute, path: "/", component: () => <Navigate to="/services" /> }),
    page("/incidents", IncidentsPage),
    page("/incidents/$id", IncidentPage),
    page("/ask", AskPage),
    page("/alerts", AlertsPage),
    page("/uptime", UptimePage),
    page("/services", ServicesPage),
    page("/services/$name", ServiceDetailPage),
    page("/logs", LogsPage),
    page("/errors", ErrorsPage),
    page("/browser", BrowserPage),
    page("/traces", TracesPage),
    page("/traces/$id", TracePage),
    page("/metrics", MetricsPage),
    page("/infra", InfraPage),
    page("/dependencies", EdgePage),
    page("/map", ServiceMapPage),
    page("/dashboards", DashboardsPage),
    page("/dashboards/$id", DashboardPage),
    page("/slos", SLOsPage),
    page("/slos/$id", SLOPage),
    page("/log-metrics", LogMetricsPage),
    page("/admin/users", AdminUsersPage),
    page("/admin/tokens", AdminTokensPage),
    page("/admin/audit", AdminAuditPage),
    page("/admin/settings", AdminSettingsPage),
  ]),
]);

export const router = createRouter({ routeTree, defaultPreload: false });

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
