package alerts

import (
	"errors"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
)

func TestOneOffSilence(t *testing.T) {
	s := Silence{SilenceSpec: SilenceSpec{Service: "pay*"}, StartsAt: t0, EndsAt: t0.Add(time.Hour)}
	if err := s.validate(); err != nil {
		t.Fatal(err)
	}
	ev := notify.Event{Kind: notify.KindRule, Services: []string{"search", "payments"}, Source: "latency"}
	cases := []struct {
		at   time.Time
		want bool
	}{
		{t0.Add(-time.Second), false},
		{t0, true},
		{t0.Add(59 * time.Minute), true},
		{t0.Add(time.Hour), false},
	}
	for _, c := range cases {
		if got := s.Matches(ev, c.at); got != c.want {
			t.Errorf("at %v: %v, want %v", c.at, got, c.want)
		}
	}
	if s.Matches(notify.Event{Services: []string{"search"}}, t0) {
		t.Error("matched a different service")
	}
	if s.Matches(notify.Event{}, t0) {
		t.Error("service matcher matched an event without services")
	}
	if !s.Expired(t0.Add(time.Hour)) || s.Expired(t0) {
		t.Error("Expired")
	}
}

func TestSilenceMatchers(t *testing.T) {
	base := Silence{StartsAt: t0, EndsAt: t0.Add(time.Hour)}
	ev := notify.Event{Kind: notify.KindIncident, IncidentID: 4, Services: []string{"api"}, Source: ""}
	cases := []struct {
		spec SilenceSpec
		want bool
	}{
		{SilenceSpec{}, true}, // matches everything
		{SilenceSpec{Kind: notify.KindIncident}, true},
		{SilenceSpec{Kind: notify.KindRule}, false},
		{SilenceSpec{IncidentID: 4}, true},
		{SilenceSpec{IncidentID: 5}, false},
		{SilenceSpec{Name: "disk*"}, false},
		{SilenceSpec{Kind: notify.KindIncident, Service: "api"}, true},
	}
	for i, c := range cases {
		s := base
		s.SilenceSpec = c.spec
		if got := s.Matches(ev, t0.Add(time.Minute)); got != c.want {
			t.Errorf("%d %+v: %v, want %v", i, c.spec, got, c.want)
		}
	}
	rule := notify.Event{Kind: notify.KindRule, Source: "disk full on db-1"}
	s := base
	s.Name = "disk*"
	if !s.Matches(rule, t0) {
		t.Error("name glob")
	}
}

func TestWeeklyWindows(t *testing.T) {
	// 2026-03-02 is a Monday.
	mon := func(h, m int) time.Time { return time.Date(2026, 3, 2, h, m, 0, 0, time.UTC) }
	cases := []struct {
		name string
		w    Weekly
		at   time.Time
		want bool
	}{
		{"inside", Weekly{Days: []int{1}, Start: "02:00", End: "04:00"}, mon(3, 0), true},
		{"end is exclusive", Weekly{Days: []int{1}, Start: "02:00", End: "04:00"}, mon(4, 0), false},
		{"other day", Weekly{Days: []int{2}, Start: "02:00", End: "04:00"}, mon(3, 0), false},
		{"overnight, first part", Weekly{Days: []int{1}, Start: "22:00", End: "02:00"}, mon(23, 0), true},
		{"overnight, carries into tuesday", Weekly{Days: []int{1}, Start: "22:00", End: "02:00"}, mon(25, 0), true},
		{"overnight, tuesday after end", Weekly{Days: []int{1}, Start: "22:00", End: "02:00"}, mon(27, 0), false},
		{"overnight from sunday", Weekly{Days: []int{0}, Start: "23:00", End: "01:00"}, mon(0, 30), true},
		{"whole day", Weekly{Days: []int{1}, Start: "00:00", End: "00:00"}, mon(12, 0), true},
		{"whole day, next day", Weekly{Days: []int{1}, Start: "00:00", End: "00:00"}, mon(36, 0), false},
		// 03:00 in New York (UTC-5 in March before DST) is 08:00 UTC.
		{"time zone", Weekly{Days: []int{1}, Start: "02:00", End: "04:00", Timezone: "America/New_York"}, mon(8, 0), true},
		{"time zone, utc hour", Weekly{Days: []int{1}, Start: "02:00", End: "04:00", Timezone: "America/New_York"}, mon(3, 0), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := Silence{SilenceSpec: SilenceSpec{Weekly: &c.w}, StartsAt: mon(0, 0).AddDate(0, 0, -7)}
			if err := s.validate(); err != nil {
				t.Fatal(err)
			}
			if got := s.Active(c.at); got != c.want {
				t.Errorf("Active(%v) = %v, want %v", c.at, got, c.want)
			}
		})
	}
	// A recurring silence is bounded by its own start and end.
	s := Silence{SilenceSpec: SilenceSpec{Weekly: &Weekly{Days: []int{1}, Start: "00:00", End: "00:00"}}, StartsAt: mon(0, 0), EndsAt: mon(6, 0)}
	if err := s.validate(); err != nil {
		t.Fatal(err)
	}
	if s.Active(mon(7, 0)) || !s.Active(mon(5, 0)) {
		t.Error("bounds ignored")
	}
}

func TestSilenceValidation(t *testing.T) {
	bad := []Silence{
		{StartsAt: t0},                                // one-off without end
		{StartsAt: t0, EndsAt: t0},                    // empty range
		{StartsAt: t0, EndsAt: t0.Add(time.Hour), SilenceSpec: SilenceSpec{Kind: "log"}},
		{StartsAt: t0, SilenceSpec: SilenceSpec{Weekly: &Weekly{Days: []int{7}, Start: "01:00", End: "02:00"}}},
		{StartsAt: t0, SilenceSpec: SilenceSpec{Weekly: &Weekly{Days: []int{1}, Start: "25:00", End: "02:00"}}},
		{StartsAt: t0, SilenceSpec: SilenceSpec{Weekly: &Weekly{Days: []int{1}, Start: "01:00", End: "02:00", Timezone: "Mars/Olympus"}}},
		{StartsAt: t0, SilenceSpec: SilenceSpec{Weekly: &Weekly{Start: "01:00", End: "02:00"}}},
	}
	for i, s := range bad {
		var ve *ValidationError
		if err := s.validate(); !errors.As(err, &ve) {
			t.Errorf("%d: expected a validation error, got %v", i, err)
		}
	}
}
