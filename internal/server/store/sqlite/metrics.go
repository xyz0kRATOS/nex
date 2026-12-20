package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// idChunk bounds IN (...) lists.
const idChunk = 500

// Resources implements store.Dimensions.
func (s *Store) Resources(ctx context.Context, ids []int64) (map[int64]store.ResourceInfo, error) {
	out := map[int64]store.ResourceInfo{}
	for _, chunk := range chunks(idArgs(ids), idChunk) {
		rows, err := s.Meta.QueryContext(ctx, `SELECT id, service, namespace, host, container_id, container_name FROM resources WHERE id IN (`+placeholders(len(chunk))+`)`, chunk...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var r store.ResourceInfo
			if err := rows.Scan(&id, &r.Service, &r.Namespace, &r.Host, &r.ContainerID, &r.ContainerName); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = r
		}
		rows.Close()
	}
	return out, nil
}

// ResourceIDs implements store.Dimensions.
func (s *Store) ResourceIDs(ctx context.Context, hosts, containers []string) ([]int64, error) {
	var where []string
	var args []any
	if len(hosts) > 0 {
		where = append(where, "("+likeAny("host", hosts, &args)+")")
	}
	if len(containers) > 0 {
		where = append(where, "("+likeAny("container_name", containers, &args)+")")
	}
	rows, err := s.Meta.QueryContext(ctx, "SELECT id FROM resources WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ServicesWithResourceAttr implements store.Dimensions. Resource attributes
// are stored as a JSON object, so this is a substring match on the encoded
// pair.
func (s *Store) ServicesWithResourceAttr(ctx context.Context, key, value string) ([]string, error) {
	k, _ := json.Marshal(key)
	v, _ := json.Marshal(value)
	rs, err := s.Meta.QueryContext(ctx, `SELECT DISTINCT service FROM resources WHERE attrs LIKE ? ESCAPE '\' ORDER BY service`,
		"%"+likeEscape(string(k))+":"+likeEscape(string(v))+"%")
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []string{}
	for rs.Next() {
		var svc string
		if err := rs.Scan(&svc); err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, rs.Err()
}

// likeEscape escapes LIKE wildcards (escape char \).
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// FindSeries implements store.MetricReader.
func (s *Store) FindSeries(ctx context.Context, f store.SeriesFilter) ([]store.SeriesInfo, error) {
	if len(f.Names) == 0 {
		return nil, nil
	}
	where := "name IN (" + placeholders(len(f.Names)) + ")"
	args := make([]any, 0, len(f.Names)+2)
	for _, n := range f.Names {
		args = append(args, n)
	}
	if f.SeenSince != 0 {
		where += " AND last_seen >= ?"
		args = append(args, f.SeenSince)
	}
	if f.Service != "" {
		where += " AND service = ?"
		args = append(args, f.Service)
	}
	rs, err := s.Meta.QueryContext(ctx, "SELECT id, name, type, temporality, monotonic, unit, resource_id, service, labels FROM metric_series WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []store.SeriesInfo
	for rs.Next() {
		var si store.SeriesInfo
		var labels string
		if err := rs.Scan(&si.ID, &si.Name, &si.Type, &si.Temporality, &si.Monotonic, &si.Unit, &si.ResourceID, &si.Service, &labels); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(labels), &si.Labels)
		if si.Labels == nil {
			si.Labels = map[string]string{}
		}
		out = append(out, si)
	}
	return out, rs.Err()
}

// MetricNames implements store.MetricReader.
func (s *Store) MetricNames(ctx context.Context, service string) ([]store.MetricFamily, error) {
	where, args := "", []any{}
	if service != "" {
		where, args = "WHERE service = ?", append(args, service)
	}
	rs, err := s.Meta.QueryContext(ctx, "SELECT name, type, unit, group_concat(DISTINCT service) FROM metric_series "+where+" GROUP BY name, type, unit ORDER BY name", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []store.MetricFamily
	for rs.Next() {
		var m store.MetricFamily
		var svcs sql.NullString
		if err := rs.Scan(&m.Name, &m.Type, &m.Unit, &svcs); err != nil {
			return nil, err
		}
		m.Services = strings.Split(svcs.String, ",")
		out = append(out, m)
	}
	return out, rs.Err()
}

// MetricCatalog implements store.MetricReader.
func (s *Store) MetricCatalog(ctx context.Context) ([]store.MetricFamily, error) {
	rs, err := s.Meta.QueryContext(ctx, "SELECT name, type, max(monotonic), max(unit) FROM metric_series GROUP BY name, type ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []store.MetricFamily
	for rs.Next() {
		var m store.MetricFamily
		if err := rs.Scan(&m.Name, &m.Type, &m.Monotonic, &m.Unit); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rs.Err()
}

// ScanPoints implements store.MetricReader.
func (s *Store) ScanPoints(ctx context.Context, q store.PointQuery, fn func(store.PointRow) error) error {
	order := ""
	if q.Ordered {
		order = " ORDER BY ts"
	}
	ids := idArgs(q.SeriesIDs)
	for _, k := range s.Metrics.Keys(time.UnixMilli(q.From), time.UnixMilli(q.To)) {
		for _, chunk := range chunks(ids, idChunk) {
			stmt := "SELECT series_id, ts, value FROM points WHERE series_id IN (" + placeholders(len(chunk)) + ") AND ts >= ? AND ts < ?" + order
			args := append(append(make([]any, 0, len(chunk)+2), chunk...), q.From, q.To)
			err := withPartition(ctx, s.Metrics, k, func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, stmt, args...)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var p store.PointRow
					if err := rs.Scan(&p.SeriesID, &p.TS, &p.Value); err != nil {
						return err
					}
					if err := fn(p); err != nil {
						return err
					}
				}
				return rs.Err()
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// ScanHistograms implements store.MetricReader.
func (s *Store) ScanHistograms(ctx context.Context, q store.PointQuery, fn func(store.HistRow) error) error {
	order := ""
	if q.Ordered {
		order = " ORDER BY ts"
	}
	ids := idArgs(q.SeriesIDs)
	for _, k := range s.Metrics.Keys(time.UnixMilli(q.From), time.UnixMilli(q.To)) {
		for _, chunk := range chunks(ids, idChunk) {
			stmt := "SELECT series_id, ts, count, sum, bounds, counts FROM hist_points WHERE series_id IN (" + placeholders(len(chunk)) + ") AND ts >= ? AND ts < ?" + order
			args := append(append(make([]any, 0, len(chunk)+2), chunk...), q.From, q.To)
			err := withPartition(ctx, s.Metrics, k, func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, stmt, args...)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var h store.HistRow
					if err := rs.Scan(&h.SeriesID, &h.TS, &h.Count, &h.Sum, &h.Bounds, &h.Counts); err != nil {
						return err
					}
					if err := fn(h); err != nil {
						return err
					}
				}
				return rs.Err()
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// HistogramBounds implements store.MetricReader.
func (s *Store) HistogramBounds(ctx context.Context, seriesIDs []int64, from, to int64) (map[int64][]float64, error) {
	out := map[int64][]float64{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	ids := idArgs(seriesIDs)
	keys := s.Metrics.Keys(time.UnixMilli(from), time.UnixMilli(to))
	for i := len(keys) - 1; i >= 0 && len(out) < len(seriesIDs); i-- {
		for _, chunk := range chunks(ids, idChunk) {
			err := withPartition(ctx, s.Metrics, keys[i], func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, "SELECT series_id, max(ts), bounds FROM hist_points WHERE series_id IN ("+placeholders(len(chunk))+") GROUP BY series_id", chunk...)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var id, ts int64
					var bj string
					if err := rs.Scan(&id, &ts, &bj); err != nil {
						return err
					}
					if _, done := out[id]; done {
						continue
					}
					var bounds []float64
					if json.Unmarshal([]byte(bj), &bounds) != nil {
						continue
					}
					out[id] = bounds
				}
				return rs.Err()
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
