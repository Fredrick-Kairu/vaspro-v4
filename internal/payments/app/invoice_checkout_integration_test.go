//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/daraja"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/paylinks"
)

type invoiceHarness struct {
	*stkHarness
	billing *paylinks.Fake
}

func newInvoiceHarness(t *testing.T) *invoiceHarness {
	t.Helper()
	billing := paylinks.New()
	sh := newSTKHarness(t, func(d *app.Deps) { d.Billing = billing })
	return &invoiceHarness{stkHarness: sh, billing: billing}
}

// link sets a live link to an invoice of tenant owing owed, and returns
// its token.
func (ih *invoiceHarness) link(tenant uuid.UUID, kind, credits string, owed int64) (token string, l adapters.PayLink) {
	token = strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:43]
	l = adapters.PayLink{
		State: "live", LinkID: uuid.New(), LinkCreatedAt: ih.clk.Now().Add(-time.Minute), TenantID: tenant, InvoiceID: uuid.New(),
		Number: "VKE-INV-000042", Kind: kind, Credits: credits, CountryCode: "KE", Currency: "KES", BillToName: "Example Ltd",
		BillingEmail: "billing@example.com", SubtotalMinor: 30400, TaxMinor: 4864, TotalMinor: 35264, OutstandingMinor: owed, IssuedAt: ih.clk.Now().Add(-24 * time.Hour),
		Lines: []adapters.PayLinkLine{{Description: "SMS usage, November 2026", Quantity: "380", NetMinor: 30400, TaxMinor: 4864}},
	}
	ih.billing.Set(token, l)
	return token, l
}

// TestInvoiceCheckout: Pay now on payments' checkout (task 9.7-2, your
// answers of 7 Dec): the page shows the invoice; a push for its balance
// rounded up to whole shillings; the payment credits the receivable,
// keyed by the intent and referenced by the notice, and
// invoice_payment.posted tells billing once it's in the ledger.
func TestInvoiceCheckout(t *testing.T) {
	ih := newInvoiceHarness(t)
	ctx := context.Background()
	_, tenant := ih.client()
	token, l := ih.link(tenant, "recurring", "receivable", 35264)

	t.Run("the page shows the invoice and what the push asks", func(t *testing.T) {
		v, err := ih.svc.GetInvoiceCheckout(ctx, token)
		if err != nil || v.Status != "open" || v.Number != "VKE-INV-000042" || v.OutstandingMinor != 35264 || v.PayMinor != 35300 ||
			v.Payee != "VASPRO" || v.BillToName != "Example Ltd" || len(v.Lines) != 1 || v.TotalText != "352.64 KES" || v.PayText != "353.00 KES" {
			t.Fatalf("view %+v, %v", v, err)
		}
	})

	var intent uuid.UUID
	t.Run("paid: the receivable credited, billing told once", func(t *testing.T) {
		p, err := ih.svc.PayInvoiceCheckout(ctx, token, "k1", payer)
		if err != nil {
			t.Fatal(err)
		}
		ih.daraja.Wait()
		intent = p.ID
		got, err := ih.svc.GetInvoiceCheckoutPayment(ctx, token, p.ID)
		if err != nil || got.Status != "succeeded" || got.AmountMinor != 35300 {
			t.Fatalf("payment %+v, %v", got, err)
		}
		other, _ := ih.link(tenant, "recurring", "receivable", 116000)
		if _, err := ih.svc.GetInvoiceCheckoutPayment(ctx, other, p.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("another link read this link's payment: %v", err)
		}
		if n := count(t, ih.harness, `SELECT count(*) FROM payment_intents WHERE id = $1 AND purpose = 'invoice' AND invoice_id = $2
			AND credits = 'receivable'`, p.ID, l.InvoiceID); n != 1 {
			t.Fatal("the intent isn't the invoice's")
		}
		ps := ih.ledger.Postings()
		last := ps[len(ps)-1]
		if last.Kind != adapters.InvoicePayment || last.IntentID != p.ID || last.IdempotencyKey() != "invoice_payment:"+p.ID.String() ||
			last.AmountMinor != 35300 || ih.ledger.Receivable(tenant) != 35300 || ih.ledger.Credited(tenant) != 0 {
			t.Fatalf("posting %+v; receivable %d, wallet %d", last, ih.ledger.Receivable(tenant), ih.ledger.Credited(tenant))
		}
		data := assertEventValid(t, ih.harness, "invoice_payment.posted", p.ID)
		if data["invoice_id"] != l.InvoiceID.String() || data["amount_minor"] != float64(35300) || data["credits"] != "receivable" ||
			data["ledger_transaction_id"] == "" {
			t.Fatalf("event %v", data)
		}
		if data := assertEventValid(t, ih.harness, "payment_intent.succeeded", p.ID); data["purpose"] != "invoice" {
			t.Fatalf("payment_intent.succeeded %v", data)
		}
		// A later sweep posts nothing again and tells billing nothing more.
		if _, err := ih.svc.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if n := count(t, ih.harness, `SELECT count(*) FROM outbox_events WHERE event_type = 'invoice_payment.posted'`); n != 1 {
			t.Fatalf("%d invoice_payment.posted", n)
		}
	})

	t.Run("a replayed key doesn't prompt again", func(t *testing.T) {
		pushes := ih.daraja.Pushes()
		p, err := ih.svc.PayInvoiceCheckout(ctx, token, "k1", payer)
		if err != nil || p.ID != intent || ih.daraja.Pushes() != pushes {
			t.Fatalf("replay %+v, %v", p, err)
		}
	})

	t.Run("billing says paid, void, expired, revoked or unknown", func(t *testing.T) {
		for state, want := range map[string]error{"paid": app.ErrCheckoutPaid, "void": app.ErrNotFound, "expired": app.ErrNotFound,
			"revoked": app.ErrNotFound} {
			tok, _ := ih.link(tenant, "recurring", "receivable", 116000)
			ih.billing.SetState(tok, state)
			v, err := ih.svc.GetInvoiceCheckout(ctx, tok)
			if state == "revoked" {
				if !errors.Is(err, app.ErrNotFound) {
					t.Errorf("revoked: %+v, %v", v, err)
				}
			} else if err != nil || v.Status != state || v.Number != "" {
				t.Errorf("%s: %+v, %v", state, v, err)
			}
			before := ih.daraja.Pushes()
			if _, err := ih.svc.PayInvoiceCheckout(ctx, tok, uuid.NewString(), payer); !errors.Is(err, want) || ih.daraja.Pushes() != before {
				t.Errorf("paying a %s link: %v", state, err)
			}
		}
		if _, err := ih.svc.GetInvoiceCheckout(ctx, strings.Repeat("A", 43)); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("unknown: %v", err)
		}
		if _, err := ih.svc.GetInvoiceCheckout(ctx, "not a token"); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("malformed: %v", err)
		}
	})

	t.Run("five attempts a link at most", func(t *testing.T) {
		tok, _ := ih.link(tenant, "recurring", "receivable", 116000)
		for i := range 5 {
			ih.daraja.Next(daraja.Outcome{ResultCode: daraja.ResultCancelled})
			if _, err := ih.svc.PayInvoiceCheckout(ctx, tok, uuid.NewString(), payer); err != nil {
				t.Fatalf("attempt %d: %v", i+1, err)
			}
			ih.daraja.Wait()
		}
		before := count(t, ih.harness, `SELECT count(*) FROM payment_intents`)
		if _, err := ih.svc.PayInvoiceCheckout(ctx, tok, uuid.NewString(), payer); !errors.Is(err, app.ErrTooManyAttempts) {
			t.Fatalf("the sixth: %v", err)
		}
		if count(t, ih.harness, `SELECT count(*) FROM payment_intents`) != before {
			t.Fatal("the sixth attempt was recorded")
		}
	})

	t.Run("a top-up request credits the main wallet", func(t *testing.T) {
		tok, tl := ih.link(tenant, "topup_request", "main_wallet", 50000)
		p, err := ih.svc.PayInvoiceCheckout(ctx, tok, "k-top", payer)
		if err != nil {
			t.Fatal(err)
		}
		ih.daraja.Wait()
		if ih.ledger.Credited(tenant) != 50000 {
			t.Fatalf("wallet %d", ih.ledger.Credited(tenant))
		}
		if data := assertEventValid(t, ih.harness, "invoice_payment.posted", p.ID); data["credits"] != "main_wallet" || data["invoice_id"] != tl.InvoiceID.String() {
			t.Fatalf("event %v", data)
		}
	})

	t.Run("billing down or not configured", func(t *testing.T) {
		ih.billing.FailWith(adapters.ErrBillingUnavailable)
		if _, err := ih.svc.GetInvoiceCheckout(ctx, token); !errors.Is(err, adapters.ErrBillingUnavailable) {
			t.Fatalf("billing down: %v", err)
		}
		ih.billing.FailWith(nil)
		bare := newSTKHarness(t)
		if _, err := bare.svc.GetInvoiceCheckout(ctx, token); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("without billing: %v", err)
		}
	})
}

// TestInvoiceCheckout_LedgerDown: paid while the ledger was down, the
// sweep posts it and only then tells billing, once.
func TestInvoiceCheckout_LedgerDown(t *testing.T) {
	ih := newInvoiceHarness(t)
	ctx := context.Background()
	_, tenant := ih.client()
	token, _ := ih.link(tenant, "recurring", "receivable", 116000)
	ih.ledger.Fail()
	p, err := ih.svc.PayInvoiceCheckout(ctx, token, "k1", payer)
	if err != nil {
		t.Fatal(err)
	}
	ih.daraja.Wait()
	if n := count(t, ih.harness, `SELECT count(*) FROM outbox_events WHERE event_type = 'invoice_payment.posted'`); n != 0 {
		t.Fatal("billing told before the ledger has it")
	}
	ih.ledger.Recover()
	for range 2 {
		if _, err := ih.svc.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if ih.ledger.Receivable(tenant) != 116000 {
		t.Fatalf("receivable %d", ih.ledger.Receivable(tenant))
	}
	if n := count(t, ih.harness, `SELECT count(*) FROM outbox_events WHERE event_type = 'invoice_payment.posted' AND aggregate_id = $1`, p.ID); n != 1 {
		t.Fatalf("%d invoice_payment.posted", n)
	}
}
