package domain_test

import (
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
)

func TestAddWorkingDays(t *testing.T) {
	nbi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, nbi) } // 7 Dec 2026 is a Monday
	cases := []struct {
		name string
		from time.Time
		days int
		want time.Time
	}{
		{"Monday plus 3 is Thursday", at(7, 10), 3, at(10, 10)},
		{"Thursday plus 2 skips the weekend", at(10, 10), 2, at(14, 10)},
		{"Friday plus 1 is Monday", at(11, 10), 1, at(14, 10)},
		{"Friday plus 5 is the next Friday", at(11, 10), 5, at(18, 10)},
		{"Saturday counts from Monday's start", at(12, 14), 1, at(15, 0)},
		{"Sunday counts from Monday's start", at(13, 23), 2, at(16, 0)},
		{"Monday plus 10 is two weeks on", at(7, 9), 10, at(21, 9)},
		{"zero days is now", at(9, 9), 0, at(9, 9)},
		{"late Friday night stays Friday's", at(11, 23), 1, at(14, 23)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := domain.AddWorkingDays(c.from.UTC(), c.days, nbi); !got.Equal(c.want) {
				t.Fatalf("got %s, want %s", got.In(nbi), c.want)
			}
		})
	}
	// 21:30 UTC on Friday is 00:30 Saturday in Nairobi: a weekend start.
	if got := domain.AddWorkingDays(time.Date(2026, 12, 11, 21, 30, 0, 0, time.UTC), 1, nbi); !got.Equal(at(15, 0)) {
		t.Fatalf("Friday evening in UTC, Saturday in Nairobi: got %s", got.In(nbi))
	}
}

func TestPhase(t *testing.T) {
	cases := []struct {
		state domain.State
		kind  domain.Kind
		want  domain.Phase
	}{
		{submitted, shortcode, domain.PhaseSourcing},
		{sourcing, ussd, domain.PhaseSourcing},
		{choosing, shortcode, domain.PhaseNone},
		{applying, shortcode, domain.PhaseApplying},
		{submitted, senderID, domain.PhaseApplying},
		{applying, senderID, domain.PhaseApplying},
		{draft, senderID, domain.PhaseNone},
		{awaiting, shortcode, domain.PhaseNone},
		{active, ussd, domain.PhaseNone},
		{rejected, senderID, domain.PhaseNone},
		{withdrawn, shortcode, domain.PhaseNone},
	}
	for _, c := range cases {
		if got := domain.PhaseOf(c.state, c.kind); got != c.want {
			t.Errorf("PhaseOf(%s, %s) = %q, want %q", c.state, c.kind, got, c.want)
		}
	}
}
