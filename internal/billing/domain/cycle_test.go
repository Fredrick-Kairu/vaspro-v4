package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
)

func d(s string) time.Time {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestLocalDate(t *testing.T) {
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	for at, want := range map[string]string{
		"2026-11-30T20:59:59Z": "2026-11-30",
		"2026-11-30T21:00:00Z": "2026-12-01",
		"2026-12-31T21:30:00Z": "2027-01-01",
	} {
		a, _ := time.Parse(time.RFC3339, at)
		if got := domain.LocalDate(a, nairobi); !got.Equal(d(want)) {
			t.Errorf("%s in Nairobi is %s, want %s", at, got.Format(time.DateOnly), want)
		}
	}
}

func TestCycle(t *testing.T) {
	for _, c := range []struct {
		today      string
		day        int
		start, end string
	}{
		{"2026-12-01", 1, "2026-12-01", "2027-01-01"},
		{"2026-12-31", 1, "2026-12-01", "2027-01-01"},
		{"2026-12-14", 15, "2026-11-15", "2026-12-15"},
		{"2026-12-15", 15, "2026-12-15", "2027-01-15"},
		{"2027-01-10", 28, "2026-12-28", "2027-01-28"},
		{"2027-02-28", 28, "2027-02-28", "2027-03-28"},
		{"2027-01-01", 15, "2026-12-15", "2027-01-15"},
	} {
		start, end := domain.Cycle(d(c.today), c.day)
		if !start.Equal(d(c.start)) || !end.Equal(d(c.end)) {
			t.Errorf("today %s, day %d: [%s, %s), want [%s, %s)", c.today, c.day,
				start.Format(time.DateOnly), end.Format(time.DateOnly), c.start, c.end)
		}
	}
}

func periods(ps []domain.Period) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		s := "[" + p.Start.Format(time.DateOnly) + "," + p.End.Format(time.DateOnly) + ")"
		if p.Partial {
			s += "~"
		}
		out[i] = s
	}
	return out
}

func TestDuePeriods(t *testing.T) {
	released := func(s string) *time.Time { r := d(s); return &r }
	for _, c := range []struct {
		name     string
		item     domain.Item
		cycle    string // the cycle's start; the billing day is its day
		want     []string
		nextBill string
	}{
		{"a monthly item due at the cycle's start",
			domain.Item{Interval: "month", NextBillOn: d("2026-12-01")}, "2026-12-01",
			[]string{"[2026-12-01,2027-01-01)"}, "2027-01-01"},
		{"not yet due: it started after the cycle began",
			domain.Item{Interval: "month", NextBillOn: d("2026-12-10")}, "2026-12-01",
			nil, "2026-12-10"},
		{"started mid-cycle: the part-period, then the cycle ahead",
			domain.Item{Interval: "month", NextBillOn: d("2026-12-10")}, "2027-01-01",
			[]string{"[2026-12-10,2027-01-01)~", "[2027-01-01,2027-02-01)"}, "2027-02-01"},
		{"missed cycles, each its own period",
			domain.Item{Interval: "month", NextBillOn: d("2026-10-01")}, "2026-12-01",
			[]string{"[2026-10-01,2026-11-01)", "[2026-11-01,2026-12-01)", "[2026-12-01,2027-01-01)"}, "2027-01-01"},
		{"a billing day moved from the 1st to the 15th",
			domain.Item{Interval: "month", NextBillOn: d("2027-01-01")}, "2027-01-15",
			[]string{"[2027-01-01,2027-01-15)~", "[2027-01-15,2027-02-15)"}, "2027-02-15"},
		{"a billing day moved, not due until the new cycle reaches it",
			domain.Item{Interval: "month", NextBillOn: d("2027-01-01")}, "2026-12-15",
			nil, "2027-01-01"},
		{"released before the cycle ends",
			domain.Item{Interval: "month", NextBillOn: d("2026-12-01"), ReleasedOn: released("2026-12-20")}, "2026-12-01",
			[]string{"[2026-12-01,2026-12-20)~"}, "2026-12-20"},
		{"released on the day it's next billed: nothing",
			domain.Item{Interval: "month", NextBillOn: d("2026-12-01"), ReleasedOn: released("2026-12-01")}, "2026-12-01",
			nil, "2026-12-01"},
		{"a yearly item due in the cycle",
			domain.Item{Interval: "year", NextBillOn: d("2026-12-01")}, "2026-12-01",
			[]string{"[2026-12-01,2027-12-01)"}, "2027-12-01"},
		{"a yearly item falling due mid-cycle waits for the next",
			domain.Item{Interval: "year", NextBillOn: d("2026-12-10")}, "2026-12-01",
			nil, "2026-12-10"},
		{"a yearly item from its own date, not aligned",
			domain.Item{Interval: "year", NextBillOn: d("2026-12-10")}, "2027-01-01",
			[]string{"[2026-12-10,2027-12-10)"}, "2027-12-10"},
		{"a yearly item two years behind",
			domain.Item{Interval: "year", NextBillOn: d("2024-12-01")}, "2026-12-01",
			[]string{"[2024-12-01,2025-12-01)", "[2025-12-01,2026-12-01)", "[2026-12-01,2027-12-01)"}, "2027-12-01"},
	} {
		t.Run(c.name, func(t *testing.T) {
			start := d(c.cycle)
			got, next, err := domain.DuePeriods(c.item, start, start.Day())
			if err != nil {
				t.Fatal(err)
			}
			if g := periods(got); len(g) != len(c.want) || (len(g) > 0 && !equal(g, c.want)) {
				t.Fatalf("periods %v, want %v", g, c.want)
			}
			if !next.Equal(d(c.nextBill)) {
				t.Fatalf("next bill on %s, want %s", next.Format(time.DateOnly), c.nextBill)
			}
		})
	}
	if _, _, err := domain.DuePeriods(domain.Item{Interval: "week", NextBillOn: d("2026-12-01")}, d("2026-12-01"), 1); !errors.Is(err, domain.ErrInterval) {
		t.Fatalf("a weekly item: %v", err)
	}
}

func equal(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestLineAmounts(t *testing.T) {
	const vat = money.VATRateBasisPoints(1600)
	for _, c := range []struct {
		name               string
		price              int64
		inclusive, taxable bool
		net, tax           int64
	}{
		{"inclusive KES 10,000.00", 1000000, true, true, 862069, 137931},
		{"exclusive KES 10,000.00", 1000000, false, true, 1000000, 160000},
		{"inclusive KES 1.00", 100, true, true, 86, 14},
		{"a free item", 0, true, true, 0, 0},
		{"a top-up request: no VAT", 1000000, false, false, 1000000, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			net, tax, err := domain.LineAmounts(c.price, c.inclusive, c.taxable, vat, money.KES)
			if err != nil {
				t.Fatal(err)
			}
			if net != c.net || tax != c.tax {
				t.Fatalf("net %d, tax %d; want %d and %d", net, tax, c.net, c.tax)
			}
		})
	}
	if _, _, err := domain.LineAmounts(-1, true, true, vat, money.KES); err == nil {
		t.Fatal("a negative price accepted")
	}
	if got := domain.TaxRate(vat); got != "0.1600" {
		t.Fatalf("tax rate %q", got)
	}
}

func TestSourceKeys(t *testing.T) {
	if got := domain.RecurringKey(d("2026-12-01")); got != "recurring:2026-12-01" {
		t.Fatal(got)
	}
	if got := domain.TopupKey(d("2026-12-15")); got != "topup:2026-12-15" {
		t.Fatal(got)
	}
}
