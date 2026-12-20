package alerts

import (
	"errors"
	"fmt"
	"slices"
	"time"
	_ "time/tzdata" // weekly windows need zone data even where the OS has none (distroless)

	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// parseClock parses HH:MM into minutes of the day.
func parseClock(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// compile parses the window's fields.
func (w *Weekly) compile() error {
	var errs []error
	var err error
	if w.start, err = parseClock(w.Start); err != nil {
		errs = append(errs, fmt.Errorf("weekly.start: %w", err))
	}
	if w.end, err = parseClock(w.End); err != nil {
		errs = append(errs, fmt.Errorf("weekly.end: %w", err))
	}
	if w.loc, err = time.LoadLocation(w.Timezone); err != nil {
		errs = append(errs, fmt.Errorf("weekly.timezone: unknown time zone %q", w.Timezone))
	}
	if len(w.Days) == 0 {
		errs = append(errs, errors.New("weekly.days: at least one day (0 = Sunday ... 6 = Saturday)"))
	}
	w.days = [7]bool{}
	for _, d := range w.Days {
		if d < 0 || d > 6 {
			errs = append(errs, fmt.Errorf("weekly.days: %d is not 0-6", d))
			continue
		}
		w.days[d] = true
	}
	slices.Sort(w.Days)
	w.Days = slices.Compact(w.Days)
	return errors.Join(errs...)
}

// contains reports whether t falls inside the weekly window. The window
// opens on each listed day at Start; when End <= Start it closes the next
// day.
func (w *Weekly) contains(t time.Time) bool {
	if w.loc == nil {
		if w.compile() != nil {
			return false
		}
	}
	lt := t.In(w.loc)
	day := int(lt.Weekday())
	prev := (day + 6) % 7
	m := lt.Hour()*60 + lt.Minute()
	switch {
	case w.start < w.end:
		return w.days[day] && m >= w.start && m < w.end
	case w.start == w.end: // whole day from Start to Start the next day
		return (w.days[day] && m >= w.start) || (w.days[prev] && m < w.start)
	default: // crosses midnight
		return (w.days[day] && m >= w.start) || (w.days[prev] && m < w.end)
	}
}

// validate checks a silence before it is stored.
func (s *Silence) validate() error {
	var errs []error
	if len(s.Comment) > 500 {
		errs = append(errs, errors.New("comment: at most 500 characters"))
	}
	switch s.Kind {
	case "", notify.KindIncident, notify.KindRule, notify.KindUptime:
	default:
		errs = append(errs, errors.New("kind: must be incident, rule or uptime"))
	}
	if len(s.Service) > 200 || len(s.Name) > 200 {
		errs = append(errs, errors.New("service, name: at most 200 characters"))
	}
	if s.IncidentID < 0 {
		errs = append(errs, errors.New("incident_id: must be positive"))
	}
	if s.StartsAt.IsZero() {
		errs = append(errs, errors.New("starts_at: required"))
	}
	if s.Weekly != nil {
		if err := s.Weekly.compile(); err != nil {
			errs = append(errs, err)
		}
	} else if s.EndsAt.IsZero() {
		errs = append(errs, errors.New("ends_at: required (only recurring silences may be open-ended)"))
	}
	if !s.EndsAt.IsZero() && !s.EndsAt.After(s.StartsAt) {
		errs = append(errs, errors.New("ends_at: must be after starts_at"))
	}
	if err := errors.Join(errs...); err != nil {
		return &ValidationError{err}
	}
	return nil
}

// Active reports whether the silence mutes at time t.
func (s *Silence) Active(t time.Time) bool {
	if t.Before(s.StartsAt) || (!s.EndsAt.IsZero() && !t.Before(s.EndsAt)) {
		return false
	}
	return s.Weekly == nil || s.Weekly.contains(t)
}

// Expired reports whether the silence can never be active again after t.
func (s *Silence) Expired(t time.Time) bool {
	return !s.EndsAt.IsZero() && !t.Before(s.EndsAt)
}

// Matches reports whether the silence mutes ev at time t.
func (s *Silence) Matches(ev notify.Event, t time.Time) bool {
	if !s.Active(t) {
		return false
	}
	if s.Kind != "" && s.Kind != ev.Kind {
		return false
	}
	if s.IncidentID != 0 && s.IncidentID != ev.IncidentID {
		return false
	}
	if s.Name != "" && !query.Glob(s.Name, ev.Source) {
		return false
	}
	if s.Service != "" && !slices.ContainsFunc(ev.Services, func(svc string) bool { return query.Glob(s.Service, svc) }) {
		return false
	}
	return true
}
