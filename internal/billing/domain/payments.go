package domain

import (
	"errors"
	"fmt"
)

var (
	// ErrNotPayable: the invoice isn't open, or the amount is nothing.
	ErrNotPayable = errors.New("domain: the invoice can't take this payment")
	// ErrOverpaid: more than the invoice still owes.
	ErrOverpaid = errors.New("domain: more than the invoice owes")
)

// InvoiceState is what a payment needs of an invoice.
type InvoiceState struct {
	Status        string
	TotalMinor    int64
	PaidMinor     int64
	CreditedMinor int64
}

// Outstanding is what the invoice still owes.
func (i InvoiceState) Outstanding() int64 { return i.TotalMinor - i.PaidMinor - i.CreditedMinor }

var openStatuses = map[string]bool{"issued": true, "partially_paid": true, "overdue": true}

// ApplyPayment is an open invoice after a payment of amount (task 9.7):
// paid once nothing is owed; otherwise partially paid, or still overdue.
func ApplyPayment(inv InvoiceState, amount int64) (paid int64, status string, err error) {
	if !openStatuses[inv.Status] || amount <= 0 {
		return 0, "", fmt.Errorf("%w: %s, %d", ErrNotPayable, inv.Status, amount)
	}
	if amount > inv.Outstanding() {
		return 0, "", fmt.Errorf("%w: %d against %d owed", ErrOverpaid, amount, inv.Outstanding())
	}
	paid = inv.PaidMinor + amount
	switch {
	case paid+inv.CreditedMinor == inv.TotalMinor:
		status = "paid"
	case inv.Status == "overdue":
		status = "overdue"
	default:
		status = "partially_paid"
	}
	return paid, status, nil
}

// WalletMayPay: whether the main wallet may pay an invoice (§6): an open
// one that still owes something, never a top-up request, which is a
// request to put money into that wallet.
func WalletMayPay(kind, status string, outstanding int64) bool {
	return kind != "topup_request" && openStatuses[status] && outstanding > 0
}
