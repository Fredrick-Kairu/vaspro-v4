package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

func TestDecideUpfront(t *testing.T) {
	one, two := decimal.NewFromInt(1), decimal.NewFromInt(2)
	cases := []struct {
		name    string
		in      domain.Upfront
		planned int64
		fail    problem.Code
	}{
		{"everyone fits", domain.Upfront{Recipients: 100, TokensEach: one, Available: decimal.NewFromInt(100), LimitRoom: -1}, 100, ""},
		{"no limits, plenty of tokens", domain.Upfront{Recipients: 10, TokensEach: two, Available: decimal.NewFromInt(1000), LimitRoom: -1}, 10, ""},
		{"exactly enough tokens for two segments", domain.Upfront{Recipients: 50, TokensEach: two, Available: decimal.NewFromInt(100), LimitRoom: -1}, 50, ""},
		{"a token short, cancel", domain.Upfront{Recipients: 50, TokensEach: two, Available: decimal.NewFromInt(99), LimitRoom: -1, OnShortfall: domain.ShortfallCancel}, 0, problem.BAL4002},
		{"a token short, send partial", domain.Upfront{Recipients: 50, TokensEach: two, Available: decimal.NewFromInt(99), LimitRoom: -1, OnShortfall: domain.ShortfallSendPartial}, 49, ""},
		{"fractional rate", domain.Upfront{Recipients: 10, TokensEach: decimal.RequireFromString("0.75"), Available: decimal.RequireFromString("3"), LimitRoom: -1, OnShortfall: domain.ShortfallSendPartial}, 4, ""},
		{"a limit short, cancel", domain.Upfront{Recipients: 100, TokensEach: one, Available: decimal.NewFromInt(1000), LimitRoom: 60, LimitCode: problem.LIM4501, OnShortfall: domain.ShortfallCancel}, 0, problem.LIM4501},
		{"a limit short, send partial", domain.Upfront{Recipients: 100, TokensEach: one, Available: decimal.NewFromInt(1000), LimitRoom: 60, LimitCode: problem.LIM4501, OnShortfall: domain.ShortfallSendPartial}, 60, ""},
		{"the limit binds before tokens", domain.Upfront{Recipients: 100, TokensEach: one, Available: decimal.NewFromInt(80), LimitRoom: 60, LimitCode: problem.LIM4506, OnShortfall: domain.ShortfallCancel}, 0, problem.LIM4506},
		{"tokens bind before the limit", domain.Upfront{Recipients: 100, TokensEach: one, Available: decimal.NewFromInt(50), LimitRoom: 60, LimitCode: problem.LIM4506, OnShortfall: domain.ShortfallCancel}, 0, problem.BAL4002},
		{"the limit exactly fits", domain.Upfront{Recipients: 60, TokensEach: one, Available: decimal.NewFromInt(60), LimitRoom: 60, LimitCode: problem.LIM4501}, 60, ""},
		{"no tokens at all, send partial", domain.Upfront{Recipients: 10, TokensEach: one, Available: decimal.Zero, LimitRoom: -1, OnShortfall: domain.ShortfallSendPartial}, 0, problem.BAL4002},
		{"a limit already reached, send partial", domain.Upfront{Recipients: 10, TokensEach: one, Available: decimal.NewFromInt(10), LimitRoom: 0, LimitCode: problem.LIM4502, OnShortfall: domain.ShortfallSendPartial}, 0, problem.LIM4502},
		{"an empty audience", domain.Upfront{Recipients: 0, TokensEach: one, Available: decimal.Zero, LimitRoom: 0, OnShortfall: domain.ShortfallCancel}, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := domain.DecideUpfront(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if got.Planned != c.planned || got.Fail != c.fail {
				t.Fatalf("got %+v, want planned %d, fail %q", got, c.planned, c.fail)
			}
		})
	}
	for name, in := range map[string]domain.Upfront{
		"no rate":            {Recipients: 1, TokensEach: decimal.Zero, Available: one, LimitRoom: -1},
		"negative audience":  {Recipients: -1, TokensEach: one, Available: one, LimitRoom: -1},
		"a limit room of -2": {Recipients: 1, TokensEach: one, Available: one, LimitRoom: -2},
	} {
		if _, err := domain.DecideUpfront(in); !errors.Is(err, domain.ErrInvalidCampaign) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHeadroom(t *testing.T) {
	cs := []domain.Counter{
		{Key: "a", Add: 1, Max: 100},                // 40 used: 60 left
		{Key: "b", Add: 1, Max: -1},                 // soft: never binds
		{Key: "c", Add: 2_000_000, Max: 90_000_000}, // tokens: 10 used of 90, 2 each: 40 left
		{Key: "d", Add: 1, Max: 5, TierCap: true},   // 7 used: past it, 0 left
	}
	room, by := domain.Headroom(cs[:3], []int64{40, 999, 10_000_000})
	if room != 40 || by == nil || by.Key != "c" {
		t.Fatalf("room %d by %+v", room, by)
	}
	room, by = domain.Headroom(cs[:2], []int64{40, 999})
	if room != 60 || by.Key != "a" {
		t.Fatalf("room %d by %+v", room, by)
	}
	room, by = domain.Headroom(cs, []int64{40, 0, 0, 7})
	if room != 0 || by.Key != "d" {
		t.Fatalf("past a cap: room %d by %+v", room, by)
	}
	if room, by := domain.Headroom(cs[1:2], []int64{5}); room != -1 || by != nil {
		t.Fatalf("soft only: room %d by %+v", room, by)
	}
	if room, by := domain.Headroom(nil, nil); room != -1 || by != nil {
		t.Fatalf("none: room %d by %+v", room, by)
	}
}

func TestNextBatchAt(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	for pace, want := range map[int]time.Duration{1: time.Minute, 60: time.Second, 6000: 10 * time.Millisecond, 7: time.Minute / 7} {
		if got := domain.NextBatchAt(now, pace); got.Sub(now) != want {
			t.Errorf("pace %d: %s, want %s", pace, got.Sub(now), want)
		}
	}
}

func TestCheckCampaign(t *testing.T) {
	ok := domain.CampaignSpec{Name: "November", Purpose: domain.Promotional, Audience: domain.AudienceGroup,
		OutsideWindow: domain.OutsideQueue, OnShortfall: domain.ShortfallCancel, Pace: 60}
	if err := domain.CheckCampaign(ok, 600); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*domain.CampaignSpec){
		"no name":               func(s *domain.CampaignSpec) { s.Name = "" },
		"a name of 101":         func(s *domain.CampaignSpec) { s.Name = string(make([]byte, 101)) },
		"another purpose":       func(s *domain.CampaignSpec) { s.Purpose = "both" },
		"another audience":      func(s *domain.CampaignSpec) { s.Audience = "list" },
		"another window rule":   func(s *domain.CampaignSpec) { s.OutsideWindow = "drop" },
		"another shortfall":     func(s *domain.CampaignSpec) { s.OnShortfall = "wait" },
		"a pace of 0":           func(s *domain.CampaignSpec) { s.Pace = 0 },
		"over the maximum pace": func(s *domain.CampaignSpec) { s.Pace = 601 },
	} {
		spec := ok
		change(&spec)
		if err := domain.CheckCampaign(spec, 600); !errors.Is(err, domain.ErrInvalidCampaign) {
			t.Errorf("%s: %v", name, err)
		}
	}
	at := ok
	at.Pace = 600
	if err := domain.CheckCampaign(at, 600); err != nil {
		t.Errorf("exactly the maximum pace: %v", err)
	}
}

func TestNumberColumn(t *testing.T) {
	for name, c := range map[string]struct {
		header []string
		want   int
	}{
		"phone":                         {[]string{"phone"}, 0},
		"msisdn after a name":           {[]string{"name", "MSISDN"}, 1},
		"mobile with a byte-order mark": {[]string{"\ufeffMobile", "x"}, 0},
		"Phone Number, spaced":          {[]string{"first", "Phone Number"}, 1},
		"phone_number":                  {[]string{"phone_number"}, 0},
		"phone-number":                  {[]string{"phone-number"}, 0},
		"number":                        {[]string{"Number"}, 0},
		"spaces around":                 {[]string{"  phone "}, 0},
	} {
		got, err := domain.NumberColumn(c.header)
		if err != nil || got != c.want {
			t.Errorf("%s: %d, %v", name, got, err)
		}
	}
	for name, h := range map[string][]string{
		"no number column": {"name", "email"},
		"two of them":      {"phone", "msisdn"},
		"empty":            {},
		"telephone":        {"telephone"},
	} {
		if _, err := domain.NumberColumn(h); !errors.Is(err, domain.ErrNoNumberColumn) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
