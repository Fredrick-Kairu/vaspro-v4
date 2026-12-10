package domain

import (
	"errors"
	"fmt"
	"math/big"
)

// ErrOverCredit: a credit of nothing, or of more than is left of a line.
var ErrOverCredit = errors.New("domain: more than is left to credit")

// CreditableLine is an invoice line and what earlier credit notes took
// from it.
type CreditableLine struct {
	NetMinor, TaxMinor       int64
	CreditedNet, CreditedTax int64
}

// CreditLineTax is the VAT credited with net of a line (task 9.9, your
// answers of 7 Dec): the line's own share of its VAT, rounded half up
// once; all of what's left of its net takes all of what's left of its
// VAT, so a line credited in parts comes to exactly its VAT.
func CreditLineTax(l CreditableLine, net int64) (int64, error) {
	leftNet, leftTax := l.NetMinor-l.CreditedNet, l.TaxMinor-l.CreditedTax
	if net <= 0 || net > leftNet {
		return 0, fmt.Errorf("%w: %d of a line with %d left", ErrOverCredit, net, leftNet)
	}
	if net == leftNet {
		return leftTax, nil
	}
	if l.TaxMinor == 0 {
		return 0, nil
	}
	num := new(big.Int).Mul(big.NewInt(l.TaxMinor), big.NewInt(net))
	tax := roundHalfUpDiv(num, big.NewInt(l.NetMinor))
	if tax > leftTax {
		tax = leftTax
	}
	return tax, nil
}

func roundHalfUpDiv(num, den *big.Int) int64 {
	q, r := new(big.Int).QuoRem(num, den, new(big.Int))
	if new(big.Int).Mul(r, big.NewInt(2)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// CreditSplit is where a credit goes: what's still owed first (the
// receivable), the rest, money already paid, back to the main wallet.
func CreditSplit(owed, gross int64) (receivable, wallet int64) {
	receivable = min(owed, gross)
	if receivable < 0 {
		receivable = 0
	}
	return receivable, gross - receivable
}

// Credited is an invoice after a credit note: credited by the whole
// credit, paid less what went back to the wallet, so paid and credited
// never pass the total; an invoice left owing nothing is paid (there's
// no credited status: credited_minor says why).
func Credited(inv InvoiceState, receivable, wallet int64) (paid, credited int64, status string) {
	paid, credited = inv.PaidMinor-wallet, inv.CreditedMinor+receivable+wallet
	status = inv.Status
	if inv.TotalMinor-paid-credited <= 0 {
		status = "paid"
	}
	return paid, credited, status
}

// Creditable says whether an invoice can be credited: a rental, one-off
// or usage invoice once issued and not void; never a top-up request,
// which carries no revenue.
//
// Posted reports whether an invoice of kind is posted to the ledger when
// issued (task 9.6): rental invoices, and one-off invoices (another
// service's setup fees, task 10.5). Usage invoices and top-up requests
// aren't.
func Posted(kind string) bool { return kind == "recurring" || kind == "one_off" }

func Creditable(kind, status string) bool {
	switch status {
	case "issued", "partially_paid", "paid", "overdue":
		return kind == "recurring" || kind == "one_off" || kind == "usage"
	}
	return false
}

// CreditNotePosting is a credit note's posting (data model §6): Dr
// revenue per revenue code, in code order, and tax payable per tax
// code; Cr receivable for the part still owed, then the main wallet for
// the part already paid.
func CreditNotePosting(lines []InvoiceLine, receivable, wallet int64) ([]LedgerLine, error) {
	issue, err := IssuePosting(lines)
	if err != nil {
		return nil, err
	}
	if receivable < 0 || wallet < 0 || receivable+wallet != issue[0].AmountMinor {
		return nil, fmt.Errorf("%w: the parts %d and %d aren't the credit %d", ErrNotPostable, receivable, wallet, issue[0].AmountMinor)
	}
	out := VoidPosting(issue[1:])
	if receivable > 0 {
		out = append(out, LedgerLine{AccountType: "receivable", AmountMinor: receivable})
	}
	if wallet > 0 {
		out = append(out, LedgerLine{AccountType: "main_wallet", AmountMinor: wallet})
	}
	return out, nil
}
