package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

var (
	tenant   = uuid.MustParse("01938a2b-0000-7000-8000-000000000001")
	apiKey   = uuid.MustParse("01938a2b-0000-7000-8000-0000000000aa")
	campaign = uuid.MustParse("01938a2b-0000-7000-8000-0000000000cc")
)

func limit(scope domain.LimitScope, ref string, metric domain.LimitMetric, period domain.LimitPeriod, value string, hard bool) domain.Limit {
	return domain.Limit{ID: uuid.New(), Scope: scope, ScopeRef: ref, Metric: metric, Period: period, Value: decimal.RequireFromString(value), Hard: hard, WarnPercent: 80}
}

// TestCounters: which of a client's limits a send counts against, under
// which key, by how much, and with what ceiling (task 7.5, system design
// §5.1). Periods follow the client's time zone.
func TestCounters(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	// 23:30 UTC on 30 Nov is 02:30 on 1 Dec in Nairobi.
	now := time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC)
	accountDay := limit(domain.ScopeAccount, "", domain.MetricMessages, domain.PeriodDay, "1000", true)
	accountMonth := limit(domain.ScopeAccount, "", domain.MetricMessages, domain.PeriodMonth, "20000", false)
	keyTokens := limit(domain.ScopeAPIClient, apiKey.String(), domain.MetricTokens, domain.PeriodDay, "250.5", true)
	otherKey := limit(domain.ScopeAPIClient, uuid.NewString(), domain.MetricMessages, domain.PeriodDay, "1", true)
	sender := limit(domain.ScopeSenderID, "VASPRO", domain.MetricRecipients, domain.PeriodDay, "300", true)
	otherSender := limit(domain.ScopeSenderID, "OTHER", domain.MetricMessages, domain.PeriodDay, "1", true)
	camp := limit(domain.ScopeCampaign, campaign.String(), domain.MetricRecipients, domain.PeriodCampaign, "5000", true)
	caps := []domain.TierCap{{Metric: "sms_messages", Period: "day", Value: 500}, {Metric: "sms_messages", Period: "month", Value: 5000}}

	send := domain.Send{
		Tenant: tenant, APIClient: apiKey, Campaign: campaign, SenderID: "VASPRO",
		Messages: 3, Recipients: 3, Tokens: decimal.RequireFromString("4.5"),
	}
	got, err := domain.Counters([]domain.Limit{accountDay, accountMonth, keyTokens, otherKey, sender, otherSender, camp}, caps, send, now, nairobi)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "lim:{" + tenant.String() + "}:"
	want := map[string]domain.Counter{
		prefix + accountDay.ID.String() + ":2026-12-01": {Add: 3, Max: 1000, Warn: 800},
		prefix + accountMonth.ID.String() + ":2026-12":  {Add: 3, Max: -1, Warn: 16000, SoftAt: 20000},
		prefix + keyTokens.ID.String() + ":2026-12-01":  {Add: 4_500_000, Max: 250_500_000, Warn: 200_400_000},
		prefix + sender.ID.String() + ":2026-12-01":     {Add: 3, Max: 300, Warn: 240},
		prefix + camp.ID.String() + ":c":                {Add: 3, Max: 5000, Warn: 4000},
		prefix + "tier:sms_messages:day:2026-12-01":     {Add: 3, Max: 500},
		prefix + "tier:sms_messages:month:2026-12":      {Add: 3, Max: 5000},
	}
	if len(got) != len(want) {
		t.Fatalf("%d counters, want %d (another key's and another sender's limits don't apply): %+v", len(got), len(want), got)
	}
	for _, c := range got {
		w, ok := want[c.Key]
		if !ok {
			t.Fatalf("unexpected counter %s", c.Key)
		}
		if c.Add != w.Add || c.Max != w.Max || c.Warn != w.Warn || c.SoftAt != w.SoftAt {
			t.Errorf("%s = add %d max %d warn %d soft %d; want %+v", c.Key, c.Add, c.Max, c.Warn, c.SoftAt, w)
		}
		if c.TTL <= 0 {
			t.Errorf("%s has no expiry", c.Key)
		}
	}

	t.Run("a day counter lives past the local day's end", func(t *testing.T) {
		for _, c := range got {
			if c.Key == prefix+accountDay.ID.String()+":2026-12-01" {
				end := time.Date(2026, 12, 2, 0, 0, 0, 0, nairobi)
				if expires := now.Add(c.TTL); !expires.After(end) {
					t.Fatalf("expires %s, before the day ends %s", expires, end)
				}
			}
		}
	})
	t.Run("no campaign, no campaign limits", func(t *testing.T) {
		s := send
		s.Campaign = uuid.Nil
		cs, _ := domain.Counters([]domain.Limit{camp}, nil, s, now, nairobi)
		if len(cs) != 0 {
			t.Fatalf("counters %+v", cs)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		bad := send
		bad.Messages = 0
		if _, err := domain.Counters(nil, nil, bad, now, nairobi); !errors.Is(err, domain.ErrInvalidLimit) {
			t.Errorf("no messages: %v", err)
		}
		frac := limit(domain.ScopeAccount, "", domain.MetricTokens, domain.PeriodDay, "1.0000005", true)
		if _, err := domain.Counters([]domain.Limit{frac}, nil, send, now, nairobi); !errors.Is(err, domain.ErrInvalidLimit) {
			t.Errorf("a limit finer than a micro-token: %v", err)
		}
	})
}

// TestLimitCode: each refused counter's LIM- code (system design §8).
func TestLimitCode(t *testing.T) {
	cases := []struct {
		metric domain.LimitMetric
		period domain.LimitPeriod
		want   problem.Code
	}{
		{domain.MetricMessages, domain.PeriodDay, problem.LIM4501},
		{domain.MetricRecipients, domain.PeriodDay, problem.LIM4501},
		{domain.MetricMessages, domain.PeriodMonth, problem.LIM4502},
		{domain.MetricRecipients, domain.PeriodCampaign, problem.LIM4503},
		{domain.MetricTokens, domain.PeriodDay, problem.LIM4504},
		{domain.MetricTokens, domain.PeriodMonth, problem.LIM4505},
	}
	for _, tc := range cases {
		if got := domain.LimitCode(domain.Counter{Metric: tc.metric, Period: tc.period}); got != tc.want {
			t.Errorf("%s per %s = %s, want %s", tc.metric, tc.period, got, tc.want)
		}
	}
	if got := domain.LimitCode(domain.Counter{TierCap: true, Metric: domain.MetricMessages, Period: domain.PeriodDay}); got != problem.LIM4506 {
		t.Errorf("a tier cap = %s, want LIM-4506", got)
	}
}

// TestCrossings: which thresholds a send crossed, from each counter's
// value before and after; each warns once, when it's crossed.
func TestCrossings(t *testing.T) {
	c := domain.Counter{Key: "k", Max: 1000, Warn: 800}
	soft := domain.Counter{Key: "s", Max: -1, Warn: 80, SoftAt: 100}
	cases := []struct {
		name          string
		c             domain.Counter
		before, after int64
		want          []domain.Crossing
	}{
		{"below the warning", c, 100, 700, nil},
		{"reaching the warning exactly", c, 799, 800, []domain.Crossing{{Key: "k", Level: domain.LevelWarning}}},
		{"past the warning already", c, 801, 900, nil},
		{"a soft limit passed", soft, 95, 105, []domain.Crossing{{Key: "s", Level: domain.LevelExceeded}}},
		{"warning and soft limit in one send", soft, 10, 120, []domain.Crossing{{Key: "s", Level: domain.LevelWarning}, {Key: "s", Level: domain.LevelExceeded}}},
		{"a tier cap never warns", domain.Counter{Key: "t", Max: 500, Warn: 400, TierCap: true}, 0, 499, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.Crossings(tc.c, tc.before, tc.after)
			if len(got) != len(tc.want) {
				t.Fatalf("Crossings = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i].Key != tc.want[i].Key || got[i].Level != tc.want[i].Level {
					t.Fatalf("Crossings = %+v, want %+v", got, tc.want)
				}
			}
		})
	}
}

func TestSandboxCounter(t *testing.T) {
	tenant := uuid.New()
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	late := time.Date(2026, 11, 30, 21, 30, 0, 0, time.UTC) // 00:30 on 1 Dec in Nairobi
	c := domain.SandboxCounter(tenant, 3, 1000, late, nairobi)
	if c.Key != "lim:{"+tenant.String()+"}:sandbox:day:2026-12-01" || c.Add != 3 || c.Max != 1000 || c.Warn != 0 || c.SoftAt != 0 {
		t.Fatalf("%+v", c)
	}
	if c.TTL < 24*time.Hour || c.TTL > 48*time.Hour {
		t.Fatalf("ttl %s", c.TTL)
	}
	if got := domain.LimitCode(c); got != problem.LIM4501 {
		t.Fatalf("code %s", got)
	}
	if x := domain.Crossings(c, 0, 1000); len(x) != 0 {
		t.Fatalf("the sandbox cap warned: %v", x)
	}
}
