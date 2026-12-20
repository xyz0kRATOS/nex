import { useNavigate, useSearch } from "@tanstack/react-router";
import { useCallback, useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { api } from "../api/client";
import type { DeployCheck, NexEvent } from "../api/types";
import { eventMarkers, type Marker } from "./markers";
import { parseRange, type TimeRange } from "./time";
import { useRefetchInterval } from "./refresh";

/** Loosely-typed search params of the current route. */
export function useSearchParams(): Record<string, unknown> {
  return useSearch({ strict: false }) as Record<string, unknown>;
}

/** The page's time range from the URL, a setter, and the refetch interval. */
export function useRange(): {
  range: TimeRange;
  setRange: (r: TimeRange) => void;
  refetchInterval: number | false;
} {
  const search = useSearchParams();
  const navigate = useNavigate();
  const key = `${search.range ?? ""}|${search.from ?? ""}|${search.to ?? ""}`;
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const range = useMemo(() => parseRange(search), [key]);
  const setRange = useCallback(
    (r: TimeRange) =>
      void navigate({
        to: ".",
        search: (prev: Record<string, unknown>) => ({ ...prev, range: r.range, from: r.from, to: r.to }),
      } as never),
    [navigate],
  );
  const refetchInterval = useRefetchInterval(range.range !== undefined);
  return { range, setRange, refetchInterval };
}

/** Update some search params of the current route, keeping the others. */
export function useSetSearch() {
  const navigate = useNavigate();
  return useCallback(
    (patch: Record<string, unknown>, replace = false) =>
      void navigate({
        to: ".",
        replace,
        search: (prev: Record<string, unknown>) => ({ ...prev, ...patch }),
      } as never),
    [navigate],
  );
}

/** Chart markers for events (deploys by default) in a range, optionally for one service. */
export function useEventMarkers(
  r: { from: string; to: string },
  opts: { service?: string; kinds?: string[]; checks?: DeployCheck[]; refetchInterval?: number | false } = {},
): Marker[] {
  const { service, kinds, checks, refetchInterval } = opts;
  const events = useQuery({
    queryKey: ["events", service ?? "", r],
    queryFn: () => api.get<{ events: NexEvent[] }>("/events", { ...r, service }),
    refetchInterval: refetchInterval ?? false,
  });
  const kindKey = (kinds ?? ["deploy"]).join(",");
  return useMemo(
    () => eventMarkers(events.data?.events ?? [], kindKey.split(","), checks),
    [events.data, kindKey, checks],
  );
}
