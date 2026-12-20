// First: must run before uPlot (imported via the router) reads navigator.language.
import "./lib/intlGuard";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { ApiError, setUnauthorizedHandler } from "./api/client";
import { initTheme } from "./lib/theme";
import { router } from "./router";
import { safeRedirect } from "./lib/redirect";
import "./styles.css";

initTheme();

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 10_000,
      refetchOnWindowFocus: false,
      // Keep showing the previous data while a new time range loads.
      placeholderData: (prev: unknown) => prev,
      retry: (count, err) => !(err instanceof ApiError && err.status < 500) && count < 2,
    },
  },
});

// A 401 on any data request means the session expired: go to the login page.
setUnauthorizedHandler(() => {
  const loc = router.state.location;
  if (loc.pathname === "/login") return; // already there: late 401s must not stack redirects
  queryClient.removeQueries({ queryKey: ["me"] });
  void router.navigate({ to: "/login", search: { redirect: safeRedirect(loc.pathname + loc.searchStr) } });
});

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
);
