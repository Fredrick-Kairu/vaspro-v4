//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
)

// TestPost_BillingShapes pins data model §6's postings, row by row, as
// the ledger's own contract (task 9.6, OQ-45): an invoice's issue (Dr
// receivable, Cr revenue per revenue code and VAT payable with its tax
// code), its void (the exact mirror, type reversal, reversing it), the
// wallet payment (9.7) and the credit note (9.9).
func TestPost_BillingShapes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	receivable := domain.AccountKey{Type: domain.Receivable, Currency: "KES"}
	main := domain.AccountKey{Type: domain.MainWallet, Currency: "KES"}
	clearing := domain.AccountKey{Type: domain.ProviderClearing, Rail: "mpesa_ke", Currency: "KES"}
	shortcode := domain.AccountKey{Type: domain.Revenue, ServiceCode: "shortcode", Currency: "KES"}
	plan := domain.AccountKey{Type: domain.Revenue, ServiceCode: "plan", Currency: "KES"}
	vat := domain.AccountKey{Type: domain.TaxPayable, Currency: "KES"}

	// An invoice of 11,600.00: 8,620.69 of shortcode rental and 1,379.31
	// of plan, net; 1,600.00 of VAT.
	issueLines := []domain.Line{
		{Account: receivable, Direction: domain.Debit, AmountMinor: 1160000},
		{Account: shortcode, Direction: domain.Credit, AmountMinor: 862069},
		{Account: plan, Direction: domain.Credit, AmountMinor: 137931},
		{Account: vat, Direction: domain.Credit, AmountMinor: 160000, TaxCode: "VAT"},
	}
	mirror := func(lines []domain.Line) []domain.Line {
		out := make([]domain.Line, len(lines))
		for i, l := range lines {
			if l.Direction == domain.Debit {
				l.Direction = domain.Credit
			} else {
				l.Direction = domain.Debit
			}
			out[i] = l
		}
		return out
	}
	post := func(tenant uuid.UUID, req app.PostRequest) (app.PostResult, error) {
		req.TenantID = &tenant
		if req.Description == "" {
			req.Description = "invoice"
		}
		return h.svc.Post(ctx, req)
	}
	balance := func(tenant *uuid.UUID, key domain.AccountKey) int64 {
		t.Helper()
		bals, err := h.svc.GetBalances(ctx, tenant)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range bals {
			if b.Account == key {
				return b.BalanceMinor
			}
		}
		return 0
	}
	invoice := uuid.New()
	issueReq := app.PostRequest{IdempotencyKey: "invoice:" + invoice.String(), Type: domain.TxnInvoice,
		ReferenceType: "invoice", ReferenceID: &invoice, Lines: issueLines}

	issued, err := post(tenant, issueReq)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if got := balance(&tenant, receivable); got != 1160000 {
		t.Fatalf("receivable %d after the issue, want 1160000", got)
	}
	if a, b := balance(nil, shortcode), balance(nil, plan); a != 862069 || b != 137931 {
		t.Fatalf("revenue shortcode %d, plan %d; want 862069 and 137931", a, b)
	}
	if got := balance(nil, vat); got != 160000 {
		t.Fatalf("VAT payable %d, want 160000", got)
	}
	if n := count(t, h, `SELECT count(*) FROM ledger.entries WHERE transaction_id = $1 AND tax_code = 'VAT'`, issued.TransactionID); n != 1 {
		t.Fatalf("%d VAT lines with tax code VAT, want 1", n)
	}
	if n := count(t, h, `SELECT count(*) FROM ledger.transactions WHERE id = $1 AND type = 'invoice'`, issued.TransactionID); n != 1 {
		t.Fatal("the issue isn't of type invoice")
	}
	if again, err := post(tenant, issueReq); err != nil || !again.Replayed || again.TransactionID != issued.TransactionID {
		t.Fatalf("a repeated issue = %+v, %v; want the same posting replayed", again, err)
	}
	// The ledger answers the lines with their tax codes, as billing reads them back.
	var taxed int
	for _, l := range issued.Lines {
		if l.Line.TaxCode == "VAT" {
			taxed++
		}
	}
	if taxed != 1 {
		t.Fatalf("%d posted lines with tax code VAT, want 1", taxed)
	}

	t.Run("refused voids", func(t *testing.T) {
		before := count(t, h, `SELECT count(*) FROM ledger.transactions`)
		cases := []struct {
			name   string
			tenant uuid.UUID
			req    app.PostRequest
			want   error
		}{
			{"not a mirror", tenant, app.PostRequest{IdempotencyKey: "void-a", Type: domain.TxnReversal, Voids: &issued.TransactionID,
				Lines: []domain.Line{{Account: receivable, Direction: domain.Credit, AmountMinor: 1160000}, {Account: shortcode, Direction: domain.Debit, AmountMinor: 1160000}}}, app.ErrValidation},
			{"amounts differ", tenant, app.PostRequest{IdempotencyKey: "void-b", Type: domain.TxnReversal, Voids: &issued.TransactionID,
				Lines: []domain.Line{{Account: receivable, Direction: domain.Credit, AmountMinor: 1000}, {Account: shortcode, Direction: domain.Debit, AmountMinor: 1000}}}, app.ErrValidation},
			{"the tax code dropped", tenant, app.PostRequest{IdempotencyKey: "void-c", Type: domain.TxnReversal, Voids: &issued.TransactionID,
				Lines: func() []domain.Line { l := mirror(issueLines); l[3].TaxCode = ""; return l }()}, app.ErrValidation},
			{"not a reversal", tenant, app.PostRequest{IdempotencyKey: "void-d", Type: domain.TxnAdjustment, Voids: &issued.TransactionID,
				Lines: mirror(issueLines)}, app.ErrValidation},
			{"another client's invoice", other, app.PostRequest{IdempotencyKey: "void-e", Type: domain.TxnReversal, Voids: &issued.TransactionID,
				Lines: mirror(issueLines)}, app.ErrNotFound},
		}
		for _, c := range cases {
			if _, err := post(c.tenant, c.req); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
		}
		// Not an invoice: a top-up can't be voided this way.
		topup, err := post(tenant, app.PostRequest{IdempotencyKey: "topup-1", Type: domain.TxnTopup,
			Lines: []domain.Line{{Account: clearing, Direction: domain.Debit, AmountMinor: 500}, {Account: main, Direction: domain.Credit, AmountMinor: 500}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: "void-f", Type: domain.TxnReversal, Voids: &topup.TransactionID,
			Lines: []domain.Line{{Account: clearing, Direction: domain.Credit, AmountMinor: 500}, {Account: main, Direction: domain.Debit, AmountMinor: 500}}}); !errors.Is(err, app.ErrValidation) {
			t.Errorf("voiding a top-up: %v, want a validation error", err)
		}
		if got := count(t, h, `SELECT count(*) FROM ledger.transactions`); got != before+1 {
			t.Fatalf("%d transactions after the refusals, want only the top-up added to %d", got, before)
		}
	})

	t.Run("void", func(t *testing.T) {
		voidReq := app.PostRequest{IdempotencyKey: "invoice_void:" + invoice.String(), Type: domain.TxnReversal,
			ReferenceType: "invoice", ReferenceID: &invoice, Voids: &issued.TransactionID, Lines: mirror(issueLines)}
		voided, err := post(tenant, voidReq)
		if err != nil {
			t.Fatalf("void: %v", err)
		}
		if n := count(t, h, `SELECT count(*) FROM ledger.transactions WHERE id = $1 AND type = 'reversal' AND reverses_id = $2`,
			voided.TransactionID, issued.TransactionID); n != 1 {
			t.Fatal("the void isn't a reversal of the issue")
		}
		for _, k := range []domain.AccountKey{shortcode, plan, vat} {
			if got := balance(nil, k); got != 0 {
				t.Fatalf("%s %s %d after the void, want 0", k.Type, k.ServiceCode, got)
			}
		}
		if got := balance(&tenant, receivable); got != 0 {
			t.Fatalf("receivable %d after the void, want 0", got)
		}
		if again, err := post(tenant, voidReq); err != nil || !again.Replayed || again.TransactionID != voided.TransactionID {
			t.Fatalf("a repeated void = %+v, %v; want a replay", again, err)
		}
		// The same key voiding something else is a conflict, not a replay.
		other := uuid.New()
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: voidReq.IdempotencyKey, Type: domain.TxnReversal,
			Voids: &other, Lines: mirror(issueLines)}); !errors.Is(err, app.ErrIdempotencyConflict) {
			t.Fatalf("the void's key for another transaction: %v, want a conflict", err)
		}
		// A second void under another key is refused: an invoice is voided once.
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: "void-again", Type: domain.TxnReversal,
			Voids: &issued.TransactionID, Lines: mirror(issueLines)}); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("a second void: %v, want a validation error", err)
		}
	})

	t.Run("payment and credit note", func(t *testing.T) {
		inv2 := uuid.New()
		lines := []domain.Line{
			{Account: receivable, Direction: domain.Debit, AmountMinor: 116000},
			{Account: shortcode, Direction: domain.Credit, AmountMinor: 100000},
			{Account: vat, Direction: domain.Credit, AmountMinor: 16000, TaxCode: "VAT"},
		}
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: "invoice:" + inv2.String(), Type: domain.TxnInvoice, Lines: lines}); err != nil {
			t.Fatal(err)
		}
		// Funds for the wallet payment.
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: "topup-2", Type: domain.TxnTopup,
			Lines: []domain.Line{{Account: clearing, Direction: domain.Debit, AmountMinor: 58000}, {Account: main, Direction: domain.Credit, AmountMinor: 58000}}}); err != nil {
			t.Fatal(err)
		}
		mainBefore := balance(&tenant, main)
		// Half paid from the main wallet (9.7).
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: "invoice_payment:wallet:" + inv2.String(), Type: domain.TxnInvoicePayment,
			Lines: []domain.Line{{Account: main, Direction: domain.Debit, AmountMinor: 58000}, {Account: receivable, Direction: domain.Credit, AmountMinor: 58000}}}); err != nil {
			t.Fatalf("wallet payment: %v", err)
		}
		if got := balance(&tenant, receivable); got != 58000 {
			t.Fatalf("receivable %d after half is paid, want 58000", got)
		}
		// The whole invoice credited (9.9): the unpaid half off the
		// receivable, the paid half back to the main wallet.
		if _, err := post(tenant, app.PostRequest{IdempotencyKey: "credit_note:" + uuid.NewString(), Type: domain.TxnRefund,
			Lines: []domain.Line{
				{Account: shortcode, Direction: domain.Debit, AmountMinor: 100000},
				{Account: vat, Direction: domain.Debit, AmountMinor: 16000, TaxCode: "VAT"},
				{Account: receivable, Direction: domain.Credit, AmountMinor: 58000},
				{Account: main, Direction: domain.Credit, AmountMinor: 58000},
			}}); err != nil {
			t.Fatalf("credit note: %v", err)
		}
		if got := balance(&tenant, receivable); got != 0 {
			t.Fatalf("receivable %d after the credit note, want 0", got)
		}
		if got := balance(&tenant, main); got != mainBefore {
			t.Fatalf("main wallet %d after the credit note, want %d back", got, mainBefore)
		}
		if a, b := balance(nil, shortcode), balance(nil, vat); a != 0 || b != 0 {
			t.Fatalf("revenue %d and VAT %d after the credit note, want 0", a, b)
		}
	})
}
