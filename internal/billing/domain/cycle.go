// Package domain holds billing's rules: pure Go, no I/O.
package domain

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
)

// ErrInterval: an item's interval isn't month or year.
var ErrInterval = errors.New("domain: not a billing interval")

// Dates are civil dates held as midnight UTC, the way Postgres's date
// columns come back.

// Item is something billed each period: an asset or a subscription.
type Item struct {
	Interval   string // month or year
	NextBillOn time.Time
	// ReleasedOn ends a released asset's billing; nil while it's held.
	ReleasedOn *time.Time
}

// Period is one service period on an invoice line, [Start, End): Days
// of the Of days of the cycle it falls in (a yearly item's, its
// item-year). Partial is fewer days than that, and is prorated (OQ-48).
type Period struct {
	Start, End time.Time
	Days, Of   int
	Partial    bool
}

// LocalDate is the civil date at an instant in a client's zone.
func LocalDate(at time.Time, zone *time.Location) time.Time {
	y, m, d := at.In(zone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Cycle is the billing cycle containing today for a billing day (1–28):
// it starts on the latest billing day on or before today and ends on the
// next (OQ-45, data model §6).
func Cycle(today time.Time, billingDay int) (start, end time.Time) {
	start = time.Date(today.Year(), today.Month(), billingDay, 0, 0, 0, 0, time.UTC)
	if start.After(today) {
		start = start.AddDate(0, -1, 0)
	}
	return start, start.AddDate(0, 1, 0)
}

// DuePeriods is what an item owes on the invoice of the cycle starting on
// cycleStart, billed in advance (OQ-47), and its next billing date after.
//
// An item is due only when its next billing date is on or before the
// cycle's start: one starting or falling due mid-cycle waits for the next
// cycle's invoice, so nothing is ever added to an invoice already issued.
// A monthly item is billed in periods ending on billing days, up to the
// cycle's end: a part-period first when it's out of step (its start, or a
// billing-day change), then whole ones; missed cycles come as their own
// periods. A yearly item is billed a year at a time from its own date. A
// released item is billed up to its release and never after.
func DuePeriods(it Item, cycleStart time.Time, billingDay int) ([]Period, time.Time, error) {
	if it.Interval != "month" && it.Interval != "year" {
		return nil, time.Time{}, fmt.Errorf("%w: %q", ErrInterval, it.Interval)
	}
	next := it.NextBillOn
	if next.After(cycleStart) {
		return nil, next, nil
	}
	stop := cycleStart.AddDate(0, 1, 0)
	// owed: a period starting at t belongs on this cycle's invoice.
	owed := func(t time.Time) bool {
		if it.Interval == "year" {
			return !t.After(cycleStart)
		}
		return t.Before(stop)
	}
	var out []Period
	for owed(next) {
		if it.ReleasedOn != nil && !next.Before(*it.ReleasedOn) {
			break
		}
		// The full period this one is part of: the item-year, or the
		// cycle (billing day to billing day) it starts in.
		from, to := next, next.AddDate(1, 0, 0)
		if it.Interval == "month" {
			from, to = Cycle(next, billingDay)
		}
		end := to
		if it.ReleasedOn != nil && it.ReleasedOn.Before(end) {
			end = *it.ReleasedOn
		}
		days, of := daysBetween(next, end), daysBetween(from, to)
		out = append(out, Period{Start: next, End: end, Days: days, Of: of, Partial: days != of})
		next = end
	}
	return out, next, nil
}

// daysBetween counts the days from a to b, both civil dates.
func daysBetween(a, b time.Time) int { return int(b.Sub(a).Hours()+12) / 24 }

// Prorate is a period's share of a price (OQ-48): price × days ÷ the
// period's days, rounded half up once, exactly, and the share to six
// places for the line. A whole period is the price.
func Prorate(price int64, p Period) (int64, string, error) {
	if price < 0 {
		return 0, "", fmt.Errorf("domain: a negative price, %d", price)
	}
	if p.Of <= 0 || p.Days <= 0 || p.Days > p.Of {
		return 0, "", fmt.Errorf("domain: %d days of %d isn't a period", p.Days, p.Of)
	}
	charge := halfUp(new(big.Int).Mul(big.NewInt(price), big.NewInt(int64(p.Days))), big.NewInt(int64(p.Of)))
	share := halfUp(big.NewInt(int64(p.Days)*1_000_000), big.NewInt(int64(p.Of)))
	return charge, fmt.Sprintf("%d.%06d", share/1_000_000, share%1_000_000), nil
}

// halfUp is n ÷ d rounded half up, for non-negative n and positive d.
func halfUp(n, d *big.Int) int64 {
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	if new(big.Int).Mul(r, big.NewInt(2)).Cmp(d) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// LineAmounts is a line's net and tax from its price (minor units): VAT
// split out of an inclusive price or added to an exclusive one at the
// pack's rate. A top-up request isn't taxable (data model §6).
func LineAmounts(price int64, inclusive, taxable bool, rate money.VATRateBasisPoints, cur money.Currency) (net, tax int64, err error) {
	if price < 0 {
		return 0, 0, fmt.Errorf("domain: a negative price, %d", price)
	}
	p := money.New(price, cur)
	if !taxable {
		return price, 0, nil
	}
	if inclusive {
		rev, vat, err := money.SplitVATInclusive(p, rate)
		if err != nil {
			return 0, 0, err
		}
		return rev.Minor(), vat.Minor(), nil
	}
	_, vat, err := money.AddVATExclusive(p, rate)
	if err != nil {
		return 0, 0, err
	}
	return price, vat.Minor(), nil
}

// TaxRate is a rate as the lines' numeric(6,4), from basis points.
func TaxRate(rate money.VATRateBasisPoints) string {
	return fmt.Sprintf("%d.%04d", rate/10000, rate%10000)
}

// RecurringKey is a cycle's rental invoice's source key (data model §6).
func RecurringKey(cycleStart time.Time) string {
	return "recurring:" + cycleStart.Format(time.DateOnly)
}

// TopupKey is a cycle's top-up request's source key (OQ-47).
func TopupKey(cycleStart time.Time) string { return "topup:" + cycleStart.Format(time.DateOnly) }
