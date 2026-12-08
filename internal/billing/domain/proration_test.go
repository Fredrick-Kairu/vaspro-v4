package domain_test

import (
	"time"

	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
)

// TestProration_Golden: OQ-48's rule. A part-period is charged price ×
// days ÷ the days of the cycle it falls in (a yearly item's item-year),
// rounded half up once on the price as quoted, then taxed as a whole
// line. KES 10,000.00 a period throughout.
func TestProration_Golden(t *testing.T) {
	const price = 1000000
	released := func(s string) *time.Time { r := d(s); return &r }
	for _, c := range []struct {
		name             string
		item             domain.Item
		cycle            string
		period           int // which of the item's periods
		days, of         int
		share            string
		charge           int64
		inclNet, inclTax int64 // VAT-inclusive price
		exclTax          int64 // VAT-exclusive price: net is the charge
	}{
		{"added on 10 Dec", domain.Item{Interval: "month", NextBillOn: d("2026-12-10")}, "2027-01-01", 0,
			22, 31, "0.709677", 709677, 611791, 97886, 113548},
		{"released on 20 Dec", domain.Item{Interval: "month", NextBillOn: d("2026-12-01"), ReleasedOn: released("2026-12-20")}, "2026-12-01", 0,
			19, 31, "0.612903", 612903, 528365, 84538, 98064},
		{"added in a common February", domain.Item{Interval: "month", NextBillOn: d("2027-02-10")}, "2027-03-01", 0,
			19, 28, "0.678571", 678571, 584975, 93596, 108571},
		{"added in a leap February", domain.Item{Interval: "month", NextBillOn: d("2028-02-10")}, "2028-03-01", 0,
			20, 29, "0.689655", 689655, 594530, 95125, 110345},
		{"billing day 28, added on 5 Jan", domain.Item{Interval: "month", NextBillOn: d("2027-01-05")}, "2027-01-28", 0,
			23, 31, "0.741935", 741935, 639599, 102336, 118710},
		{"billing day 28, added in February", domain.Item{Interval: "month", NextBillOn: d("2027-02-10")}, "2027-02-28", 0,
			18, 31, "0.580645", 580645, 500556, 80089, 92903},
		{"a billing day moved from the 1st to the 15th", domain.Item{Interval: "month", NextBillOn: d("2027-01-01")}, "2027-01-15", 0,
			14, 31, "0.451613", 451613, 389322, 62291, 72258},
		{"yearly, released in a common year", domain.Item{Interval: "year", NextBillOn: d("2026-12-01"), ReleasedOn: released("2027-06-01")}, "2026-12-01", 0,
			182, 365, "0.498630", 498630, 429853, 68777, 79781},
		{"yearly, released in a leap year", domain.Item{Interval: "year", NextBillOn: d("2027-12-01"), ReleasedOn: released("2028-06-01")}, "2027-12-01", 0,
			183, 366, "0.500000", 500000, 431034, 68966, 80000},
		{"a whole month", domain.Item{Interval: "month", NextBillOn: d("2026-12-01")}, "2026-12-01", 0,
			31, 31, "1.000000", 1000000, 862069, 137931, 160000},
		{"a whole February", domain.Item{Interval: "month", NextBillOn: d("2027-02-01")}, "2027-02-01", 0,
			28, 28, "1.000000", 1000000, 862069, 137931, 160000},
		{"a whole leap year", domain.Item{Interval: "year", NextBillOn: d("2027-12-01")}, "2027-12-01", 0,
			366, 366, "1.000000", 1000000, 862069, 137931, 160000},
	} {
		t.Run(c.name, func(t *testing.T) {
			start := d(c.cycle)
			ps, _, err := domain.DuePeriods(c.item, start, start.Day())
			if err != nil || len(ps) <= c.period {
				t.Fatalf("periods %v, %v", ps, err)
			}
			p := ps[c.period]
			if p.Days != c.days || p.Of != c.of || p.Partial != (c.days != c.of) {
				t.Fatalf("period %+v, want %d of %d", p, c.days, c.of)
			}
			charge, share, err := domain.Prorate(price, p)
			if err != nil || charge != c.charge || share != c.share {
				t.Fatalf("charge %d share %s (%v), want %d and %s", charge, share, err, c.charge, c.share)
			}
			net, tax, err := domain.LineAmounts(charge, true, true, 1600, money.KES)
			if err != nil || net != c.inclNet || tax != c.inclTax || net+tax != charge {
				t.Fatalf("inclusive: net %d tax %d, want %d and %d", net, tax, c.inclNet, c.inclTax)
			}
			net, tax, err = domain.LineAmounts(charge, false, true, 1600, money.KES)
			if err != nil || net != charge || tax != c.exclTax {
				t.Fatalf("exclusive: net %d tax %d, want %d and %d", net, tax, charge, c.exclTax)
			}
		})
	}
}

func TestProrate_Edges(t *testing.T) {
	half := domain.Period{Days: 1, Of: 2}
	for price, want := range map[int64]int64{1: 1, 3: 2, 0: 0, 5: 3} { // half up
		if got, _, err := domain.Prorate(price, half); err != nil || got != want {
			t.Errorf("%d × 1/2 = %d (%v), want %d", price, got, err, want)
		}
	}
	// Large prices don't overflow: the arithmetic is exact.
	if got, _, err := domain.Prorate(9_000_000_000_000_000, domain.Period{Days: 365, Of: 366}); err != nil || got != 8975409836065574 {
		t.Errorf("a large price: %d, %v", got, err)
	}
	for _, bad := range []domain.Period{{Days: 0, Of: 31}, {Days: 32, Of: 31}, {Days: 1, Of: 0}} {
		if _, _, err := domain.Prorate(100, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if _, _, err := domain.Prorate(-1, domain.Period{Days: 1, Of: 1}); err == nil {
		t.Error("a negative price accepted")
	}
}
