package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// TestSendWindow: when a promotional message may go (ROADMAP Phase 7:
// send windows across midnight and in each time zone). Inside the window
// it goes now; outside, at the window's next opening. Transactional
// messages ignore windows.
func TestSendWindow(t *testing.T) {
	nairobi, la := zone(t, "Africa/Nairobi"), zone(t, "America/Los_Angeles")
	day := domain.SendWindow{Start: "08:00", End: "20:00"}
	night := domain.SendWindow{Start: "20:00", End: "06:00"} // across midnight
	at := func(loc *time.Location, d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, loc) }
	cases := []struct {
		name   string
		w      domain.SendWindow
		loc    *time.Location
		now    time.Time
		inside bool
		next   time.Time
	}{
		{"Nairobi at noon: inside", day, nairobi, at(nairobi, 24, 12, 0), true, at(nairobi, 24, 12, 0)},
		{"exactly at the opening: inside", day, nairobi, at(nairobi, 24, 8, 0), true, at(nairobi, 24, 8, 0)},
		{"a minute before: the opening", day, nairobi, at(nairobi, 24, 7, 59), false, at(nairobi, 24, 8, 0)},
		{"exactly at the close: tomorrow's opening", day, nairobi, at(nairobi, 24, 20, 0), false, at(nairobi, 25, 8, 0)},
		{"late evening: tomorrow", day, nairobi, at(nairobi, 24, 23, 30), false, at(nairobi, 25, 8, 0)},
		{"after midnight: this morning", day, nairobi, at(nairobi, 25, 0, 30), false, at(nairobi, 25, 8, 0)},
		{"the same instant judged in UTC is Nairobi's 21:00", day, nairobi, time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC), false, at(nairobi, 25, 8, 0)},
		{"the same instant in Los Angeles is 10:00: inside", day, la, time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC), true, time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC)},
		{"across midnight, 23:00: inside", night, nairobi, at(nairobi, 24, 23, 0), true, at(nairobi, 24, 23, 0)},
		{"across midnight, 03:00: inside", night, nairobi, at(nairobi, 25, 3, 0), true, at(nairobi, 25, 3, 0)},
		{"across midnight, 06:00: tonight", night, nairobi, at(nairobi, 25, 6, 0), false, at(nairobi, 25, 20, 0)},
		{"across midnight, noon: tonight", night, nairobi, at(nairobi, 25, 12, 0), false, at(nairobi, 25, 20, 0)},
		{"across a DST change: the local opening", day, la, time.Date(2026, 11, 1, 7, 30, 0, 0, la), false, time.Date(2026, 11, 1, 8, 0, 0, 0, la)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next, inside, err := domain.NextSendTime(tc.w, tc.loc, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if inside != tc.inside || !next.Equal(tc.next) {
				t.Fatalf("NextSendTime = %s (inside %v), want %s (inside %v)", next, inside, tc.next, tc.inside)
			}
		})
	}
	for name, w := range map[string]domain.SendWindow{
		"no start":        {End: "20:00"},
		"not a time":      {Start: "8am", End: "20:00"},
		"25 o'clock":      {Start: "25:00", End: "20:00"},
		"an empty window": {Start: "08:00", End: "08:00"},
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			if _, _, err := domain.NextSendTime(w, nairobi, at(nairobi, 24, 12, 0)); !errors.Is(err, domain.ErrInvalidWindow) {
				t.Fatalf("NextSendTime = %v, want ErrInvalidWindow", err)
			}
		})
	}
}

// TestWindowDecision: what happens to a message given its purpose, the
// time and what the request chose for outside the window.
func TestWindowDecision(t *testing.T) {
	nairobi := zone(t, "Africa/Nairobi")
	w := domain.SendWindow{Start: "08:00", End: "20:00"}
	night := time.Date(2026, 11, 24, 22, 0, 0, 0, nairobi)
	morning := time.Date(2026, 11, 25, 8, 0, 0, 0, nairobi)
	noon := time.Date(2026, 11, 24, 12, 0, 0, 0, nairobi)
	cases := []struct {
		name    string
		purpose domain.Purpose
		now     time.Time
		outside domain.OutsideWindow
		want    domain.WindowDecision
	}{
		{"transactional at night goes now", domain.Transactional, night, domain.OutsideQueue, domain.WindowDecision{}},
		{"promotional at noon goes now", domain.Promotional, noon, domain.OutsideQueue, domain.WindowDecision{}},
		{"promotional at night is queued for the morning", domain.Promotional, night, domain.OutsideQueue, domain.WindowDecision{SendAfter: morning}},
		{"promotional at night, refusal chosen", domain.Promotional, night, domain.OutsideReject, domain.WindowDecision{Refused: true}},
		{"refusal chosen but inside: goes now", domain.Promotional, noon, domain.OutsideReject, domain.WindowDecision{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := domain.DecideWindow(tc.purpose, w, nairobi, tc.now, tc.outside)
			if err != nil || got.Refused != tc.want.Refused || !got.SendAfter.Equal(tc.want.SendAfter) {
				t.Fatalf("DecideWindow = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	if _, err := domain.DecideWindow("marketing", w, nairobi, noon, domain.OutsideQueue); !errors.Is(err, domain.ErrInvalidWindow) {
		t.Errorf("an unknown purpose: %v", err)
	}
	if _, err := domain.DecideWindow(domain.Promotional, w, nairobi, noon, "drop"); !errors.Is(err, domain.ErrInvalidWindow) {
		t.Errorf("an unknown choice: %v", err)
	}
}
