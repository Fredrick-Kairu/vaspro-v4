//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
)

const payBase = "https://pay.example.test"

func tokenOf(t *testing.T, url string) string {
	t.Helper()
	tok, ok := strings.CutPrefix(url, payBase+"/pay/i/")
	if !ok || !domain.ValidPayLinkToken(tok) {
		t.Fatalf("link %q isn't %s/pay/i/<token>", url, payBase)
	}
	return tok
}

// paymentPosted is payments' invoice_payment.posted.
func paymentPosted(t *testing.T, tenant, invoice uuid.UUID, amount int64, credits string) ([]byte, uuid.UUID) {
	t.Helper()
	intent := uuid.New()
	env, err := events.New(uuid.New(), "invoice_payment.posted", 1, tenant, time.Now().UTC(), "", map[string]any{
		"tenant_id": tenant, "intent_id": intent, "invoice_id": invoice, "amount_minor": amount, "currency": "KES",
		"credits": credits, "ledger_transaction_id": uuid.New(), "receipt": "SKL0000001", "paid_at": time.Now().UTC().Format(time.RFC3339),
		"source": "pay_now",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEventValid(t, env)
	raw, _ := json.Marshal(env)
	return raw, intent
}

// TestPayLinks: a Pay now link is a random token, only its hash kept;
// one live link per invoice; it works until the invoice is paid or
// voided, or it expires after 30 days (task 9.7-2, your answers of 7 Dec).
func TestPayLinks(t *testing.T) {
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

	if _, err := h.svc.CreateInvoicePayLink(ctx, reader, c.id, inv.ID); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("a reader: %v", err)
	}
	if _, err := h.svc.CreateInvoicePayLink(ctx, stranger, c.id, inv.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	first, err := h.svc.CreateInvoicePayLink(ctx, manager, c.id, inv.ID)
	if err != nil || !first.ExpiresAt.Equal(at(dec1).Add(30*24*time.Hour)) {
		t.Fatalf("link %+v, %v", first, err)
	}
	tok := tokenOf(t, first.URL)
	if n := h.count(t, `SELECT count(*) FROM pay_links WHERE token_hash = $1 AND status = 'active'`, domain.PayLinkHash(tok)); n != 1 {
		t.Fatal("the link isn't stored by its token's hash")
	}
	if n := h.count(t, `SELECT count(*) FROM pay_links WHERE position($1::bytea IN token_hash) > 0`, []byte(tok)); n != 0 {
		t.Fatal("the token itself is stored")
	}

	t.Run("live", func(t *testing.T) {
		got, err := h.svc.ResolvePayLink(ctx, tok)
		if err != nil || got.State != "live" || got.InvoiceID != inv.ID || got.TenantID != c.id || got.Number != inv.Number ||
			got.OutstandingMinor != 116000 || got.Credits != "receivable" || got.BillToName != "Example Ltd" || got.BillingEmail != "billing@example.com" || len(got.Lines) != 1 ||
			got.CountryCode != "KE" || got.Currency != "KES" || !got.LinkCreatedAt.Equal(at(dec1)) {
			t.Fatalf("resolved %+v, %v", got, err)
		}
		if n := h.count(t, `SELECT count(*) FROM pay_links WHERE last_opened_at IS NOT NULL`); n != 1 {
			t.Fatal("opening isn't stamped")
		}
	})

	t.Run("refusals", func(t *testing.T) {
		if got, err := h.svc.ResolvePayLink(ctx, strings.Repeat("A", 43)); err != nil || got.State != "unknown" {
			t.Fatalf("a token billing never gave: %+v, %v", got, err)
		}
		for _, bad := range []string{"", "short", tok + "x", strings.Repeat("!", 43)} {
			if _, err := h.svc.ResolvePayLink(ctx, bad); !errors.Is(err, app.ErrValidation) {
				t.Errorf("malformed %q: %v", bad, err)
			}
		}
	})

	t.Run("a top-up request credits the main wallet", func(t *testing.T) {
		l, err := h.svc.CreateInvoicePayLink(ctx, manager, c.id, topup.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := h.svc.ResolvePayLink(ctx, tokenOf(t, l.URL)); err != nil || got.Credits != "main_wallet" || got.Kind != "topup_request" {
			t.Fatalf("resolved %+v, %v", got, err)
		}
	})

	t.Run("a newer link revokes the old", func(t *testing.T) {
		second, err := h.svc.CreateInvoicePayLink(ctx, manager, c.id, inv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := h.svc.ResolvePayLink(ctx, tok); got.State != "revoked" || got.InvoiceID != uuid.Nil {
			t.Fatalf("the old link %+v", got)
		}
		tok = tokenOf(t, second.URL)
		if got, _ := h.svc.ResolvePayLink(ctx, tok); got.State != "live" {
			t.Fatalf("the new link %+v", got)
		}
	})

	t.Run("expires after 30 days", func(t *testing.T) {
		h.clk.Set(at(dec1).Add(30*24*time.Hour - time.Second))
		if got, _ := h.svc.ResolvePayLink(ctx, tok); got.State != "live" {
			t.Fatalf("a second early: %s", got.State)
		}
		h.clk.Set(at(dec1).Add(30 * 24 * time.Hour))
		if got, _ := h.svc.ResolvePayLink(ctx, tok); got.State != "expired" {
			t.Fatalf("at 30 days: %s", got.State)
		}
		h.clk.Set(at(dec1))
	})

	t.Run("works once: stops when paid", func(t *testing.T) {
		raw, _ := paymentPosted(t, c.id, inv.ID, 116000, "receivable")
		if err := h.svc.HandleInvoicePaymentPosted(ctx, raw); err != nil {
			t.Fatal(err)
		}
		if got, _ := h.svc.ResolvePayLink(ctx, tok); got.State != "paid" {
			t.Fatalf("after payment: %s", got.State)
		}
		if n := h.count(t, `SELECT count(*) FROM pay_links WHERE invoice_id = $1 AND status = 'used'`, inv.ID); n != 1 {
			t.Fatal("the link isn't marked used")
		}
		if _, err := h.svc.CreateInvoicePayLink(ctx, manager, c.id, inv.ID); !errors.Is(err, app.ErrCannotPay) {
			t.Fatalf("a link for a paid invoice: %v", err)
		}
	})

	t.Run("stops when voided", func(t *testing.T) {
		c2 := h.client(t, "KE", 1)
		h.asset(t, c2, "*384*2#", 116000, true, "2026-12-01")
		run(t, h, "2026-12-01T21:30:00Z") // 2 Dec: the second client is due on its cycle
		inv2 := h.invoiceOf(t, c2, "recurring")
		h.accounts.AddMember(c2.id, manager, app.PermBillingRead, app.PermBillingManage)
		l, err := h.svc.CreateInvoicePayLink(ctx, manager, c2.id, inv2.ID)
		if err != nil {
			t.Fatal(err)
		}
		staff, session := uuid.New(), uuid.New()
		h.identity.AddStaff(staff)
		h.identity.StepUp(staff, session)
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv2.ID, "Raised in error"); err != nil {
			t.Fatal(err)
		}
		if got, _ := h.svc.ResolvePayLink(ctx, tokenOf(t, l.URL)); got.State != "void" {
			t.Fatalf("after the void: %s", got.State)
		}
		if n := h.count(t, `SELECT count(*) FROM pay_links WHERE invoice_id = $1 AND status = 'revoked'`, inv2.ID); n != 1 {
			t.Fatal("the void doesn't revoke the link")
		}
	})
}

// TestInvoicePaymentPosted: payments' Pay now payments recorded against
// the invoice once (task 9.7-2): in full, in part, rounded up (the excess
// to the main wallet), after a void (all to the main wallet), and a
// top-up request's.
func TestInvoicePaymentPosted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 116000, true, "2026-12-01")
	h.recurringTopup(t, c, 50000, "2026-12-01")
	run(t, h, dec1)
	inv, topup := h.invoiceOf(t, c, "recurring"), h.invoiceOf(t, c, "topup_request")
	status := func(id uuid.UUID) (string, int64) {
		t.Helper()
		var s string
		var paid int64
		if err := h.super.QueryRow(ctx, `SELECT status::text, paid_minor FROM invoices WHERE id = $1`, id).Scan(&s, &paid); err != nil {
			t.Fatal(err)
		}
		return s, paid
	}

	t.Run("in part, then the rest rounded up, once each", func(t *testing.T) {
		part, intent := paymentPosted(t, c.id, inv.ID, 16000, "receivable")
		for range 3 {
			if err := h.svc.HandleInvoicePaymentPosted(ctx, part); err != nil {
				t.Fatal(err)
			}
		}
		if s, paid := status(inv.ID); s != "partially_paid" || paid != 16000 {
			t.Fatalf("after part: %s %d", s, paid)
		}
		ps := h.payments(t, inv.ID)
		if len(ps) != 1 || ps[0].Source != "pay_now" || ps[0].Amount != 16000 {
			t.Fatalf("payments %+v", ps)
		}
		if n := h.count(t, `SELECT count(*) FROM invoice_payments WHERE payment_intent_id = $1`, intent); n != 1 {
			t.Fatal("the payment doesn't name its intent")
		}
		evs := h.events(t, "invoice.partially_paid")
		if len(evs) != 1 {
			t.Fatalf("%d invoice.partially_paid", len(evs))
		}
		assertEventValid(t, evs[0])

		// 1,000.00 owed; the push was rounded up to 1,001.
		rest, restIntent := paymentPosted(t, c.id, inv.ID, 100100, "receivable")
		for range 2 { // redelivered once it's paid: nothing more moves
			if err := h.svc.HandleInvoicePaymentPosted(ctx, rest); err != nil {
				t.Fatal(err)
			}
		}
		if s, paid := status(inv.ID); s != "paid" || paid != 116000 {
			t.Fatalf("after the rest: %s %d", s, paid)
		}
		if ps := h.payments(t, inv.ID); len(ps) != 2 || ps[1].Amount != 100000 {
			t.Fatalf("payments %+v: the second applies only what was owed", ps)
		}
		p, ok := h.postingOf(t, "invoice_overpayment:"+restIntent.String())
		if !ok || p.Type != "adjustment" || len(p.Lines) != 2 ||
			p.Lines[0] != (domain.LedgerLine{AccountType: "receivable", Debit: true, AmountMinor: 100}) ||
			p.Lines[1] != (domain.LedgerLine{AccountType: "main_wallet", AmountMinor: 100}) {
			t.Fatalf("the excess posting %+v, %v", p, ok)
		}
		if h.ledger.MainWallet(c.id) != 100 || !strings.Contains(h.logs.String(), "more than the invoice owed") {
			t.Fatal("the excess didn't reach the main wallet, logged")
		}
		evs = h.events(t, "invoice.paid")
		if len(evs) != 1 || !strings.Contains(string(evs[0].Data), "pay_now") {
			t.Fatalf("%d invoice.paid", len(evs))
		}
	})

	t.Run("a top-up request", func(t *testing.T) {
		raw, intent := paymentPosted(t, c.id, topup.ID, 50000, "main_wallet")
		if err := h.svc.HandleInvoicePaymentPosted(ctx, raw); err != nil {
			t.Fatal(err)
		}
		if s, paid := status(topup.ID); s != "paid" || paid != 50000 {
			t.Fatalf("top-up request %s %d", s, paid)
		}
		if _, ok := h.postingOf(t, "invoice_overpayment:"+intent.String()); ok {
			t.Fatal("a top-up request's money moved again: it's in the wallet already")
		}
	})

	t.Run("after a void, all of it to the main wallet", func(t *testing.T) {
		c2 := h.client(t, "KE", 1)
		h.asset(t, c2, "*384*2#", 116000, true, "2026-12-01")
		run(t, h, "2026-12-01T21:30:00Z")
		inv2 := h.invoiceOf(t, c2, "recurring")
		staff, session := uuid.New(), uuid.New()
		h.identity.AddStaff(staff)
		h.identity.StepUp(staff, session)
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv2.ID, "Raised in error"); err != nil {
			t.Fatal(err)
		}
		raw, intent := paymentPosted(t, c2.id, inv2.ID, 116000, "receivable")
		if err := h.svc.HandleInvoicePaymentPosted(ctx, raw); err != nil {
			t.Fatal(err)
		}
		if s, paid := status(inv2.ID); s != "void" || paid != 0 || len(h.payments(t, inv2.ID)) != 0 {
			t.Fatalf("void invoice %s %d", s, paid)
		}
		if p, ok := h.postingOf(t, "invoice_overpayment:"+intent.String()); !ok || p.Lines[0].AmountMinor != 116000 || h.ledger.MainWallet(c2.id) != 116000 {
			t.Fatalf("all of it to the wallet: %+v, %v", p, ok)
		}
	})

	t.Run("retried, writing nothing", func(t *testing.T) {
		raw, _ := paymentPosted(t, c.id, uuid.New(), 100, "receivable")
		if err := h.svc.HandleInvoicePaymentPosted(ctx, raw); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("an unknown invoice: %v", err)
		}
		c3 := h.client(t, "KE", 1)
		h.asset(t, c3, "*384*3#", 116000, true, "2026-12-01")
		run(t, h, "2026-12-02T21:30:00Z")
		inv3 := h.invoiceOf(t, c3, "recurring")
		over, _ := paymentPosted(t, c3.id, inv3.ID, 116100, "receivable")
		h.ledger.FailWith(errors.New("ledger unavailable"))
		if err := h.svc.HandleInvoicePaymentPosted(ctx, over); err == nil {
			t.Fatal("the excess couldn't be posted, yet the payment was taken")
		}
		if s, paid := status(inv3.ID); s != "issued" || paid != 0 {
			t.Fatalf("with the ledger down: %s %d", s, paid)
		}
		h.ledger.FailWith(nil)
		if err := h.svc.HandleInvoicePaymentPosted(ctx, over); err != nil {
			t.Fatal(err)
		}
		if s, paid := status(inv3.ID); s != "paid" || paid != 116000 {
			t.Fatalf("on the retry: %s %d", s, paid)
		}
		if err := h.svc.HandleInvoicePaymentPosted(ctx, []byte("{")); err != nil {
			t.Fatalf("malformed: %v", err)
		}
	})
}
