package domain

import (
	"errors"
	"fmt"
	"sort"
)

// ErrNotPostable: an invoice whose lines can't make an issue posting.
var ErrNotPostable = errors.New("domain: the invoice can't be posted")

// InvoiceLine is what the issue posting needs of an invoice line.
type InvoiceLine struct {
	RevenueCode string
	NetMinor    int64
	TaxMinor    int64
	TaxCode     string
}

// LedgerLine is one line of a ledger posting, by the ledger's account
// key (its owner follows the type: receivable is the client's, revenue
// and tax payable VASPRO's).
type LedgerLine struct {
	AccountType string
	ServiceCode string
	Debit       bool
	AmountMinor int64
	TaxCode     string
}

// IssuePosting is an invoice's issue posting (data model §6, task 9.6):
// Dr receivable for the total; Cr revenue per revenue code, in code
// order; Cr tax payable per tax code. Top-up lines have no revenue code
// and are never posted.
func IssuePosting(lines []InvoiceLine) ([]LedgerLine, error) {
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: no lines", ErrNotPostable)
	}
	revenue, tax := map[string]int64{}, map[string]int64{}
	var total int64
	for i, l := range lines {
		switch {
		case l.RevenueCode == "":
			return nil, fmt.Errorf("%w: line %d has no revenue code", ErrNotPostable, i)
		case l.NetMinor < 0 || l.TaxMinor < 0:
			return nil, fmt.Errorf("%w: line %d has a negative amount", ErrNotPostable, i)
		case l.TaxMinor > 0 && l.TaxCode == "":
			return nil, fmt.Errorf("%w: line %d has tax but no tax code", ErrNotPostable, i)
		}
		revenue[l.RevenueCode] += l.NetMinor
		if l.TaxMinor > 0 {
			tax[l.TaxCode] += l.TaxMinor
		}
		total += l.NetMinor + l.TaxMinor
	}
	if total == 0 {
		return nil, fmt.Errorf("%w: nothing to post", ErrNotPostable)
	}
	out := []LedgerLine{{AccountType: "receivable", Debit: true, AmountMinor: total}}
	for _, code := range sortedKeys(revenue) {
		if revenue[code] > 0 {
			out = append(out, LedgerLine{AccountType: "revenue", ServiceCode: code, AmountMinor: revenue[code]})
		}
	}
	for _, code := range sortedKeys(tax) {
		out = append(out, LedgerLine{AccountType: "tax_payable", AmountMinor: tax[code], TaxCode: code})
	}
	return out, nil
}

// VoidPosting is a void's posting: the issue's exact mirror (OQ-45).
func VoidPosting(issue []LedgerLine) []LedgerLine {
	out := make([]LedgerLine, len(issue))
	for i, l := range issue {
		l.Debit = !l.Debit
		out[i] = l
	}
	return out
}

func sortedKeys(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
