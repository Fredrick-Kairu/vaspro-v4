package domain_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestUsageMonth(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		windowStart string
		want        string
	}{
		{"2026-11-30T20:55:00Z", "2026-11-01"}, // 23:55 on 30 Nov in Nairobi
		{"2026-11-30T21:00:00Z", "2026-12-01"}, // 00:00 on 1 Dec there, still 30 Nov in UTC
		{"2026-12-31T20:55:00Z", "2026-12-01"},
		{"2026-12-31T21:00:00Z", "2027-01-01"}, // the year turns
	} {
		at, _ := time.Parse(time.RFC3339, c.windowStart)
		got := domain.UsageMonth(at, nairobi)
		if got.Format(time.DateOnly) != c.want || got.Location() != time.UTC {
			t.Errorf("UsageMonth(%s) = %s, want %s (UTC midnight)", c.windowStart, got, c.want)
		}
	}
	if k := domain.UsageKey(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); k != "usage:2026-11" {
		t.Fatalf("UsageKey = %s", k)
	}
}

func TestUsageInvoice(t *testing.T) {
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	t.Run("VAT inclusive, all settled: paid", func(t *testing.T) {
		got, err := domain.UsageInvoice(nov, []domain.UsageAccrual{
			{ServiceCode: "whatsapp", Tokens: "12.5", NetMinor: 1078, TaxMinor: 172},
			{ServiceCode: "sms", Tokens: "380", NetMinor: 26207, TaxMinor: 4193},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := domain.UsageBill{
			Lines: []domain.UsageLine{
				{ServiceCode: "sms", Description: "SMS usage, November 2026", Tokens: "380", NetMinor: 26207, TaxMinor: 4193},
				{ServiceCode: "whatsapp", Description: "WhatsApp usage, November 2026", Tokens: "12.5", NetMinor: 1078, TaxMinor: 172},
			},
			SubtotalMinor: 27285, TaxMinor: 4365, TotalMinor: 31650, PaidMinor: 31650, Status: "paid",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	})
	t.Run("VAT exclusive with VAT left in the receivable: partially paid", func(t *testing.T) {
		got, err := domain.UsageInvoice(nov, []domain.UsageAccrual{
			{ServiceCode: "sms", Tokens: "380", NetMinor: 30400, TaxMinor: 4864, ReceivableMinor: 3864},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.TotalMinor != 35264 || got.PaidMinor != 31400 || got.Status != "partially_paid" {
			t.Fatalf("got %+v", got)
		}
	})
	for name, accruals := range map[string][]domain.UsageAccrual{
		"nothing":                    nil,
		"a month of zero":            {{ServiceCode: "sms", Tokens: "0"}},
		"more owed than the VAT":     {{ServiceCode: "sms", Tokens: "1", NetMinor: 100, TaxMinor: 16, ReceivableMinor: 17}},
		"a negative amount":          {{ServiceCode: "sms", Tokens: "1", NetMinor: -1}},
		"no service":                 {{Tokens: "1", NetMinor: 100}},
		"tokens that aren't decimal": {{ServiceCode: "sms", Tokens: "1e3", NetMinor: 100}},
	} {
		if _, err := domain.UsageInvoice(nov, accruals); !errors.Is(err, domain.ErrNoUsage) {
			t.Errorf("%s: %v, want ErrNoUsage", name, err)
		}
	}
}
