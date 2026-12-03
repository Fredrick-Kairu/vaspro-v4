package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
)

var (
	mainXTS     = domain.AccountKey{Type: domain.MainWallet, Currency: "XTS"}
	smsXTS      = domain.AccountKey{Type: domain.ServiceWallet, ServiceCode: "sms", Currency: "XTS"}
	revenueXTS  = domain.AccountKey{Type: domain.Revenue, ServiceCode: "sms", Currency: "XTS"}
	vatXTS      = domain.AccountKey{Type: domain.TaxPayable, Currency: "XTS"}
	issuanceXTS = domain.AccountKey{Type: domain.SandboxIssuance, Currency: "XTS"}
	sandboxPay  = domain.AccountKey{Type: domain.ProviderClearing, Rail: "sandbox", Currency: "XTS"}
)

func TestIsSandboxCurrency(t *testing.T) {
	if !domain.IsSandboxCurrency("XTS") {
		t.Error("XTS is sandbox money")
	}
	for _, c := range []string{"KES", "TZS", "UGX", "xts", ""} {
		if domain.IsSandboxCurrency(c) {
			t.Errorf("%q isn't sandbox money", c)
		}
	}
}

func TestValidateAccountKey_Sandbox(t *testing.T) {
	for name, tc := range map[string]struct {
		key domain.AccountKey
		ok  bool
	}{
		"VASPRO's sandbox issuance in XTS":  {issuanceXTS, true},
		"a sandbox main wallet":             {mainXTS, true},
		"sandbox issuance in KES":           {domain.AccountKey{Type: domain.SandboxIssuance, Currency: "KES"}, false},
		"VAT payable in XTS (no VAT there)": {vatXTS, false},
	} {
		err := domain.ValidateAccountKey(tc.key)
		if tc.ok != (err == nil) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidatePosting_Sandbox(t *testing.T) {
	for name, tc := range map[string]struct {
		p  domain.Posting
		ok bool
	}{
		"the monthly credit":                           {domain.Posting{Type: domain.TxnSandboxCredit, Lines: []domain.Line{d(issuanceXTS, 100000), c(mainXTS, 100000)}}, true},
		"a sandbox top-up from the payments simulator": {domain.Posting{Type: domain.TxnTopup, Lines: []domain.Line{d(sandboxPay, 50000), c(mainXTS, 50000)}}, true},
		"a sandbox purchase":                           {domain.Posting{Type: domain.TxnTokenPurchase, Internal: true, Lines: []domain.Line{d(mainXTS, 80000), withTokens(c(smsXTS, 80000), "1000")}}, true},
		"sandbox usage with no VAT":                    {domain.Posting{Type: domain.TxnUsage, Internal: true, Lines: []domain.Line{withTokens(d(smsXTS, 304), "380"), c(revenueXTS, 304)}}, true},
		// Each currency balances, but money changes environment: a
		// conversion, refused.
		"XTS spent and KES credited in one posting": {domain.Posting{Type: domain.TxnTopup, Lines: []domain.Line{d(mainXTS, 100), c(sandboxPay, 100), d(mpesaKES, 100), c(mainKES, 100)}}, false},
		"the credit into a service wallet":          {domain.Posting{Type: domain.TxnSandboxCredit, Internal: true, Lines: []domain.Line{d(issuanceXTS, 100), withTokens(c(smsXTS, 100), "1")}}, false},
		"the credit from anywhere but issuance":     {domain.Posting{Type: domain.TxnSandboxCredit, Lines: []domain.Line{d(sandboxPay, 100), c(mainXTS, 100)}}, false},
		"the credit in KES":                         {domain.Posting{Type: domain.TxnSandboxCredit, Lines: []domain.Line{d(mpesaKES, 100), c(mainKES, 100)}}, false},
		"issuance used for anything but the credit": {domain.Posting{Type: domain.TxnTopup, Lines: []domain.Line{d(issuanceXTS, 100), c(mainXTS, 100)}}, false},
		"a reversal of sandbox money":               {domain.Posting{Type: domain.TxnReversal, Lines: []domain.Line{d(mainXTS, 100), c(issuanceXTS, 100)}}, false},
	} {
		err := domain.ValidatePosting(tc.p)
		if tc.ok && err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
		if !tc.ok && !errors.Is(err, domain.ErrInvalidPosting) {
			t.Errorf("%s: %v, want ErrInvalidPosting", name, err)
		}
	}
}

func TestSandboxCredit(t *testing.T) {
	for name, tc := range map[string]struct{ level, balance, want int64 }{
		"an empty wallet gets the level":       {100000, 0, 100000},
		"topped up to the level, not by it":    {100000, 30000, 70000},
		"exactly at the level gets nothing":    {100000, 100000, 0},
		"above it (a top-up) gets nothing":     {100000, 250000, 0},
		"a negative balance never adds beyond": {100000, -5, 100000},
	} {
		if got := domain.SandboxCredit(tc.level, tc.balance); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

func TestSandboxMonth(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		at          time.Time
		month       string
		resets, loc string
	}{
		"mid-month":                     {time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC), "2026-12", "2027-01-01T00:00:00+03:00", ""},
		"22:30 UTC on 30 Nov is 1 Dec":  {time.Date(2026, 11, 30, 22, 30, 0, 0, time.UTC), "2026-12", "2027-01-01T00:00:00+03:00", ""},
		"20:59:59 UTC on 30 Nov is Nov": {time.Date(2026, 11, 30, 20, 59, 59, 0, time.UTC), "2026-11", "2026-12-01T00:00:00+03:00", ""},
		"the year turns":                {time.Date(2027, 12, 31, 21, 0, 0, 0, time.UTC), "2028-01", "2028-02-01T00:00:00+03:00", ""},
	} {
		month, resets := domain.SandboxMonth(tc.at, nairobi)
		if month != tc.month || resets.Format(time.RFC3339) != tc.resets {
			t.Errorf("%s: %s, resets %s; want %s, %s", name, month, resets.Format(time.RFC3339), tc.month, tc.resets)
		}
	}
}
