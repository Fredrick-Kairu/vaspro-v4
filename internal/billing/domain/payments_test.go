package domain_test

import (
	"errors"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestApplyPayment(t *testing.T) {
	cases := []struct {
		name       string
		inv        domain.InvoiceState
		amount     int64
		wantPaid   int64
		wantStatus string
		wantErr    error
	}{
		{"pays it all", domain.InvoiceState{Status: "issued", TotalMinor: 116000}, 116000, 116000, "paid", nil},
		{"pays part", domain.InvoiceState{Status: "issued", TotalMinor: 116000}, 16000, 16000, "partially_paid", nil},
		{"pays the rest", domain.InvoiceState{Status: "partially_paid", TotalMinor: 116000, PaidMinor: 16000}, 100000, 116000, "paid", nil},
		{"the rest after a credit note", domain.InvoiceState{Status: "issued", TotalMinor: 116000, CreditedMinor: 16000}, 100000, 100000, "paid", nil},
		{"overdue stays overdue in part", domain.InvoiceState{Status: "overdue", TotalMinor: 116000}, 1000, 1000, "overdue", nil},
		{"overdue paid", domain.InvoiceState{Status: "overdue", TotalMinor: 116000}, 116000, 116000, "paid", nil},
		{"more than is owed", domain.InvoiceState{Status: "issued", TotalMinor: 116000, PaidMinor: 100000}, 16001, 0, "", domain.ErrOverpaid},
		{"nothing", domain.InvoiceState{Status: "issued", TotalMinor: 116000}, 0, 0, "", domain.ErrNotPayable},
		{"already paid", domain.InvoiceState{Status: "paid", TotalMinor: 116000, PaidMinor: 116000}, 1, 0, "", domain.ErrNotPayable},
		{"void", domain.InvoiceState{Status: "void", TotalMinor: 116000}, 1, 0, "", domain.ErrNotPayable},
		{"a draft", domain.InvoiceState{Status: "draft", TotalMinor: 116000}, 1, 0, "", domain.ErrNotPayable},
	}
	for _, c := range cases {
		paid, status, err := domain.ApplyPayment(c.inv, c.amount)
		if !errors.Is(err, c.wantErr) || paid != c.wantPaid || status != c.wantStatus {
			t.Errorf("%s: %d %q %v, want %d %q %v", c.name, paid, status, err, c.wantPaid, c.wantStatus, c.wantErr)
		}
	}
	if got := (domain.InvoiceState{TotalMinor: 116000, PaidMinor: 16000, CreditedMinor: 1000}).Outstanding(); got != 99000 {
		t.Fatalf("Outstanding = %d", got)
	}
}

func TestWalletMayPay(t *testing.T) {
	for _, c := range []struct {
		kind, status string
		outstanding  int64
		want         bool
	}{
		{"recurring", "issued", 1, true},
		{"recurring", "overdue", 1, true},
		{"usage", "partially_paid", 1, true},
		{"one_off", "issued", 1, true},
		{"topup_request", "issued", 1, false}, // a top-up from the wallet into the wallet
		{"recurring", "paid", 0, false},
		{"recurring", "void", 1, false},
		{"recurring", "draft", 1, false},
		{"recurring", "issued", 0, false},
	} {
		if got := domain.WalletMayPay(c.kind, c.status, c.outstanding); got != c.want {
			t.Errorf("WalletMayPay(%s, %s, %d) = %v", c.kind, c.status, c.outstanding, got)
		}
	}
}
