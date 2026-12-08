//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func (h *harness) autoPay(t *testing.T, c client) {
	t.Helper()
	h.exec(t, `UPDATE billing_profiles SET auto_pay = true, auto_pay_sources = '{main_wallet}' WHERE tenant_id = $1`, c.id)
}

type paymentRow struct {
	Source string
	Amount int64
	Txn    uuid.UUID
}

func (h *harness) payments(t *testing.T, invoice uuid.UUID) []paymentRow {
	t.Helper()
	rows, err := h.super.Query(context.Background(), `SELECT source, amount_minor, ledger_transaction_id FROM invoice_payments
		WHERE invoice_id = $1 ORDER BY paid_at, id`, invoice)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []paymentRow
	for rows.Next() {
		var p paymentRow
		if err := rows.Scan(&p.Source, &p.Amount, &p.Txn); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func (h *harness) invoiceOf(t *testing.T, c client, kind string) invoice {
	t.Helper()
	for _, inv := range h.invoices(t, c) {
		if inv.Kind == kind {
			return inv
		}
	}
	t.Fatalf("no %s invoice", kind)
	return invoice{}
}

func (h *harness) attempted(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	return h.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND auto_pay_attempted_at IS NOT NULL`, id) == 1
}

// TestAutoPay: the main wallet pays a rental invoice in full once its
// issue posting is in (task 9.7, your answers of 7 Dec), all or
// nothing, once; a wallet that can't pay it all is left alone and the
// invoice falls back to Pay now. Top-up requests are never paid from it.
func TestAutoPay(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	funded, short, off := h.client(t, "KE", 1), h.client(t, "KE", 1), h.client(t, "KE", 1)
	for _, c := range []client{funded, short, off} {
		h.asset(t, c, "*384*1#", 116000, true, "2026-12-01")
	}
	h.recurringTopup(t, funded, 50000, "2026-12-01")
	h.autoPay(t, funded)
	h.autoPay(t, short)
	h.ledger.SetMainWallet(funded.id, 200000)
	h.ledger.SetMainWallet(short.id, 115999)
	h.ledger.SetMainWallet(off.id, 200000)
	run(t, h, dec1)

	t.Run("paid in full from the wallet", func(t *testing.T) {
		inv := h.invoiceOf(t, funded, "recurring")
		if inv.Status != "paid" {
			t.Fatalf("status %s, want paid", inv.Status)
		}
		ps := h.payments(t, inv.ID)
		p, ok := h.postingOf(t, "invoice_payment:wallet:"+inv.ID.String())
		if len(ps) != 1 || ps[0].Source != "auto_pay_wallet" || ps[0].Amount != 116000 || !ok {
			t.Fatalf("payments %+v, posted %v", ps, ok)
		}
		want := []domain.LedgerLine{{AccountType: "main_wallet", Debit: true, AmountMinor: 116000}, {AccountType: "receivable", AmountMinor: 116000}}
		if p.Type != "invoice_payment" || p.ReferenceID != inv.ID || len(p.Lines) != 2 || p.Lines[0] != want[0] || p.Lines[1] != want[1] {
			t.Fatalf("posting %+v", p)
		}
		if id, _ := h.ledger.Post(ctx, p); ps[0].Txn != id {
			t.Fatal("the payment doesn't record the ledger's transaction")
		}
		if h.ledger.MainWallet(funded.id) != 84000 {
			t.Fatalf("wallet %d, want 84000", h.ledger.MainWallet(funded.id))
		}
		if n := h.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND paid_minor = 116000 AND paid_at IS NOT NULL`, inv.ID); n != 1 {
			t.Fatal("the invoice doesn't record what was paid and when")
		}
		evs := h.events(t, "invoice.paid")
		if len(evs) != 1 {
			t.Fatalf("%d invoice.paid events", len(evs))
		}
		assertEventValid(t, evs[0])
		if !strings.Contains(string(evs[0].Data), `"auto_pay_wallet"`) {
			t.Fatalf("event %s", evs[0].Data)
		}
	})

	t.Run("a top-up request is never paid from the wallet", func(t *testing.T) {
		inv := h.invoiceOf(t, funded, "topup_request")
		if inv.Status != "issued" || len(h.payments(t, inv.ID)) != 0 {
			t.Fatalf("top-up request %s, payments %+v", inv.Status, h.payments(t, inv.ID))
		}
	})

	t.Run("a wallet that can't pay it all falls back", func(t *testing.T) {
		inv := h.invoiceOf(t, short, "recurring")
		if inv.Status != "issued" || len(h.payments(t, inv.ID)) != 0 || h.ledger.MainWallet(short.id) != 115999 {
			t.Fatalf("status %s, payments %+v, wallet %d", inv.Status, h.payments(t, inv.ID), h.ledger.MainWallet(short.id))
		}
		if !h.attempted(t, inv.ID) {
			t.Fatal("the attempt isn't recorded")
		}
		if !strings.Contains(h.logs.String(), "falls back to Pay now") {
			t.Fatal("the fallback isn't logged")
		}
		// Tried once: a funded wallet later isn't drawn on by the sweeper.
		h.ledger.SetMainWallet(short.id, 500000)
		if n, err := h.svc.AutoPayInvoices(ctx); err != nil || n != 0 {
			t.Fatalf("a later sweep paid %d, %v", n, err)
		}
		if len(h.payments(t, inv.ID)) != 0 {
			t.Fatal("auto-pay tried twice")
		}
	})

	t.Run("auto-pay off", func(t *testing.T) {
		inv := h.invoiceOf(t, off, "recurring")
		if inv.Status != "issued" || h.attempted(t, inv.ID) || h.ledger.MainWallet(off.id) != 200000 {
			t.Fatalf("status %s, attempted %v", inv.Status, h.attempted(t, inv.ID))
		}
	})
}

// TestAutoPay_LedgerDown: with the ledger down nothing is posted or
// tried; back up, the sweeps post the issue, then pay it, once.
func TestAutoPay_LedgerDown(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 116000, true, "2026-12-01")
	h.autoPay(t, c)
	h.ledger.SetMainWallet(c.id, 200000)
	h.ledger.FailWith(errors.New("ledger unavailable"))
	run(t, h, dec1)
	inv := h.invoiceOf(t, c, "recurring")
	if inv.Status != "issued" || h.attempted(t, inv.ID) {
		t.Fatalf("status %s, attempted %v with the ledger down", inv.Status, h.attempted(t, inv.ID))
	}
	h.ledger.FailWith(nil)
	if n, err := h.svc.AutoPayInvoices(ctx); err != nil || n != 0 {
		t.Fatalf("auto-pay before the issue posting: %d, %v", n, err)
	}
	if _, err := h.svc.PostInvoices(ctx); err != nil {
		t.Fatal(err)
	}
	warmPool(t, h.app, 8)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := h.svc.AutoPayInvoices(ctx); err != nil {
				t.Errorf("sweep: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ps := h.payments(t, inv.ID); len(ps) != 1 || h.ledger.MainWallet(c.id) != 84000 {
		t.Fatalf("payments %+v, wallet %d", ps, h.ledger.MainWallet(c.id))
	}
	if h.invoiceOf(t, c, "recurring").Status != "paid" || len(h.events(t, "invoice.paid")) != 1 {
		t.Fatal("not paid once")
	}
}

// TestPayInvoiceFromWallet: a member with billing:manage pays an open
// invoice from the main wallet, all or nothing, once (task 9.7).
func TestPayInvoiceFromWallet(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 116000, true, "2026-12-01")
	h.recurringTopup(t, c, 50000, "2026-12-01")
	run(t, h, dec1)
	inv, topup := h.invoiceOf(t, c, "recurring"), h.invoiceOf(t, c, "topup_request")
	manager, reader, stranger := uuid.New(), uuid.New(), uuid.New()
	h.accounts.AddMember(c.id, manager, app.PermBillingRead, app.PermBillingManage)
	h.accounts.AddMember(c.id, reader, app.PermBillingRead)

	if _, err := h.svc.PayInvoiceFromWallet(ctx, reader, c.id, inv.ID); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("a reader: %v", err)
	}
	if _, err := h.svc.PayInvoiceFromWallet(ctx, stranger, c.id, inv.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	other := h.client(t, "KE", 1)
	h.accounts.AddMember(other.id, manager, app.PermBillingRead, app.PermBillingManage)
	if _, err := h.svc.PayInvoiceFromWallet(ctx, manager, other.id, inv.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("another account's invoice: %v", err)
	}
	h.ledger.SetMainWallet(c.id, 100000)
	if _, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, inv.ID); !errors.Is(err, app.ErrInsufficientBalance) {
		t.Fatalf("a short wallet: %v", err)
	}
	if _, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, topup.ID); !errors.Is(err, app.ErrCannotPay) {
		t.Fatalf("a top-up request: %v", err)
	}
	if len(h.payments(t, inv.ID)) != 0 || len(h.payments(t, topup.ID)) != 0 || h.ledger.MainWallet(c.id) != 100000 {
		t.Fatal("a refused payment wrote something")
	}

	h.ledger.SetMainWallet(c.id, 300000)
	warmPool(t, h.app, 10)
	var wg sync.WaitGroup
	start := make(chan struct{})
	var paidOK int
	var mu sync.Mutex
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, inv.ID)
			switch {
			case err == nil && out.Status == "paid":
				mu.Lock()
				paidOK++
				mu.Unlock()
			case errors.Is(err, app.ErrCannotPay):
			default:
				t.Errorf("pay: %+v, %v", out, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	ps := h.payments(t, inv.ID)
	if len(ps) != 1 || ps[0].Source != "wallet" || h.ledger.MainWallet(c.id) != 184000 || paidOK < 1 {
		t.Fatalf("payments %+v, wallet %d, %d answered paid", ps, h.ledger.MainWallet(c.id), paidOK)
	}
	if evs := h.events(t, "invoice.paid"); len(evs) != 1 || !strings.Contains(string(evs[0].Data), `"source": "wallet"`) && !strings.Contains(string(evs[0].Data), `"source":"wallet"`) {
		t.Fatalf("invoice.paid events %d", len(evs))
	}
	if _, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, inv.ID); !errors.Is(err, app.ErrCannotPay) {
		t.Fatalf("paid again: %v", err)
	}
}

// TestPayInvoiceFromWallet_UsageRemainder: a usage invoice left partly
// paid by VAT in the receivable is paid off from the wallet.
func TestPayInvoiceFromWallet_UsageRemainder(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 15)
	if err := h.svc.HandleUsagePosted(ctx, usagePosted(t, c.id, batch{windowStart: "2026-11-03T08:00:00Z", tokens: "380",
		revenue: 30400, vat: 4864, toReceivabe: 3864})); err != nil {
		t.Fatal(err)
	}
	run(t, h, "2026-12-01T21:30:00Z")
	inv := h.invoiceOf(t, c, "usage")
	if inv.Status != "partially_paid" {
		t.Fatalf("usage invoice %s", inv.Status)
	}
	manager := uuid.New()
	h.accounts.AddMember(c.id, manager, app.PermBillingRead, app.PermBillingManage)
	h.ledger.SetMainWallet(c.id, 10000)
	out, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, inv.ID)
	if err != nil || out.Status != "paid" || out.PaidMinor != 35264 || out.OutstandingMinor != 0 {
		t.Fatalf("paid %+v, %v", out, err)
	}
	if ps := h.payments(t, inv.ID); len(ps) != 1 || ps[0].Amount != 3864 || h.ledger.MainWallet(c.id) != 6136 {
		t.Fatalf("payments %+v, wallet %d", ps, h.ledger.MainWallet(c.id))
	}
}

// TestInvoiceReads: a reader lists and reads the account's invoices,
// with lines, payments and what's owed; a stranger finds nothing.
func TestInvoiceReads(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 116000, true, "2026-12-01")
	h.recurringTopup(t, c, 50000, "2026-12-01")
	h.autoPay(t, c)
	h.ledger.SetMainWallet(c.id, 200000)
	run(t, h, dec1)
	reader, stranger := uuid.New(), uuid.New()
	h.accounts.AddMember(c.id, reader, app.PermBillingRead)

	page, err := h.svc.ListInvoices(ctx, reader, c.id, app.InvoiceFilter{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Next == nil {
		t.Fatalf("first page %+v, %v", page, err)
	}
	rest, err := h.svc.ListInvoices(ctx, reader, c.id, app.InvoiceFilter{Limit: 1, Cursor: page.Next})
	if err != nil || len(rest.Items) != 1 || rest.Items[0].ID == page.Items[0].ID {
		t.Fatalf("second page %+v, %v", rest, err)
	}
	paid, err := h.svc.ListInvoices(ctx, reader, c.id, app.InvoiceFilter{Status: "paid", Limit: 10})
	if err != nil || len(paid.Items) != 1 || paid.Items[0].Kind != "recurring" {
		t.Fatalf("paid invoices %+v, %v", paid, err)
	}
	inv, err := h.svc.GetInvoice(ctx, reader, c.id, paid.Items[0].ID)
	if err != nil || len(inv.Lines) != 1 || len(inv.Payments) != 1 || inv.Payments[0].Source != "auto_pay_wallet" ||
		inv.TotalMinor != 116000 || inv.OutstandingMinor != 0 || inv.Lines[0].NetMinor+inv.Lines[0].TaxMinor != 116000 {
		t.Fatalf("invoice %+v, %v", inv, err)
	}
	if _, err := h.svc.ListInvoices(ctx, stranger, c.id, app.InvoiceFilter{Limit: 10}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	if _, err := h.svc.GetInvoice(ctx, reader, c.id, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown invoice: %v", err)
	}
	if _, err := h.svc.ListInvoices(ctx, reader, c.id, app.InvoiceFilter{Status: "lost", Limit: 10}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("an unknown status: %v", err)
	}
}

// TestAutoPay_Card: auto-pay's sources in order (task 9.7b): the main
// wallet all or nothing, then the saved card, which billing asks
// payments to charge for the balance (card_charge.requested, once); a
// top-up request may be paid by card (into the main wallet), never from
// it. Payments' answer is recorded as auto_pay_card.
func TestAutoPay_Card(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	walletFirst, cardOnly, funded := h.client(t, "KE", 1), h.client(t, "KE", 1), h.client(t, "KE", 1)
	for _, c := range []client{walletFirst, cardOnly, funded} {
		h.asset(t, c, "*384*1#", 116000, true, "2026-12-01")
	}
	h.recurringTopup(t, walletFirst, 50000, "2026-12-01")
	h.recurringTopup(t, funded, 50000, "2026-12-01")
	cardA, cardB, cardC := uuid.New(), uuid.New(), uuid.New()
	// The wallet pays its rental invoice; its top-up request still goes to
	// the card, never the wallet it fills.
	h.exec(t, `UPDATE billing_profiles SET auto_pay = true, auto_pay_sources = '{main_wallet,card}', auto_pay_card_id = $2 WHERE tenant_id = $1`, funded.id, cardC)
	h.ledger.SetMainWallet(funded.id, 10000000)
	h.exec(t, `UPDATE billing_profiles SET auto_pay = true, auto_pay_sources = '{main_wallet,card}', auto_pay_card_id = $2 WHERE tenant_id = $1`, walletFirst.id, cardA)
	h.exec(t, `UPDATE billing_profiles SET auto_pay = true, auto_pay_sources = '{card}', auto_pay_card_id = $2 WHERE tenant_id = $1`, cardOnly.id, cardB)
	h.ledger.SetMainWallet(walletFirst.id, 1000)  // can't pay all of it
	h.ledger.SetMainWallet(cardOnly.id, 10000000) // not a source
	run(t, h, dec1)

	requests := map[string]map[string]any{}
	for _, e := range h.events(t, "card_charge.requested") {
		assertEventValid(t, e)
		var d map[string]any
		_ = json.Unmarshal(e.Data, &d)
		requests[d["invoice_id"].(string)] = d
	}
	rental, topup, other := h.invoiceOf(t, walletFirst, "recurring"), h.invoiceOf(t, walletFirst, "topup_request"), h.invoiceOf(t, cardOnly, "recurring")
	fundedTopup := h.invoiceOf(t, funded, "topup_request")
	if len(requests) != 4 {
		t.Fatalf("%d card charges asked, want 4: %v", len(requests), requests)
	}
	if got := h.invoiceOf(t, funded, "recurring"); got.Status != "paid" || h.ledger.MainWallet(funded.id) != 10000000-116000 {
		t.Fatalf("the funded wallet's rental: %s, wallet %d", got.Status, h.ledger.MainWallet(funded.id))
	}
	for inv, want := range map[uuid.UUID]struct {
		card    uuid.UUID
		amount  float64
		credits string
	}{rental.ID: {cardA, 116000, "receivable"}, topup.ID: {cardA, 50000, "main_wallet"}, other.ID: {cardB, 116000, "receivable"},
		fundedTopup.ID: {cardC, 50000, "main_wallet"}} {
		d := requests[inv.String()]
		if d["card_id"] != want.card.String() || d["amount_minor"] != want.amount || d["credits"] != want.credits {
			t.Fatalf("invoice %s: %v", inv, d)
		}
		if !h.attempted(t, inv) {
			t.Fatalf("invoice %s not marked tried", inv)
		}
	}
	if h.ledger.MainWallet(walletFirst.id) != 1000 || h.ledger.MainWallet(cardOnly.id) != 10000000 {
		t.Fatal("a wallet was drawn on")
	}
	if n, err := h.svc.AutoPayInvoices(ctx); err != nil || n != 0 || len(h.events(t, "card_charge.requested")) != 4 {
		t.Fatalf("a later sweep: %d, %v, %d requests", n, err, len(h.events(t, "card_charge.requested")))
	}

	raw, intent := paymentPosted(t, cardOnly.id, other.ID, 116000, "receivable")
	var env events.Envelope
	_ = json.Unmarshal(raw, &env)
	var d map[string]any
	_ = json.Unmarshal(env.Data, &d)
	d["source"] = "auto_pay_card"
	env.Data, _ = json.Marshal(d)
	raw, _ = json.Marshal(env)
	if err := h.svc.HandleInvoicePaymentPosted(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if ps := h.payments(t, other.ID); len(ps) != 1 || ps[0].Source != "auto_pay_card" {
		t.Fatalf("payments %+v (intent %s)", ps, intent)
	}
}
