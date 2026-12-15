package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
)

// TestReviewAlert walks a wallet's alert through every cause (task
// 11.7): the low-balance level's crossing and hysteresis, empty, and the
// hourly throttle of each event.
func TestReviewAlert(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := t0.Add(-d); return &v }
	armed := func(level int64) domain.Alert { return domain.Alert{Level: level, LowArmed: true} }
	cases := []struct {
		name      string
		in        domain.Alert
		available int64
		cause     domain.AlertCause
		want      domain.Alert
		low, emp  bool
	}{
		{"no level, tokens left: nothing", domain.Alert{LowArmed: true}, 5, domain.AlertLowered,
			domain.Alert{State: domain.AlertNone, LowArmed: true}, false, false},
		{"a level cleared: armed again for the next", domain.Alert{State: domain.AlertLow}, 5, domain.AlertLevelSet,
			domain.Alert{State: domain.AlertNone, LowArmed: true}, false, false},
		{"above the level: nothing", armed(10), 11, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertNone, LowArmed: true}, false, false},
		{"at the level: not below it", armed(10), 10, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertNone, LowArmed: true}, false, false},
		{"crossing below: once, disarmed", armed(10), 9, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertLow, LowArmed: false, LastLow: &t0}, true, false},
		{"still below, disarmed: no second event", domain.Alert{Level: 10, State: domain.AlertLow, LastLow: at(2 * time.Hour)}, 5, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertLow, LastLow: at(2 * time.Hour)}, false, false},
		{"back at the level, not above: still disarmed", domain.Alert{Level: 10, State: domain.AlertLow}, 10, domain.AlertRaised,
			domain.Alert{Level: 10, State: domain.AlertNone}, false, false},
		{"above it: re-armed", domain.Alert{Level: 10, State: domain.AlertLow}, 11, domain.AlertRaised,
			domain.Alert{Level: 10, State: domain.AlertNone, LowArmed: true}, false, false},
		{"re-armed and crossing within the hour: disarmed, throttled", domain.Alert{Level: 10, LowArmed: true, LastLow: at(59 * time.Minute)}, 9, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertLow, LastLow: at(59 * time.Minute)}, false, false},
		{"crossing an hour on: sent", domain.Alert{Level: 10, LowArmed: true, LastLow: at(time.Hour)}, 9, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertLow, LastLow: &t0}, true, false},
		{"a level set above what's left: sent", armed(10), 4, domain.AlertLevelSet,
			domain.Alert{Level: 10, State: domain.AlertLow, LastLow: &t0}, true, false},
		{"reaching 0: empty", domain.Alert{LowArmed: true}, 0, domain.AlertLowered,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: &t0}, false, true},
		{"reaching 0 past the level: both", armed(10), 0, domain.AlertLowered,
			domain.Alert{Level: 10, State: domain.AlertEmpty, LastLow: &t0, LastEmpty: &t0}, true, true},
		{"a refused hold with tokens left: empty", domain.Alert{LowArmed: true}, 3, domain.AlertRefused,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: &t0}, false, true},
		{"refused again within the hour: throttled", domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(30 * time.Minute)}, 3, domain.AlertRefused,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(30 * time.Minute)}, false, false},
		{"refused again an hour on: sent", domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(time.Hour)}, 3, domain.AlertRefused,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: &t0}, false, true},
		{"empty stays empty while lowered", domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(2 * time.Hour)}, 3, domain.AlertLowered,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(2 * time.Hour)}, false, false},
		{"a level set keeps empty", domain.Alert{State: domain.AlertEmpty, LowArmed: true}, 3, domain.AlertLevelSet,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true}, false, false},
		{"raised with tokens: empty clears", domain.Alert{State: domain.AlertEmpty, LowArmed: true}, 3, domain.AlertRaised,
			domain.Alert{State: domain.AlertNone, LowArmed: true}, false, false},
		{"raised but still 0: empty stays, no event", domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(2 * time.Hour)}, 0, domain.AlertRaised,
			domain.Alert{State: domain.AlertEmpty, LowArmed: true, LastEmpty: at(2 * time.Hour)}, false, false},
		{"raised out of empty, below the level: low, no event (disarmed)", domain.Alert{Level: 10, State: domain.AlertEmpty}, 3, domain.AlertRaised,
			domain.Alert{Level: 10, State: domain.AlertLow}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, low, emp := domain.ReviewAlert(c.in, c.available, c.cause, t0)
			if !sameAlert(got, c.want) || low != c.low || emp != c.emp {
				t.Fatalf("got %+v low=%v empty=%v, want %+v low=%v empty=%v", got, low, emp, c.want, c.low, c.emp)
			}
		})
	}
}

func sameAlert(a, b domain.Alert) bool {
	same := func(x, y *time.Time) bool { return (x == nil) == (y == nil) && (x == nil || x.Equal(*y)) }
	return a.Level == b.Level && a.State == b.State && a.LowArmed == b.LowArmed && same(a.LastLow, b.LastLow) && same(a.LastEmpty, b.LastEmpty)
}

// TestCaptureLate: an expired token hold is captured late when the
// wallet covers it, and left for an uncollected charge when it doesn't.
func TestCaptureLate(t *testing.T) {
	expired := domain.Hold{Status: domain.HoldExpired, Amount: 1_000_000, Settled: true}
	cases := []struct {
		name     string
		hold     domain.Hold
		used, av int64
		want     domain.HoldChange
		covered  bool
		err      error
	}{
		{"covered: captured, held again, unsettled", expired, 1_000_000, 1_000_000,
			domain.HoldChange{Status: domain.HoldCaptured, Captured: 1_000_000, Release: -1_000_000}, true, nil},
		{"part of it", expired, 400_000, 500_000,
			domain.HoldChange{Status: domain.HoldCaptured, Captured: 400_000, Release: -400_000}, true, nil},
		{"not covered: unchanged", expired, 1_000_000, 999_999, domain.HoldChange{Replay: true}, false, nil},
		{"more than the hold", expired, 1_000_001, 5_000_000, domain.HoldChange{}, false, domain.ErrHoldState},
		{"nothing used", expired, 0, 5_000_000, domain.HoldChange{}, false, domain.ErrInvalidHold},
		{"an active hold isn't late", domain.Hold{Status: domain.HoldActive, Amount: 1_000_000}, 1, 5_000_000, domain.HoldChange{}, false, domain.ErrHoldState},
		{"a released hold can't be charged", domain.Hold{Status: domain.HoldReleased, Amount: 1_000_000, Settled: true}, 1, 5_000_000, domain.HoldChange{}, false, domain.ErrHoldState},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, covered, err := domain.CaptureLate(c.hold, c.used, c.av)
			if !errors.Is(err, c.err) || (c.err == nil && (got != c.want || covered != c.covered)) {
				t.Fatalf("got %+v covered=%v err=%v, want %+v covered=%v err=%v", got, covered, err, c.want, c.covered, c.err)
			}
		})
	}
}
