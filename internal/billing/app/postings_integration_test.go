//go:build integration

package app_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// postingOf is what the ledger was asked to post under a key.
func (h *harness) postingOf(t *testing.T, key string) (adapters.Posting, bool) {
	t.Helper()
	var found []adapters.Posting
	for _, p := range h.ledger.Postings() {
		if p.Key == key {
			found = append(found, p)
		}
	}
	if len(found) > 1 {
		t.Fatalf("%d postings under %s", len(found), key)
	}
	if len(found) == 0 {
		return adapters.Posting{}, false
	}
	return found[0], true
}

// expectedIssue is the issue posting worked out from the invoice's
// stored lines: receivable for the total, revenue per code, VAT.
func (h *harness) expectedIssue(t *testing.T, invoice uuid.UUID) []domain.LedgerLine {
	t.Helper()
	rows, err := h.super.Query(context.Background(), `SELECT revenue_code, sum(net_minor), sum(tax_minor)
		FROM invoice_lines WHERE invoice_id = $1 GROUP BY revenue_code ORDER BY revenue_code`, invoice)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var total, vat int64
	var revenue []domain.LedgerLine
	for rows.Next() {
		var code string
		var net, tax int64
		if err := rows.Scan(&code, &net, &tax); err != nil {
			t.Fatal(err)
		}
		revenue = append(revenue, domain.LedgerLine{AccountType: "revenue", ServiceCode: code, AmountMinor: net})
		total += net + tax
		vat += tax
	}
	out := append([]domain.LedgerLine{{AccountType: "receivable", Debit: true, AmountMinor: total}}, revenue...)
	return append(out, domain.LedgerLine{AccountType: "tax_payable", AmountMinor: vat, TaxCode: "VAT"})
}

func (h *harness) postingIDs(t *testing.T, invoice uuid.UUID) (issue, void *uuid.UUID) {
	t.Helper()
	if err := h.super.QueryRow(context.Background(), `SELECT ledger_transaction_id, void_transaction_id FROM invoices WHERE id = $1`,
		invoice).Scan(&issue, &void); err != nil {
		t.Fatal(err)
	}
	return issue, void
}

// TestPostings_AfterTheRun: the run posts each issued rental invoice to
// the ledger once it has committed (data model §6, task 9.6): Dr
// receivable, Cr revenue per revenue code, Cr VAT with its tax code,
// key invoice:<invoice>. A top-up request is never posted, and later
// runs and sweeps post nothing again.
func TestPostings_AfterTheRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 500000, true, "2026-12-01")
	h.subscribe(t, c, h.plan(t, "Starter plan", "month", 100000), "2026-12-01")
	h.recurringTopup(t, c, 200000, "2026-12-01")
	run(t, h, dec1)

	invs := h.invoices(t, c)
	if len(invs) != 2 {
		t.Fatalf("%d invoices, want a rental invoice and a top-up request", len(invs))
	}
	var rental, topup invoice
	for _, inv := range invs {
		if inv.Kind == "recurring" {
			rental = inv
		} else {
			topup = inv
		}
	}
	p, ok := h.postingOf(t, "invoice:"+rental.ID.String())
	if !ok {
		t.Fatal("the rental invoice wasn't posted")
	}
	if p.TenantID != c.id || p.Type != "invoice" || p.ReferenceType != "invoice" || p.ReferenceID != rental.ID ||
		p.Currency != "KES" || p.Voids != nil || p.Description != rental.Number {
		t.Fatalf("posting %+v", p)
	}
	want := h.expectedIssue(t, rental.ID)
	if !reflect.DeepEqual(p.Lines, want) {
		t.Fatalf("lines\n%+v\nwant\n%+v", p.Lines, want)
	}
	if p.Lines[0].AmountMinor != rental.Total || len(p.Lines) != 4 || p.Lines[1].ServiceCode != "plan" || p.Lines[2].ServiceCode != "ussd" {
		t.Fatalf("lines %+v for a total of %d: want receivable, plan, ussd, VAT", p.Lines, rental.Total)
	}
	issue, _ := h.postingIDs(t, rental.ID)
	if issue == nil {
		t.Fatal("the invoice doesn't record its posting")
	}
	if id, _ := h.ledger.Post(ctx, p); *issue != id {
		t.Fatalf("recorded posting %s, the ledger's %s", issue, id)
	}
	if _, ok := h.postingOf(t, "invoice:"+topup.ID.String()); ok {
		t.Fatal("a top-up request was posted")
	}
	if tp, _ := h.postingIDs(t, topup.ID); tp != nil {
		t.Fatal("a top-up request records a posting")
	}

	calls := h.ledger.Calls
	run(t, h, "2026-12-01T21:30:00Z")
	if n, err := h.svc.PostInvoices(ctx); err != nil || n != 0 {
		t.Fatalf("a later sweep posted %d, %v", n, err)
	}
	if h.ledger.Calls != calls {
		t.Fatalf("the ledger was called %d more times with nothing to post", h.ledger.Calls-calls)
	}
}

// TestPostings_LedgerDown: with the ledger down, the run still issues;
// nothing is posted and nothing recorded. Once it's back, sweeps post
// each invoice exactly once, even four at once.
func TestPostings_LedgerDown(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var clients []client
	for i := range 3 {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*"+string(rune('1'+i))+"#", 100000, true, "2026-12-01")
		clients = append(clients, c)
	}
	h.ledger.FailWith(errors.New("ledger unavailable"))
	sum := run(t, h, dec1)
	if sum.ClientsBilled != 3 || sum.ClientsFailed != 0 {
		t.Fatalf("run %+v: the ledger being down must not fail the run", sum)
	}
	for _, c := range clients {
		inv := h.invoices(t, c)[0]
		if inv.Status != "issued" {
			t.Fatalf("invoice %s, want issued", inv.Status)
		}
		if issue, _ := h.postingIDs(t, inv.ID); issue != nil {
			t.Fatal("a posting recorded while the ledger was down")
		}
	}
	if len(h.ledger.Postings()) != 0 {
		t.Fatal("posted while down")
	}
	if !strings.Contains(h.logs.String(), "ledger unavailable") {
		t.Fatal("the failed posting isn't logged")
	}
	if _, err := h.svc.PostInvoices(ctx); err == nil {
		t.Fatal("a sweep with the ledger down reports no error")
	}

	h.ledger.FailWith(nil)
	warmPool(t, h.app, 8)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := h.svc.PostInvoices(ctx); err != nil {
				t.Errorf("sweep: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := len(h.ledger.Postings()); got != 3 {
		t.Fatalf("%d postings, want 3", got)
	}
	for _, c := range clients {
		inv := h.invoices(t, c)[0]
		p, ok := h.postingOf(t, "invoice:"+inv.ID.String())
		if !ok {
			t.Fatalf("invoice %s not posted", inv.Number)
		}
		issue, _ := h.postingIDs(t, inv.ID)
		if id, _ := h.ledger.Post(ctx, p); issue == nil || *issue != id {
			t.Fatalf("invoice %s records %v, the ledger posted %s", inv.Number, issue, id)
		}
	}
	if n, err := h.svc.PostInvoices(ctx); err != nil || n != 0 {
		t.Fatalf("a later sweep posted %d, %v", n, err)
	}
}

// TestVoidInvoice: staff void an unpaid invoice that eTIMS hasn't
// accepted, with step-up and a reason (OQ-45; your answers of 7 Dec).
// The void posting is the issue's mirror, type reversal, key
// invoice_void:<invoice>; invoice.voided goes to the client.
func TestVoidInvoice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 500000, true, "2026-12-01")
	run(t, h, dec1)
	inv := h.invoices(t, c)[0]
	staff, session, stranger := uuid.New(), uuid.New(), uuid.New()
	h.identity.AddStaff(staff)
	const reason = "Billed for a code released before the cycle"

	status := func() string {
		t.Helper()
		var s string
		if err := h.super.QueryRow(ctx, `SELECT status FROM invoices WHERE id = $1`, inv.ID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("refusals write nothing", func(t *testing.T) {
		if _, err := h.svc.VoidInvoice(ctx, stranger, session, inv.ID, reason); !errors.Is(err, app.ErrNotStaff) {
			t.Errorf("not staff: %v", err)
		}
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, reason); !errors.Is(err, app.ErrStepUpRequired) {
			t.Errorf("no step-up: %v", err)
		}
		h.identity.StepUp(staff, session)
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, "  "); !errors.Is(err, app.ErrValidation) {
			t.Errorf("no reason: %v", err)
		}
		if _, err := h.svc.VoidInvoice(ctx, staff, session, uuid.New(), reason); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("an unknown invoice: %v", err)
		}
		for name, change := range map[string]string{
			"partly paid":     `UPDATE invoices SET status = 'partially_paid', paid_minor = 100 WHERE id = $1`,
			"partly credited": `UPDATE invoices SET credited_minor = 100 WHERE id = $1`, // a credit note leaves it issued
			"accepted by eTIMS": `UPDATE invoices SET etims_status = 'accepted', etims_number = 'KRA-1', etims_signature = 'SIG', etims_receipt = '{}',
				etims_invoice_no = 1 WHERE id = $1`,
		} {
			tx, err := h.super.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, change, inv.ID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, reason); !errors.Is(err, app.ErrCannotVoid) {
				t.Errorf("%s: %v, want ErrCannotVoid", name, err)
			}
			h.exec(t, `UPDATE invoices SET status = 'issued', paid_minor = 0, credited_minor = 0, etims_status = 'pending', etims_number = NULL WHERE id = $1`, inv.ID)
		}
		if status() != "issued" || len(h.events(t, "invoice.voided")) != 0 {
			t.Fatal("a refused void changed the invoice or wrote an event")
		}
		if _, ok := h.postingOf(t, "invoice_void:"+inv.ID.String()); ok {
			t.Fatal("a refused void was posted")
		}
	})

	t.Run("void", func(t *testing.T) {
		out, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, reason)
		if err != nil || out.Status != "void" || out.VoidReason != reason || out.Number != inv.Number {
			t.Fatalf("voided %+v, %v", out, err)
		}
		if n := h.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND voided_by = $2 AND void_reason = $3`, inv.ID, staff, reason); n != 1 {
			t.Fatal("the invoice doesn't record who voided it and why")
		}
		evs := h.events(t, "invoice.voided")
		if len(evs) != 1 {
			t.Fatalf("%d invoice.voided events", len(evs))
		}
		assertEventValid(t, evs[0])
		issue, void := h.postingIDs(t, inv.ID)
		p, ok := h.postingOf(t, "invoice_void:"+inv.ID.String())
		if !ok || void == nil || issue == nil {
			t.Fatalf("the void wasn't posted: %v, %v", issue, void)
		}
		if p.Type != "reversal" || p.Voids == nil || *p.Voids != *issue || p.ReferenceID != inv.ID {
			t.Fatalf("void posting %+v", p)
		}
		if !reflect.DeepEqual(p.Lines, domain.VoidPosting(h.expectedIssue(t, inv.ID))) {
			t.Fatalf("void lines %+v aren't the issue's mirror", p.Lines)
		}
		if !strings.Contains(h.logs.String(), staff.String()) {
			t.Fatal("no audit line naming the staff member")
		}
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, reason); !errors.Is(err, app.ErrCannotVoid) {
			t.Fatalf("voided again: %v", err)
		}
		if len(h.events(t, "invoice.voided")) != 1 {
			t.Fatal("a second void wrote an event")
		}
	})
}

// TestVoidInvoice_BeforeItsIssueIsPosted: voided while the ledger was
// down, the invoice gets both postings once it's back, the issue first
// (your answer of 7 Dec).
func TestVoidInvoice_BeforeItsIssueIsPosted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*1#", 500000, true, "2026-12-01")
	h.ledger.FailWith(errors.New("ledger unavailable"))
	run(t, h, dec1)
	inv := h.invoices(t, c)[0]
	staff, session := uuid.New(), uuid.New()
	h.identity.AddStaff(staff)
	h.identity.StepUp(staff, session)
	if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, "Raised in error"); err != nil {
		t.Fatalf("void with the ledger down: %v", err)
	}
	if issue, void := h.postingIDs(t, inv.ID); issue != nil || void != nil {
		t.Fatal("postings recorded while the ledger was down")
	}

	h.ledger.FailWith(nil)
	if n, err := h.svc.PostInvoices(ctx); err != nil || n != 1 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	ps := h.ledger.Postings()
	if len(ps) != 2 || ps[0].Key != "invoice:"+inv.ID.String() || ps[1].Key != "invoice_void:"+inv.ID.String() {
		t.Fatalf("postings %+v: want the issue, then the void", ps)
	}
	issue, void := h.postingIDs(t, inv.ID)
	if issue == nil || void == nil || ps[1].Voids == nil || *ps[1].Voids != *issue {
		t.Fatalf("recorded %v and %v; the void reverses %v", issue, void, ps[1].Voids)
	}
	if n, err := h.svc.PostInvoices(ctx); err != nil || n != 0 {
		t.Fatalf("a later sweep posted %d, %v", n, err)
	}
}
