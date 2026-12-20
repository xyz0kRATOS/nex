package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// The SQLite backend implements the whole telemetry interface.
var _ store.TelemetryStore = (*Store)(nil)

// Events implements store.EventReader.
func (s *Store) Events(ctx context.Context, q store.EventQuery) ([]store.EventRow, error) {
	where, args := "ts >= ? AND ts <= ?", []any{q.From.UnixNano(), q.To.UnixNano()}
	if q.Service != "" {
		where += " AND service = ?"
		args = append(args, q.Service)
	}
	args = append(args, q.Limit)
	rs, err := s.Meta.QueryContext(ctx, "SELECT ts, kind, service, resource_id, title, attrs FROM events WHERE "+where+" ORDER BY ts DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []store.EventRow
	for rs.Next() {
		var ev store.EventRow
		var attrs sql.NullString
		if err := rs.Scan(&ev.TS, &ev.Kind, &ev.Service, &ev.ResourceID, &ev.Title, &attrs); err != nil {
			return nil, err
		}
		ev.Attrs = attrs.String
		out = append(out, ev)
	}
	return out, rs.Err()
}

// PruneEvents implements store.Maintenance.
func (s *Store) PruneEvents(ctx context.Context, before int64) error {
	_, err := s.Meta.ExecContext(ctx, "DELETE FROM events WHERE ts < ?", before)
	return err
}

func (s *Store) parts(kind store.Kind) (*Partitions, error) {
	switch kind {
	case store.KindLogs:
		return s.Logs, nil
	case store.KindSpans:
		return s.Spans, nil
	case store.KindPoints:
		return s.Metrics, nil
	case store.KindRollup1m:
		return s.Roll1m, nil
	case store.KindRollup1h:
		return s.Roll1h, nil
	}
	return nil, fmt.Errorf("unknown data kind %d", kind)
}

// Oldest implements store.Maintenance: the start of the oldest partition.
func (s *Store) Oldest(kind store.Kind) (time.Time, bool) {
	p, err := s.parts(kind)
	if err != nil {
		return time.Time{}, false
	}
	all := p.All()
	if len(all) == 0 {
		return time.Time{}, false
	}
	return all[0].Start(), true
}

// DropExpired implements store.Maintenance: whole partitions are deleted,
// so retention never runs DELETE + VACUUM.
func (s *Store) DropExpired(_ context.Context, kind store.Kind, cutoff time.Time) ([]time.Time, error) {
	p, err := s.parts(kind)
	if err != nil {
		return nil, err
	}
	keys, err := p.Drop(cutoff)
	out := make([]time.Time, len(keys))
	for i, k := range keys {
		out[i] = k.Start()
	}
	return out, err
}
