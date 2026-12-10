//go:build integration

package app_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

// setupFee is applications' invoice for an approved shortcode on
// Safaricom (task 10.5, OQ-54): KES 5,000.00 VAT inclusive, due 7 days
// after delivery (the pack's payment window, not the profile's terms).
func setupFee(tenant uuid.UUID) app.SourceInvoice {
	return app.SourceInvoice{TenantID: tenant, SourceKey: "application_item:" + uuid.NewString(),
		Description: "Shortcode 29001 on Safaricom: setup fee", AmountMinor: 500000, PricesIncludeTax: true,
		RevenueCode: "shortcode", Currency: "KES", PaymentTermsDays: 7}
}

func TestSourceInvoice_IssuedOncePerSource(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.exec(t, `UPDATE billing_profiles SET payment_terms_days = 30 WHERE tenant_id = $1`, c.id)
	req := setupFee(c.id)

	got, err := h.svc.IssueSourceInvoice(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Number != "VKE-INV-000001" {
		t.Fatalf("issued %+v", got)
	}
	var kind, status, etims, revenue, taxCode string
	var total, net, tax int64
	var terms int
	if err := h.super.QueryRow(ctx, `SELECT i.kind, i.status, i.etims_status, i.total_minor, i.payment_terms_days,
		l.revenue_code, l.tax_code, l.net_minor, l.tax_minor
		FROM invoices i JOIN invoice_lines l ON l.invoice_id = i.id WHERE i.id = $1`, got.InvoiceID).
		Scan(&kind, &status, &etims, &total, &terms, &revenue, &taxCode, &net, &tax); err != nil {
		t.Fatal(err)
	}
	if kind != "one_off" || status != "issued" || etims != "pending" || total != 500000 || terms != 7 ||
		revenue != "shortcode" || taxCode != "VAT" || net != 431034 || tax != 68966 {
		t.Fatalf("the invoice: %s %s %s %d terms %d; line %s %s %d + %d", kind, status, etims, total, terms, revenue, taxCode, net, tax)
	}

	again, err := h.svc.IssueSourceInvoice(ctx, req)
	if err != nil || again != got {
		t.Fatalf("the same source again: %+v, %v; want %+v", again, err, got)
	}
	twin := setupFee(c.id)
	var wg sync.WaitGroup
	warmPool(t, h.app, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.svc.IssueSourceInvoice(ctx, twin); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := h.count(t, `SELECT count(*) FROM invoices WHERE source_key = $1`, twin.SourceKey); n != 1 {
		t.Fatalf("%d invoices for one source issued ten times at once", n)
	}

	t.Run("posted to the ledger like a rental invoice", func(t *testing.T) {
		if _, err := h.svc.PostInvoices(ctx); err != nil {
			t.Fatal(err)
		}
		if n := h.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND ledger_transaction_id IS NOT NULL`, got.InvoiceID); n != 1 {
			t.Fatal("the one-off invoice wasn't posted")
		}
	})

	t.Run("the ledger down at issue: the sweeper posts it", func(t *testing.T) {
		h.ledger.FailWith(errors.New("ledger down"))
		late, err := h.svc.IssueSourceInvoice(ctx, setupFee(c.id))
		h.ledger.FailWith(nil)
		if err != nil {
			t.Fatal(err)
		}
		if n := h.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND ledger_transaction_id IS NULL`, late.InvoiceID); n != 1 {
			t.Fatal("posted with the ledger down")
		}
		if _, err := h.svc.PostInvoices(ctx); err != nil {
			t.Fatal(err)
		}
		if n := h.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND ledger_transaction_id IS NOT NULL`, late.InvoiceID); n != 1 {
			t.Fatal("the sweeper didn't post the one-off invoice")
		}
	})

	for name, change := range map[string]func(*app.SourceInvoice){
		"another currency":              func(r *app.SourceInvoice) { r.Currency = "TZS" },
		"nothing to charge":             func(r *app.SourceInvoice) { r.AmountMinor = 0 },
		"an unknown revenue":            func(r *app.SourceInvoice) { r.RevenueCode = "airtime" },
		"no terms":                      func(r *app.SourceInvoice) { r.PaymentTermsDays = 0 },
		"terms of 91 days":              func(r *app.SourceInvoice) { r.PaymentTermsDays = 91 },
		"a source key of billing's own": func(r *app.SourceInvoice) { r.SourceKey = "recurring:2026-12-01" },
		"no description":                func(r *app.SourceInvoice) { r.Description = " " },
	} {
		t.Run(name, func(t *testing.T) {
			bad := setupFee(c.id)
			change(&bad)
			if _, err := h.svc.IssueSourceInvoice(ctx, bad); !errors.Is(err, app.ErrValidation) {
				t.Fatalf("got %v, want ErrValidation", err)
			}
			if n := h.count(t, `SELECT count(*) FROM invoices WHERE source_key = $1`, bad.SourceKey); n != 0 {
				t.Fatal("a refused request wrote an invoice")
			}
		})
	}
	if _, err := h.svc.IssueSourceInvoice(ctx, setupFee(uuid.New())); !errors.Is(err, app.ErrNoProfile) {
		t.Fatalf("an account with no billing profile: %v", err)
	}
}

func TestSourceInvoice_DueFromItsOwnTerms(t *testing.T) {
	h := newDeliveryHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.exec(t, `UPDATE billing_profiles SET payment_terms_days = 30 WHERE tenant_id = $1`, c.id)
	got, err := h.svc.IssueSourceInvoice(ctx, setupFee(c.id))
	if err != nil {
		t.Fatal(err)
	}
	h.exec(t, `UPDATE invoices SET etims_status = 'accepted', etims_number = 'KRACU/' || id, etims_signature = 'SIG', etims_receipt = '{}',
		etims_invoice_no = abs(hashtext(id::text)) WHERE id = $1`, got.InvoiceID)
	h.deliverAt(t, at("2026-12-09T06:00:00Z"))
	d := h.delivered(t, "invoices", got.InvoiceID)
	if d.DueAt == nil || !d.DueAt.Equal(at("2026-12-16T06:00:00Z")) {
		t.Fatalf("due %v, want 7 days from delivery (the invoice's terms, not the profile's 30)", d.DueAt)
	}
	for _, e := range h.events(t, "invoice.issued") {
		assertEventValid(t, e)
	}
}

func TestCreditSourceInvoice_ClearsALapse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	req := setupFee(c.id)
	inv, err := h.svc.IssueSourceInvoice(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.PostInvoices(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.CreditSourceInvoice(ctx, c.id, "nope:"+uuid.NewString(), "Payment window lapsed"); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown source: %v", err)
	}

	note, err := h.svc.CreditSourceInvoice(ctx, c.id, req.SourceKey, "Payment window lapsed")
	if err != nil {
		t.Fatal(err)
	}
	var raisedBy, status, number, invStatus string
	var created, approved *uuid.UUID
	var net, tax, receivable, wallet, credited int64
	if err := h.super.QueryRow(ctx, `SELECT n.raised_by, n.status, n.number, n.created_by, n.approved_by, n.net_minor, n.tax_minor,
		n.receivable_minor, n.wallet_credit_minor, i.status, i.credited_minor
		FROM credit_notes n JOIN invoices i ON i.id = n.invoice_id WHERE n.id = $1`, note).
		Scan(&raisedBy, &status, &number, &created, &approved, &net, &tax, &receivable, &wallet, &invStatus, &credited); err != nil {
		t.Fatal(err)
	}
	if raisedBy != "lapse" || status != "issued" || number != "VKE-CN-000001" || created != nil || approved != nil ||
		net != 431034 || tax != 68966 || receivable != 500000 || wallet != 0 || invStatus != "paid" || credited != 500000 {
		t.Fatalf("the lapse's note: %s %s %s by %v/%v, %d + %d (%d, %d); invoice %s credited %d",
			raisedBy, status, number, created, approved, net, tax, receivable, wallet, invStatus, credited)
	}
	again, err := h.svc.CreditSourceInvoice(ctx, c.id, req.SourceKey, "Payment window lapsed")
	if err != nil || again != note {
		t.Fatalf("crediting again: %v, %v; want the same note", again, err)
	}
	if n := h.count(t, `SELECT count(*) FROM credit_notes WHERE invoice_id = $1`, inv.InvoiceID); n != 1 {
		t.Fatalf("%d credit notes", n)
	}
	if _, err := h.svc.PostInvoices(ctx); err != nil {
		t.Fatal(err)
	}
	if n := h.count(t, `SELECT count(*) FROM credit_notes WHERE id = $1 AND ledger_transaction_id IS NOT NULL`, note); n != 1 {
		t.Fatal("the lapse's credit note wasn't posted")
	}

	t.Run("anything paid stops it", func(t *testing.T) {
		paid := setupFee(c.id)
		inv, err := h.svc.IssueSourceInvoice(ctx, paid)
		if err != nil {
			t.Fatal(err)
		}
		h.exec(t, `UPDATE invoices SET paid_minor = 100, status = 'partially_paid' WHERE id = $1`, inv.InvoiceID)
		if _, err := h.svc.CreditSourceInvoice(ctx, c.id, paid.SourceKey, "Payment window lapsed"); !errors.Is(err, app.ErrInvoicePaid) {
			t.Fatalf("a partly paid invoice: %v", err)
		}
		if n := h.count(t, `SELECT count(*) FROM credit_notes WHERE invoice_id = $1`, inv.InvoiceID); n != 0 {
			t.Fatal("a partly paid invoice was credited")
		}
	})
}
