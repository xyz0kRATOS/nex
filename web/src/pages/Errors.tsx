import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import type { ErrorGroup, ServiceSummary } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel } from "../components/common";
import { apiRange } from "../lib/time";
import { fmtAgo, fmtNum } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";

function sevLabel(n: number): string {
  if (n >= 21) return "FATAL";
  if (n >= 17) return "ERROR";
  return "WARN";
}

export function ErrorsPage() {
  const { range, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const service = typeof search.service === "string" ? search.service : "";
  const r = apiRange(range);
  const errors = useQuery({
    queryKey: ["errors", service, r],
    queryFn: () => api.get<{ errors: ErrorGroup[] }>("/errors", { ...r, service, limit: 100 }),
    refetchInterval,
  });
  const services = useQuery({
    queryKey: ["services", r],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", r),
  });

  return (
    <Page title="Errors">
      <div className="toolbar">
        <select
          className="select"
          value={service}
          onChange={(e) => setSearch({ service: e.target.value || undefined })}
        >
          <option value="">All services</option>
          {services.data?.services.map((s) => (
            <option key={s.name} value={s.name}>
              {s.name}
            </option>
          ))}
        </select>
        <span className="help">
          Warning-and-above log messages grouped by signature: ids, numbers, IPs and quoted values are
          ignored, so repeats of one problem count together.
        </span>
      </div>
      <Panel title="Error signatures" bodyClass="">
        {errors.isPending ? (
          <Loading />
        ) : errors.error ? (
          <ErrorBox error={errors.error} />
        ) : !errors.data.errors.length ? (
          <Empty>No warnings or errors in this range.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th className="num">Count</th>
                <th>Level</th>
                <th>Service</th>
                <th>Message pattern</th>
                <th className="num">First seen</th>
                <th className="num">Last seen</th>
              </tr>
            </thead>
            <tbody>
              {errors.data.errors.map((e) => (
                <tr key={e.service + e.fingerprint}>
                  <td className="num">{fmtNum(e.count)}</td>
                  <td>
                    <span className={`badge sev-${sevLabel(e.severity_number)}`}>
                      {sevLabel(e.severity_number)}
                    </span>
                  </td>
                  <td className="mono">{e.service}</td>
                  <td>
                    <Link
                      className="mono"
                      to="/logs"
                      search={(p: Record<string, unknown>) => ({
                        range: p.range,
                        from: p.from,
                        to: p.to,
                        q: `service:${e.service} fp:${e.fingerprint}`,
                      })}
                    >
                      {e.template || "(pattern not flushed yet)"}
                    </Link>
                  </td>
                  <td className="num faint nowrap">{fmtAgo(e.first_seen)}</td>
                  <td className="num faint nowrap">{fmtAgo(e.last_seen)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </Page>
  );
}
