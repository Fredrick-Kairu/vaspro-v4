package domain_test

import (
	"errors"
	"github.com/google/uuid"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// TestTopupDue: a recurring top-up is billed whole, once per cycle, for
// the current cycle only (OQ-49).
func TestTopupDue(t *testing.T) {
	for _, c := range []struct {
		name, next, cycle string
		billed            bool
		period, nextBill  string
	}{
		{"due at the cycle's start", "2026-12-01", "2026-12-01", true, "[2026-12-01,2027-01-01)", "2027-01-01"},
		{"not yet due", "2027-01-01", "2026-12-01", false, "", "2027-01-01"},
		{"missed cycles: only the current one", "2026-09-01", "2026-12-01", true, "[2026-12-01,2027-01-01)", "2027-01-01"},
		{"a billing day moved to the 15th: the whole new cycle", "2027-01-01", "2027-01-15", true, "[2027-01-15,2027-02-15)", "2027-02-15"},
	} {
		t.Run(c.name, func(t *testing.T) {
			start := d(c.cycle)
			p, next, ok := domain.TopupDue(d(c.next), start, start.Day())
			if ok != c.billed || !next.Equal(d(c.nextBill)) {
				t.Fatalf("billed %v, next %s", ok, next.Format(time.DateOnly))
			}
			if ok {
				got := "[" + p.Start.Format(time.DateOnly) + "," + p.End.Format(time.DateOnly) + ")"
				if got != c.period || p.Partial || p.Days != p.Of {
					t.Fatalf("period %s %+v, want %s whole", got, p, c.period)
				}
			}
		})
	}
	if got := domain.NextCycleStart(d("2026-12-10"), 1); !got.Equal(d("2027-01-01")) {
		t.Fatalf("a top-up set up on 10 Dec starts %s", got.Format(time.DateOnly))
	}
	if got := domain.NextCycleStart(d("2026-12-01"), 1); !got.Equal(d("2027-01-01")) {
		t.Fatalf("a top-up set up on a billing day starts %s", got.Format(time.DateOnly))
	}
}

func TestCheckTopupAmount(t *testing.T) {
	const most = 15000000
	for _, ok := range []int64{1, most} {
		if err := domain.CheckTopupAmount(ok, most); err != nil {
			t.Errorf("%d refused: %v", ok, err)
		}
	}
	for _, bad := range []int64{0, -1, most + 1} {
		if err := domain.CheckTopupAmount(bad, most); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%d: %v", bad, err)
		}
	}
	if err := domain.CheckTopupAmount(100, 0); !errors.Is(err, domain.ErrNoTopups) {
		t.Errorf("a country with no API top-up maximum: %v", err)
	}
}

func TestCheckPlan(t *testing.T) {
	good := domain.PlanVersion{Code: "support-gold", Name: "Gold support", Interval: "month", PriceMinor: 500000,
		EffectiveFrom: d("2027-01-01")}
	if err := domain.CheckPlan(good); err != nil {
		t.Fatal(err)
	}
	end := d("2027-01-01")
	for name, p := range map[string]domain.PlanVersion{
		"a code in capitals":    with(good, func(p *domain.PlanVersion) { p.Code = "Gold" }),
		"a code of one letter":  with(good, func(p *domain.PlanVersion) { p.Code = "g" }),
		"no name":               with(good, func(p *domain.PlanVersion) { p.Name = " " }),
		"a 101-character name":  with(good, func(p *domain.PlanVersion) { p.Name = strings.Repeat("a", 101) }),
		"weekly":                with(good, func(p *domain.PlanVersion) { p.Interval = "week" }),
		"a negative price":      with(good, func(p *domain.PlanVersion) { p.PriceMinor = -1 }),
		"no start":              with(good, func(p *domain.PlanVersion) { p.EffectiveFrom = time.Time{} }),
		"ending when it starts": with(good, func(p *domain.PlanVersion) { p.EffectiveTo = &end }),
	} {
		if err := domain.CheckPlan(p); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	tokens := with(good, func(p *domain.PlanVersion) { p.Includes = map[string]any{"sms_tokens": 5000} })
	if err := domain.CheckPlan(tokens); !errors.Is(err, domain.ErrIncludedTokens) {
		t.Errorf("a plan with included tokens: %v", err)
	}
}

func with(p domain.PlanVersion, f func(*domain.PlanVersion)) domain.PlanVersion { f(&p); return p }

func TestCheckProfileChange(t *testing.T) {
	str := func(s string) *string { return &s }
	day := func(n int) *int { return &n }
	for name, c := range map[string]domain.ProfileChange{
		"a billing day":      {BillingDay: day(15)},
		"an email":           {BillingEmail: str("accounts@example.com")},
		"a name and tax PIN": {BillingName: str("Example Ltd"), TaxPin: str("P051234567X")},
		"an address cleared": {PostalAddress: str("")},
		"auto-pay on":        {AutoPay: boolPtr(true), AutoPaySources: []string{"main_wallet"}},
	} {
		if err := domain.CheckProfileChange(c); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for name, c := range map[string]domain.ProfileChange{
		"nothing":               {},
		"billing day 0":         {BillingDay: day(0)},
		"billing day 29":        {BillingDay: day(29)},
		"an email with a name":  {BillingEmail: str("Accounts <accounts@example.com>")},
		"not an email":          {BillingEmail: str("accounts")},
		"no billing name":       {BillingName: str("  ")},
		"a tax PIN with spaces": {TaxPin: str("P05 123")},
		"a long address":        {PostalAddress: str(strings.Repeat("a", 501))},
		"no auto-pay source":    {AutoPaySources: []string{}},
		"a standing order":      {AutoPaySources: []string{"standing_order"}},
		"the wallet twice":      {AutoPaySources: []string{"main_wallet", "main_wallet"}},
	} {
		if err := domain.CheckProfileChange(c); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Cards (task 9.7b): a card source names its saved card, given with
	// the sources; anything else names none.
	card := uuid.New()
	for name, c := range map[string]domain.ProfileChange{
		"a card source with no card":    {AutoPaySources: []string{"main_wallet", "card"}},
		"a card source with a nil card": {AutoPaySources: []string{"card"}, AutoPayCardID: &uuid.Nil},
		"a card with no card source":    {AutoPaySources: []string{"main_wallet"}, AutoPayCardID: &card},
		"a card without the sources":    {AutoPayCardID: &card},
		"the card twice":                {AutoPaySources: []string{"card", "card"}, AutoPayCardID: &card},
	} {
		if err := domain.CheckProfileChange(c); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]domain.ProfileChange{
		"the wallet, then the card": {AutoPaySources: []string{"main_wallet", "card"}, AutoPayCardID: &card},
		"the card alone":            {AutoPaySources: []string{"card"}, AutoPayCardID: &card},
	} {
		if err := domain.CheckProfileChange(c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !c.NeedsStepUp() {
			t.Errorf("%s needs no step-up", name)
		}
	}
	if !(domain.ProfileChange{BillingEmail: str("a@example.com")}).NeedsStepUp() ||
		!(domain.ProfileChange{AutoPay: boolPtr(false)}).NeedsStepUp() ||
		!(domain.ProfileChange{AutoPaySources: []string{"main_wallet"}}).NeedsStepUp() ||
		(domain.ProfileChange{BillingDay: day(2), BillingName: str("x"), TaxPin: str("A1"), PostalAddress: str("x")}).NeedsStepUp() {
		t.Error("step-up: the billing email and auto-pay only (OQ-49)")
	}
}

func boolPtr(b bool) *bool { return &b }
