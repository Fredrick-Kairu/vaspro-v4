package domain

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// ErrNoUsage: a month's accruals that can't make a usage invoice.
var ErrNoUsage = errors.New("domain: no usage to invoice")

// UsageMonth is the month a settlement batch counts in: its window's
// start in the client's zone (data model §6, task 9.5), as the first
// day at UTC midnight, the form of usage_accruals.period_month.
func UsageMonth(windowStart time.Time, zone *time.Location) time.Time {
	local := windowStart.In(zone)
	return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// UsageKey is a month's usage invoice's source key, usage:<YYYY-MM>.
func UsageKey(month time.Time) string { return "usage:" + month.Format("2006-01") }

// UsageAccrual is a month's settled usage of one service.
type UsageAccrual struct {
	ServiceCode     string
	Tokens          string // decimal
	NetMinor        int64
	TaxMinor        int64
	ReceivableMinor int64 // VAT a VAT-exclusive settlement couldn't take from the main wallet
}

// UsageLine is one line of a usage invoice: a service's month.
type UsageLine struct {
	ServiceCode string
	Description string
	Tokens      string
	NetMinor    int64
	TaxMinor    int64
}

// UsageBill is a month's usage invoice.
type UsageBill struct {
	Lines         []UsageLine
	SubtotalMinor int64
	TaxMinor      int64
	TotalMinor    int64
	PaidMinor     int64
	Status        string // paid, or partially_paid while VAT is in the receivable
}

var (
	tokensPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,6})?$`)
	serviceNames  = map[string]string{"sms": "SMS", "whatsapp": "WhatsApp", "ussd": "USSD", "airtime": "Airtime"}
)

// UsageInvoice is a month's usage invoice from its accruals (your
// answers of 7 Dec): one line per service, its net and VAT as settled,
// so the total is what the ledger posted; issued paid for what the
// wallets paid, partially paid while VAT is left in the receivable.
func UsageInvoice(month time.Time, accruals []UsageAccrual) (UsageBill, error) {
	sorted := append([]UsageAccrual(nil), accruals...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ServiceCode < sorted[j].ServiceCode })
	var b UsageBill
	var owed int64
	for _, a := range sorted {
		switch {
		case a.ServiceCode == "":
			return UsageBill{}, fmt.Errorf("%w: an accrual with no service", ErrNoUsage)
		case !tokensPattern.MatchString(a.Tokens):
			return UsageBill{}, fmt.Errorf("%w: tokens %q", ErrNoUsage, a.Tokens)
		case a.NetMinor < 0 || a.TaxMinor < 0 || a.ReceivableMinor < 0 || a.ReceivableMinor > a.TaxMinor:
			return UsageBill{}, fmt.Errorf("%w: %s's amounts don't add up", ErrNoUsage, a.ServiceCode)
		}
		name, ok := serviceNames[a.ServiceCode]
		if !ok {
			name = a.ServiceCode
		}
		b.Lines = append(b.Lines, UsageLine{ServiceCode: a.ServiceCode, Description: name + " usage, " + month.Format("January 2006"),
			Tokens: a.Tokens, NetMinor: a.NetMinor, TaxMinor: a.TaxMinor})
		b.SubtotalMinor += a.NetMinor
		b.TaxMinor += a.TaxMinor
		owed += a.ReceivableMinor
	}
	b.TotalMinor = b.SubtotalMinor + b.TaxMinor
	if b.TotalMinor == 0 {
		return UsageBill{}, fmt.Errorf("%w: nothing settled", ErrNoUsage)
	}
	b.PaidMinor, b.Status = b.TotalMinor-owed, "paid"
	if owed > 0 {
		b.Status = "partially_paid"
	}
	return b, nil
}
