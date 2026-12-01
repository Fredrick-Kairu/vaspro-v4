package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// ErrInvalidLimit is a limit or send that can't be counted.
var ErrInvalidLimit = errors.New("invalid limit")

// LimitScope, LimitMetric and LimitPeriod are data model §11's
// messaging.limits columns.
type (
	LimitScope  string
	LimitMetric string
	LimitPeriod string
)

const (
	ScopeAccount   LimitScope = "account"
	ScopeAPIClient LimitScope = "api_client"
	ScopeCampaign  LimitScope = "campaign"
	ScopeSenderID  LimitScope = "sender_id"

	MetricMessages   LimitMetric = "messages"
	MetricRecipients LimitMetric = "recipients"
	MetricTokens     LimitMetric = "tokens"

	PeriodDay      LimitPeriod = "day"
	PeriodMonth    LimitPeriod = "month"
	PeriodCampaign LimitPeriod = "campaign"
)

// Limit is one of a client's limits (system design §5.1).
type Limit struct {
	ID          uuid.UUID
	Scope       LimitScope
	ScopeRef    string // the API client, campaign or sender ID; empty for the account
	Metric      LimitMetric
	Period      LimitPeriod
	Value       decimal.Decimal
	Hard        bool
	WarnPercent int
}

// TierCap is one of VASPRO's caps on the client's tier (accounts'
// DescribeTenant): always hard, never warned about.
type TierCap struct {
	Metric string // sms_messages
	Period string // day or month
	Value  int64
}

// Send is what one request would count: messages, recipients and tokens,
// and the API client, campaign and sender it's for.
type Send struct {
	Tenant     uuid.UUID
	APIClient  uuid.UUID // Nil for the dashboard
	Campaign   uuid.UUID // Nil for a single or batch send
	SenderID   string
	Messages   int64
	Recipients int64
	Tokens     decimal.Decimal
}

// Counter is one Redis counter a send moves: by Add, refused past Max (-1:
// never), warned at Warn and, for a soft limit, reported at SoftAt (0:
// neither). Tokens count in millionths, so every value is an integer.
type Counter struct {
	Key     string
	Add     int64
	Max     int64
	Warn    int64
	SoftAt  int64
	TTL     time.Duration
	LimitID uuid.UUID // Nil for a tier cap
	TierCap bool
	Sandbox bool // the sandbox's daily cap (7.13)
	Metric  LimitMetric
	Period  LimitPeriod
}

// microTokens scales tokens to the counters' integers.
var microTokens = decimal.New(1, 6)

// tierCapMetrics maps accounts' cap metrics to what they count.
var tierCapMetrics = map[string]LimitMetric{"sms_messages": MetricMessages}

// campaignTTL keeps a campaign's counters well past any campaign.
const campaignTTL = 90 * 24 * time.Hour

// Counters is every counter a send moves (task 7.5): each of the client's
// limits that applies to it (the account's always; an API client's,
// campaign's or sender's when the send is theirs) and each of VASPRO's
// tier caps. Day and month follow loc, the client's time zone.
func Counters(limits []Limit, caps []TierCap, s Send, now time.Time, loc *time.Location) ([]Counter, error) {
	if s.Tenant == uuid.Nil || s.Messages < 1 || s.Recipients < 1 || s.Tokens.IsNegative() {
		return nil, fmt.Errorf("%w: a send of %d messages, %d recipients, %s tokens", ErrInvalidLimit, s.Messages, s.Recipients, s.Tokens)
	}
	prefix := "lim:{" + s.Tenant.String() + "}:"
	var out []Counter
	for _, l := range limits {
		if !applies(l, s) {
			continue
		}
		add, err := amount(l.Metric, s)
		if err != nil {
			return nil, err
		}
		value, err := scaled(l.Metric, l.Value)
		if err != nil || value <= 0 || l.WarnPercent < 1 || l.WarnPercent > 99 {
			return nil, fmt.Errorf("%w: limit %s", ErrInvalidLimit, l.ID)
		}
		suffix, ttl := periodKey(l.Period, now, loc)
		c := Counter{
			Key: prefix + l.ID.String() + ":" + suffix, Add: add, TTL: ttl,
			Warn: value * int64(l.WarnPercent) / 100, LimitID: l.ID, Metric: l.Metric, Period: l.Period,
		}
		if l.Hard {
			c.Max = value
		} else {
			c.Max, c.SoftAt = -1, value
		}
		out = append(out, c)
	}
	for _, tc := range caps {
		metric, ok := tierCapMetrics[tc.Metric]
		period := LimitPeriod(tc.Period)
		if !ok || (period != PeriodDay && period != PeriodMonth) {
			continue // another service's cap
		}
		add, _ := amount(metric, s)
		suffix, ttl := periodKey(period, now, loc)
		out = append(out, Counter{
			Key: prefix + "tier:" + tc.Metric + ":" + tc.Period + ":" + suffix, Add: add, Max: tc.Value, TTL: ttl,
			TierCap: true, Metric: metric, Period: period,
		})
	}
	return out, nil
}

func applies(l Limit, s Send) bool {
	switch l.Scope {
	case ScopeAccount:
		return true
	case ScopeAPIClient:
		return s.APIClient != uuid.Nil && l.ScopeRef == s.APIClient.String()
	case ScopeCampaign:
		return s.Campaign != uuid.Nil && l.ScopeRef == s.Campaign.String()
	case ScopeSenderID:
		return l.ScopeRef == s.SenderID
	}
	return false
}

func amount(m LimitMetric, s Send) (int64, error) {
	switch m {
	case MetricMessages:
		return s.Messages, nil
	case MetricRecipients:
		return s.Recipients, nil
	case MetricTokens:
		return scaled(MetricTokens, s.Tokens)
	}
	return 0, fmt.Errorf("%w: metric %q", ErrInvalidLimit, m)
}

// scaled is a value as the counters hold it: whole messages or
// recipients, tokens in millionths; anything finer is refused.
func scaled(m LimitMetric, v decimal.Decimal) (int64, error) {
	if m == MetricTokens {
		v = v.Mul(microTokens)
	}
	if !v.Equal(v.Truncate(0)) {
		return 0, fmt.Errorf("%w: %s %s isn't whole", ErrInvalidLimit, v, m)
	}
	return v.IntPart(), nil
}

// periodKey names the period a counter is for, in the client's zone, and
// how long the counter must live: a day past the period's end.
func periodKey(p LimitPeriod, now time.Time, loc *time.Location) (string, time.Duration) {
	local := now.In(loc)
	switch p {
	case PeriodDay:
		end := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
		return local.Format(time.DateOnly), end.Sub(now) + 24*time.Hour
	case PeriodMonth:
		end := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, loc)
		return local.Format("2006-01"), end.Sub(now) + 24*time.Hour
	}
	return "c", campaignTTL
}

// SandboxCounter is the one counter a sandbox send moves (task 7.13,
// OQ-32): n messages against the account's sandbox cap for the day, in
// the client's zone. It never warns, and live limits and tier caps don't
// count sandbox sends.
func SandboxCounter(tenant uuid.UUID, n int64, cap int, now time.Time, loc *time.Location) Counter {
	day, ttl := periodKey(PeriodDay, now, loc)
	return Counter{
		Key: "lim:{" + tenant.String() + "}:sandbox:day:" + day, Add: n, Max: int64(cap), TTL: ttl,
		Sandbox: true, Metric: MetricMessages, Period: PeriodDay,
	}
}

// LimitCode is the code a counter refuses with (system design §8).
func LimitCode(c Counter) problem.Code {
	switch {
	case c.Sandbox:
		return problem.LIM4501
	case c.TierCap:
		return problem.LIM4506
	case c.Period == PeriodCampaign:
		return problem.LIM4503
	case c.Metric == MetricTokens && c.Period == PeriodMonth:
		return problem.LIM4505
	case c.Metric == MetricTokens:
		return problem.LIM4504
	case c.Period == PeriodMonth:
		return problem.LIM4502
	}
	return problem.LIM4501
}

// Level is a threshold a send crossed.
type Level string

const (
	LevelWarning  Level = "warning"  // the warning percentage (80% by default)
	LevelExceeded Level = "exceeded" // a soft limit's value
)

// Crossing is one threshold a counter crossed with a send.
type Crossing struct {
	Key   string
	Level Level
}

// Crossings is what a counter going from before to after crossed: each
// threshold is reported once, by the send that crosses it. Tier caps
// never warn.
func Crossings(c Counter, before, after int64) []Crossing {
	var out []Crossing
	if !c.TierCap && c.Warn > 0 && before < c.Warn && after >= c.Warn {
		out = append(out, Crossing{Key: c.Key, Level: LevelWarning})
	}
	if c.SoftAt > 0 && before < c.SoftAt && after >= c.SoftAt {
		out = append(out, Crossing{Key: c.Key, Level: LevelExceeded})
	}
	return out
}
