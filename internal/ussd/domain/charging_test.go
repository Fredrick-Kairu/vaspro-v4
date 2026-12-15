package domain_test

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// TestLowBalanceLevel (task 11.7): N days of the last 7 complete days'
// average tokens, to 6 places, rounded up so the warning is never late.
func TestLowBalanceLevel(t *testing.T) {
	for _, c := range []struct {
		name   string
		tokens string
		days   int
		want   string
	}{
		{"a week of 70 tokens, 3 days: 30", "70", 3, "30"},
		{"mixed network rates", "17.5", 3, "7.5"},
		{"a third rounds up", "10", 1, "1.428572"},
		{"no use: no level", "0", 3, "0"},
		{"no days: no level", "70", 0, "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := domain.LowBalanceLevel(decimal.RequireFromString(c.tokens), c.days); !got.Equal(decimal.RequireFromString(c.want)) {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}

// TestLowBalanceWindow: the 7 complete days before today in the
// country's zone; today is left out.
func TestLowBalanceWindow(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	// 15 Dec 2026 at 22:30 UTC is already 16 Dec in Nairobi.
	since, until := domain.LowBalanceWindow(time.Date(2026, 12, 15, 22, 30, 0, 0, time.UTC), nairobi)
	if since.Format(time.DateOnly) != "2026-12-09" || until.Format(time.DateOnly) != "2026-12-16" {
		t.Fatalf("%s to %s", since.Format(time.DateOnly), until.Format(time.DateOnly))
	}
}
