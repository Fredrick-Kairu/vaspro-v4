package domain_test

import (
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// TestCreditLineTax: a credited line's VAT (task 9.9, your answers of 7
// Dec): the line's own share, half up; all of what's left of the net
// takes all of what's left of the VAT; never more than is left.
func TestCreditLineTax(t *testing.T) {
	line := domain.CreditableLine{NetMinor: 862069, TaxMinor: 137931} // 10,000.00 inclusive at 16%
	for _, c := range []struct {
		name      string
		l         domain.CreditableLine
		net, want int64
	}{
		{"all of it", line, 862069, 137931},
		{"half, rounded half up", line, 431034, 68965}, // 137931 × 431034 / 862069 = 68965.0…
		{"a sliver", line, 1, 0},                       // 0.16, rounded to 0
		{"three units", line, 3, 0},                    // 0.48
		{"four units", line, 4, 1},                     // 0.64
		{"the rest after half", domain.CreditableLine{NetMinor: 862069, TaxMinor: 137931, CreditedNet: 431034, CreditedTax: 68965}, 431035, 68966},
		{"no VAT on the line", domain.CreditableLine{NetMinor: 1000}, 500, 0},
		// A unit at a time: each share rounds to 0, so the last takes the 1.
		{"the last unit takes the last of the VAT", domain.CreditableLine{NetMinor: 3, TaxMinor: 1, CreditedNet: 2}, 1, 1},
		{"a huge line, exact", domain.CreditableLine{NetMinor: math.MaxInt64 / 2, TaxMinor: math.MaxInt64 / 4}, math.MaxInt64 / 4, math.MaxInt64 / 8},
	} {
		got, err := domain.CreditLineTax(c.l, c.net)
		if err != nil || got != c.want {
			t.Errorf("%s: %d, %v; want %d", c.name, got, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		l   domain.CreditableLine
		net int64
	}{
		"more than the line":          {line, 862070},
		"more than is left":           {domain.CreditableLine{NetMinor: 862069, TaxMinor: 137931, CreditedNet: 862000}, 70},
		"nothing":                     {line, 0},
		"a negative amount":           {line, -1},
		"a line already all credited": {domain.CreditableLine{NetMinor: 100, TaxMinor: 16, CreditedNet: 100, CreditedTax: 16}, 1},
	} {
		if _, err := domain.CreditLineTax(c.l, c.net); !errors.Is(err, domain.ErrOverCredit) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestCreditSplit and TestCredited: what's owed is credited first, the
// rest goes back to the main wallet; paid plus credited never passes the
// total, and an invoice left owing nothing is paid.
func TestCreditSplit(t *testing.T) {
	for _, c := range []struct{ owed, gross, receivable, wallet int64 }{
		{116000, 16000, 16000, 0}, {116000, 116000, 116000, 0}, {50000, 116000, 50000, 66000}, {0, 16000, 0, 16000},
	} {
		r, w := domain.CreditSplit(c.owed, c.gross)
		if r != c.receivable || w != c.wallet {
			t.Errorf("owed %d, credit %d: %d + %d; want %d + %d", c.owed, c.gross, r, w, c.receivable, c.wallet)
		}
	}
	for _, c := range []struct {
		name               string
		inv                domain.InvoiceState
		receivable, wallet int64
		paid, credited     int64
		status             string
	}{
		{"part of an unpaid invoice", domain.InvoiceState{Status: "issued", TotalMinor: 116000}, 16000, 0, 0, 16000, "issued"},
		{"all of an overdue one", domain.InvoiceState{Status: "overdue", TotalMinor: 116000}, 116000, 0, 0, 116000, "paid"},
		{"the rest of a partly paid one", domain.InvoiceState{Status: "partially_paid", TotalMinor: 116000, PaidMinor: 50000}, 66000, 0, 50000, 66000, "paid"},
		{"part of a paid one", domain.InvoiceState{Status: "paid", TotalMinor: 116000, PaidMinor: 116000}, 0, 16000, 100000, 16000, "paid"},
		{"a partly paid one, both parts", domain.InvoiceState{Status: "partially_paid", TotalMinor: 116000, PaidMinor: 100000}, 16000, 20000, 80000, 36000, "paid"},
	} {
		paid, credited, status := domain.Credited(c.inv, c.receivable, c.wallet)
		if paid != c.paid || credited != c.credited || status != c.status {
			t.Errorf("%s: paid %d credited %d %s; want %d %d %s", c.name, paid, credited, status, c.paid, c.credited, c.status)
		}
		if paid+credited > c.inv.TotalMinor {
			t.Errorf("%s: paid and credited pass the total", c.name)
		}
	}
}

// TestCreditable: rental, one-off and usage invoices, once issued and
// not void; never a top-up request.
func TestCreditable(t *testing.T) {
	for _, c := range []struct {
		kind, status string
		want         bool
	}{
		{"recurring", "issued", true}, {"recurring", "paid", true}, {"one_off", "overdue", true}, {"usage", "partially_paid", true},
		{"recurring", "void", false}, {"recurring", "draft", false}, {"topup_request", "issued", false},
	} {
		if got := domain.Creditable(c.kind, c.status); got != c.want {
			t.Errorf("%s %s: %v", c.kind, c.status, got)
		}
	}
}

// TestCreditNotePosting: §6's credit note posting: Dr revenue per code
// and VAT per tax code, Cr receivable, then the main wallet.
func TestCreditNotePosting(t *testing.T) {
	lines := []domain.InvoiceLine{
		{RevenueCode: "ussd", NetMinor: 10000, TaxMinor: 1600, TaxCode: "VAT"},
		{RevenueCode: "plan", NetMinor: 5000, TaxMinor: 800, TaxCode: "VAT"},
		{RevenueCode: "ussd", NetMinor: 2000, TaxMinor: 320, TaxCode: "VAT"},
	}
	got, err := domain.CreditNotePosting(lines, 15000, 4720)
	want := []domain.LedgerLine{
		{AccountType: "revenue", ServiceCode: "plan", Debit: true, AmountMinor: 5000},
		{AccountType: "revenue", ServiceCode: "ussd", Debit: true, AmountMinor: 12000},
		{AccountType: "tax_payable", Debit: true, AmountMinor: 2720, TaxCode: "VAT"},
		{AccountType: "receivable", AmountMinor: 15000},
		{AccountType: "main_wallet", AmountMinor: 4720},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("posting\n got %+v, %v\nwant %+v", got, err, want)
	}
	if got, _ := domain.CreditNotePosting(lines, 19720, 0); len(got) != 4 || got[3].AccountType != "receivable" {
		t.Fatalf("all against the receivable: %+v", got)
	}
	for name, c := range map[string]struct {
		lines              []domain.InvoiceLine
		receivable, wallet int64
	}{
		"parts that don't add up": {lines, 15000, 4000},
		"no lines":                {nil, 0, 0},
		"no revenue code":         {[]domain.InvoiceLine{{NetMinor: 100}}, 100, 0},
		"tax with no tax code":    {[]domain.InvoiceLine{{RevenueCode: "ussd", NetMinor: 100, TaxMinor: 16}}, 116, 0},
	} {
		if _, err := domain.CreditNotePosting(c.lines, c.receivable, c.wallet); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
