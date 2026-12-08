package domain_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestIssuePosting(t *testing.T) {
	lines := []domain.InvoiceLine{
		{RevenueCode: "shortcode", NetMinor: 431034, TaxMinor: 68966, TaxCode: "VAT"},
		{RevenueCode: "plan", NetMinor: 137931, TaxMinor: 22069, TaxCode: "VAT"},
		{RevenueCode: "shortcode", NetMinor: 431035, TaxMinor: 68965, TaxCode: "VAT"},
		{RevenueCode: "ussd", NetMinor: 1000, TaxMinor: 0}, // untaxed: no VAT
	}
	got, err := domain.IssuePosting(lines)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.LedgerLine{
		{AccountType: "receivable", Debit: true, AmountMinor: 1161000},
		{AccountType: "revenue", ServiceCode: "plan", AmountMinor: 137931},
		{AccountType: "revenue", ServiceCode: "shortcode", AmountMinor: 862069},
		{AccountType: "revenue", ServiceCode: "ussd", AmountMinor: 1000},
		{AccountType: "tax_payable", AmountMinor: 160000, TaxCode: "VAT"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("IssuePosting =\n%+v\nwant\n%+v", got, want)
	}

	void := domain.VoidPosting(got)
	for i, l := range void {
		if l.Debit == got[i].Debit || l.AmountMinor != got[i].AmountMinor || l.TaxCode != got[i].TaxCode || l.ServiceCode != got[i].ServiceCode {
			t.Fatalf("void line %d = %+v, not the mirror of %+v", i, l, got[i])
		}
	}
	if got[0].Debit != true {
		t.Fatal("VoidPosting changed the issue's lines")
	}
}

func TestIssuePosting_Refusals(t *testing.T) {
	cases := []struct {
		name  string
		lines []domain.InvoiceLine
	}{
		{"no lines", nil},
		{"a line with no revenue code (a top-up)", []domain.InvoiceLine{{NetMinor: 100}}},
		{"tax with no tax code", []domain.InvoiceLine{{RevenueCode: "plan", NetMinor: 100, TaxMinor: 16}}},
		{"a negative amount", []domain.InvoiceLine{{RevenueCode: "plan", NetMinor: -100}}},
		{"nothing to post", []domain.InvoiceLine{{RevenueCode: "plan"}}},
	}
	for _, c := range cases {
		if _, err := domain.IssuePosting(c.lines); !errors.Is(err, domain.ErrNotPostable) {
			t.Errorf("%s: %v, want ErrNotPostable", c.name, err)
		}
	}
}
