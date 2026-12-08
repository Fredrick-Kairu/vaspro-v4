package domain_test

import (
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestParseRunAt(t *testing.T) {
	for _, ok := range []string{"21:30", "00:00", "23:59"} {
		if _, err := domain.ParseRunAt(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "24:00", "21:60", "9:30", "21:3", "21.30", "21:30Z", " 21:30"} {
		if _, err := domain.ParseRunAt(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestNextRun(t *testing.T) {
	at, _ := domain.ParseRunAt("21:30")
	for now, want := range map[string]string{
		"2026-11-30T10:00:00Z":      "2026-11-30T21:30:00Z",
		"2026-11-30T21:30:00Z":      "2026-11-30T21:30:00Z",
		"2026-11-30T21:30:01Z":      "2026-12-01T21:30:00Z",
		"2026-12-31T23:00:00Z":      "2027-01-01T21:30:00Z",
		"2026-11-30T23:00:00+03:00": "2026-11-30T21:30:00Z",
	} {
		n, _ := time.Parse(time.RFC3339, now)
		w, _ := time.Parse(time.RFC3339, want)
		if got := domain.NextRun(n, at); !got.Equal(w) {
			t.Errorf("after %s: %s, want %s", now, got.Format(time.RFC3339), want)
		}
	}
}
