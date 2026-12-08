//go:build integration

package app_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// staffer is a staff member with a fresh step-up.
type staffer struct{ user, session uuid.UUID }

func (h *harness) staffer(t *testing.T, lead bool) staffer {
	t.Helper()
	s := staffer{uuid.New(), uuid.New()}
	if lead {
		h.identity.AddFinanceLead(s.user)
	} else {
		h.identity.AddStaff(s.user)
	}
	h.identity.StepUp(s.user, s.session)
	return s
}

func (h *harness) raise(t *testing.T, by staffer, invoice uuid.UUID, reason string, lines ...app.CreditNoteLineRequest) (app.CreditNote, error) {
	t.Helper()
	return h.svc.CreateCreditNote(context.Background(), by.user, by.session, app.CreditNoteRequest{InvoiceID: invoice, Reason: reason, Lines: lines})
}

type invoiceTotals struct {
	Status         string
	Paid, Credited int64
	PaidAtSet      bool
}

func (h *harness) totals(t *testing.T, id uuid.UUID) invoiceTotals {
	t.Helper()
	var x invoiceTotals
	if err := h.super.QueryRow(context.Background(), `SELECT status::text, paid_minor, credited_minor, paid_at IS NOT NULL FROM invoices WHERE id = $1`,
		id).Scan(&x.Status, &x.Paid, &x.Credited, &x.PaidAtSet); err != nil {
		t.Fatal(err)
	}
	return x
}

// TestCreditNotes_MakerChecker: a credit note raised by one staff member
// and approved by another (task 9.9, your answers of 7 Dec): by line,
// its VAT the line's share; never more than is left, pending ones
// counted; a finance lead at or above KES 2,000; numbered at approval;
// what's owed credited first; posted after the issue; rejected with a
// reason.
func TestCreditNotes_MakerChecker(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*30#", 348000, true, "2026-12-01") // 3,000.00 + 480.00 VAT
	h.recurringTopup(t, c, 50000, "2026-12-01")
	run(t, h, dec1)
	inv, topup := h.invoiceOf(t, c, "recurring"), h.invoiceOf(t, c, "topup_request")
	maker, checker, lead := h.staffer(t, false), h.staffer(t, false), h.staffer(t, true)
	line1 := app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000}

	t.Run("who and what may be raised", func(t *testing.T) {
		stranger := staffer{uuid.New(), uuid.New()}
		h.identity.StepUp(stranger.user, stranger.session)
		if _, err := h.raise(t, stranger, inv.ID, "billed twice", line1); !errors.Is(err, app.ErrNotStaff) {
			t.Fatalf("not staff: %v", err)
		}
		if _, err := h.raise(t, staffer{maker.user, uuid.New()}, inv.ID, "billed twice", line1); !errors.Is(err, app.ErrStepUpRequired) {
			t.Fatalf("no step-up: %v", err)
		}
		for name, c := range map[string]struct {
			invoice uuid.UUID
			reason  string
			lines   []app.CreditNoteLineRequest
			want    error
		}{
			"no reason":          {inv.ID, " ", []app.CreditNoteLineRequest{line1}, app.ErrValidation},
			"no lines":           {inv.ID, "x", nil, app.ErrValidation},
			"a line twice":       {inv.ID, "x", []app.CreditNoteLineRequest{line1, line1}, app.ErrValidation},
			"no such line":       {inv.ID, "x", []app.CreditNoteLineRequest{{LineNo: 9, NetMinor: 100}}, app.ErrValidation},
			"nothing":            {inv.ID, "x", []app.CreditNoteLineRequest{{LineNo: 1, NetMinor: 0}}, app.ErrOverCredit},
			"more than the line": {inv.ID, "x", []app.CreditNoteLineRequest{{LineNo: 1, NetMinor: 300001}}, app.ErrOverCredit},
			"a top-up request":   {topup.ID, "x", []app.CreditNoteLineRequest{line1}, app.ErrCannotCredit},
			"an unknown invoice": {uuid.New(), "x", []app.CreditNoteLineRequest{line1}, app.ErrNotFound},
		} {
			if _, err := h.raise(t, maker, c.invoice, c.reason, c.lines...); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", name, err, c.want)
			}
		}
		if n := h.count(t, `SELECT count(*) FROM credit_notes`); n != 0 {
			t.Fatalf("%d credit notes after refusals", n)
		}
	})

	var small app.CreditNote
	t.Run("raised, then approved by another", func(t *testing.T) {
		var err error
		small, err = h.raise(t, maker, inv.ID, "Setup billed twice", line1)
		if err != nil || small.Status != "pending_approval" || small.NetMinor != 10000 || small.TaxMinor != 1600 || small.Number != "" ||
			len(small.Lines) != 1 || small.Lines[0].TaxMinor != 1600 {
			t.Fatalf("raised %+v, %v", small, err)
		}
		// What's left counts the pending note: 290,000 net, not 300,000.
		if _, err := h.raise(t, maker, inv.ID, "x", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 290001}); !errors.Is(err, app.ErrOverCredit) {
			t.Fatalf("over what's left with the pending note: %v", err)
		}
		if _, err := h.svc.ApproveCreditNote(ctx, maker.user, maker.session, small.ID); !errors.Is(err, app.ErrMakerCannotDecide) {
			t.Fatalf("the maker approving: %v", err)
		}
		got, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, small.ID)
		if err != nil || got.Status != "issued" || got.Number != "VKE-CN-000001" || got.ReceivableMinor != 11600 || got.WalletCreditMinor != 0 ||
			got.ApprovedBy == nil || *got.ApprovedBy != checker.user {
			t.Fatalf("approved %+v, %v", got, err)
		}
		if x := h.totals(t, inv.ID); x.Status != "issued" || x.Credited != 11600 || x.Paid != 0 {
			t.Fatalf("the invoice %+v", x)
		}
		if n := h.count(t, `SELECT count(*) FROM credit_notes WHERE id = $1 AND etims_status = 'pending'`, small.ID); n != 1 {
			t.Fatal("not pending eTIMS")
		}
		if _, err := h.svc.ApproveCreditNote(ctx, lead.user, lead.session, small.ID); !errors.Is(err, app.ErrAlreadyDecided) {
			t.Fatalf("approved again: %v", err)
		}
		if _, err := h.svc.PostInvoices(ctx); err != nil {
			t.Fatal(err)
		}
		p, ok := h.postingOf(t, "credit_note:"+small.ID.String())
		want := []domain.LedgerLine{{AccountType: "revenue", ServiceCode: "ussd", Debit: true, AmountMinor: 10000},
			{AccountType: "tax_payable", Debit: true, AmountMinor: 1600, TaxCode: "VAT"}, {AccountType: "receivable", AmountMinor: 11600}}
		if !ok || p.Type != "refund" || p.ReferenceType != "credit_note" || !reflect.DeepEqual(p.Lines, want) {
			t.Fatalf("posting %+v, %v", p, ok)
		}
		if n := h.count(t, `SELECT count(*) FROM credit_notes WHERE id = $1 AND ledger_transaction_id IS NOT NULL`, small.ID); n != 1 {
			t.Fatal("the posting isn't recorded")
		}
		calls := h.ledger.Calls
		if _, err := h.svc.PostInvoices(ctx); err != nil || h.ledger.Calls != calls {
			t.Fatalf("posted again: %v", err)
		}
	})

	t.Run("at or above KES 2,000 a finance lead; the rest credits it all", func(t *testing.T) {
		big, err := h.raise(t, maker, inv.ID, "Released on day one", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 290000})
		if err != nil || big.TaxMinor != 46400 {
			t.Fatalf("raised %+v, %v (the last of the line takes the last of its VAT)", big, err)
		}
		if _, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, big.ID); !errors.Is(err, app.ErrFinanceLeadRequired) {
			t.Fatalf("a plain checker: %v", err)
		}
		got, err := h.svc.ApproveCreditNote(ctx, lead.user, lead.session, big.ID)
		if err != nil || got.Number != "VKE-CN-000002" || got.ReceivableMinor != 336400 {
			t.Fatalf("approved %+v, %v", got, err)
		}
		if x := h.totals(t, inv.ID); x.Status != "paid" || x.Credited != 348000 || !x.PaidAtSet {
			t.Fatalf("all credited: %+v", x)
		}
		if _, err := h.raise(t, maker, inv.ID, "x", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 1}); !errors.Is(err, app.ErrOverCredit) {
			t.Fatalf("a credit past the total: %v", err)
		}
	})

	t.Run("rejected with a reason, by another", func(t *testing.T) {
		d := h.client(t, "KE", 1)
		h.asset(t, d, "*384*31#", 116000, true, "2026-12-01")
		run(t, h, "2026-12-31T21:30:00Z")
		other := h.invoiceOf(t, d, "recurring")
		n, err := h.raise(t, maker, other.ID, "Asked by the client", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 50000})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.RejectCreditNote(ctx, checker.user, checker.session, n.ID, ""); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("no reason: %v", err)
		}
		if _, err := h.svc.RejectCreditNote(ctx, maker.user, maker.session, n.ID, "no"); !errors.Is(err, app.ErrMakerCannotDecide) {
			t.Fatalf("the maker rejecting: %v", err)
		}
		got, err := h.svc.RejectCreditNote(ctx, checker.user, checker.session, n.ID, "No evidence")
		if err != nil || got.Status != "rejected" || got.RejectionReason != "No evidence" {
			t.Fatalf("rejected %+v, %v", got, err)
		}
		if x := h.totals(t, other.ID); x.Credited != 0 {
			t.Fatalf("a rejected note credited %d", x.Credited)
		}
		// Rejected: its amount is free again.
		if _, err := h.raise(t, maker, other.ID, "again", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 100000}); err != nil {
			t.Fatalf("the whole line after the rejection: %v", err)
		}
	})

	t.Run("staff's list and the client's", func(t *testing.T) {
		page, err := h.svc.ListStaffCreditNotes(ctx, checker.user, "pending_approval", nil, 10)
		if err != nil || len(page.Items) != 1 || page.Items[0].InvoiceNumber == "" {
			t.Fatalf("pending %+v, %v", page, err)
		}
		if _, err := h.svc.ListStaffCreditNotes(ctx, uuid.New(), "issued", nil, 10); !errors.Is(err, app.ErrNotStaff) {
			t.Fatalf("not staff: %v", err)
		}
		reader := uuid.New()
		h.accounts.AddMember(c.id, reader, app.PermBillingRead)
		mine, err := h.svc.ListCreditNotes(ctx, reader, c.id, nil, 10)
		if err != nil || len(mine.Items) != 2 || mine.Items[0].Number != "VKE-CN-000002" {
			t.Fatalf("the client's %+v, %v", mine, err)
		}
		full, err := h.svc.GetInvoice(ctx, reader, c.id, inv.ID)
		if err != nil || len(full.CreditNotes) != 2 || full.CreditedMinor != 348000 || full.OutstandingMinor != 0 || full.Lines[0].LineNo != 1 {
			t.Fatalf("the invoice %+v, %v", full, err)
		}
		if _, err := h.svc.ListCreditNotes(ctx, uuid.New(), c.id, nil, 10); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
	})
}

// TestCreditNotes_PaidAndUsage: a credit on a paid invoice goes back to
// the main wallet (paid less it, so paid and credited stay within the
// total); a partly paid usage invoice is credited too; twenty raised at
// once never pass what's left.
func TestCreditNotes_PaidAndUsage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	maker, checker := h.staffer(t, false), h.staffer(t, false)

	t.Run("a paid invoice: back to the main wallet", func(t *testing.T) {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*32#", 116000, true, "2026-12-01")
		h.autoPay(t, c)
		h.ledger.SetMainWallet(c.id, 116000)
		run(t, h, dec1)
		inv := h.invoiceOf(t, c, "recurring")
		if inv.Status != "paid" {
			t.Fatalf("not paid: %s", inv.Status)
		}
		n, err := h.raise(t, maker, inv.ID, "Discount agreed", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000})
		if err != nil {
			t.Fatal(err)
		}
		got, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID)
		if err != nil || got.ReceivableMinor != 0 || got.WalletCreditMinor != 11600 {
			t.Fatalf("approved %+v, %v", got, err)
		}
		if x := h.totals(t, inv.ID); x.Status != "paid" || x.Paid != 104400 || x.Credited != 11600 {
			t.Fatalf("the invoice %+v", x)
		}
		if _, err := h.svc.PostInvoices(ctx); err != nil {
			t.Fatal(err)
		}
		p, ok := h.postingOf(t, "credit_note:"+n.ID.String())
		if !ok || p.Lines[len(p.Lines)-1] != (domain.LedgerLine{AccountType: "main_wallet", AmountMinor: 11600}) {
			t.Fatalf("posting %+v", p)
		}
	})

	t.Run("a partly paid usage invoice", func(t *testing.T) {
		c := h.client(t, "KE", 1)
		id := uuid.New()
		h.exec(t, `INSERT INTO invoices (id, tenant_id, kind, status, source_key, country_code, currency, bill_to, subtotal_minor, tax_minor, total_minor)
			VALUES ($1, $2, 'usage', 'draft', 'usage:2026-11', 'KE', 'KES', '{}', 30400, 4864, 35264)`, id, c.id)
		h.exec(t, `INSERT INTO invoice_lines (id, invoice_id, tenant_id, line_no, item_type, description, quantity, unit_price_minor, net_minor,
			tax_code, tax_rate, tax_minor, revenue_code) VALUES (gen_random_uuid(), $1, $2, 1, 'usage', 'SMS usage, November 2026', 380, 30400, 30400,
			'VAT', 0.16, 4864, 'sms')`, id, c.id)
		h.exec(t, `UPDATE invoices SET status = 'partially_paid', number = 'VKE-INV-800001', issued_at = now(), etims_status = 'pending',
			paid_minor = 31400 WHERE id = $1`, id)
		n, err := h.raise(t, maker, id, "Failed deliveries", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 5000})
		if err != nil || n.TaxMinor != 800 {
			t.Fatalf("raised %+v, %v", n, err)
		}
		got, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID)
		// 38.64 still owed takes 38.64 of the 58.00; 19.36 goes back to the wallet.
		if err != nil || got.ReceivableMinor != 3864 || got.WalletCreditMinor != 1936 {
			t.Fatalf("approved %+v, %v", got, err)
		}
		if x := h.totals(t, id); x.Status != "paid" || x.Paid != 29464 || x.Credited != 5800 {
			t.Fatalf("the invoice %+v", x)
		}
		if _, err := h.svc.PostInvoices(ctx); err != nil {
			t.Fatal(err)
		}
		if p, ok := h.postingOf(t, "credit_note:"+n.ID.String()); !ok || p.Lines[0].ServiceCode != "sms" {
			t.Fatalf("posting %+v", p)
		}
	})

	t.Run("twenty raised at once never pass what's left", func(t *testing.T) {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*33#", 116000, true, "2026-12-01")
		run(t, h, "2026-12-31T21:30:00Z")
		inv := h.invoiceOf(t, c, "recurring")
		warmPool(t, h.app, 10)
		var ok atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := h.raise(t, maker, inv.ID, "tenth", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000}); err == nil {
					ok.Add(1)
				} else if !errors.Is(err, app.ErrOverCredit) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != 10 {
			t.Fatalf("%d raised, want 10", ok.Load())
		}
	})
}

// TestCreditNotes_WaitForTheIssuePosting: a rental invoice's credit is
// posted only after its issue, never alone (the ledger was down at the
// run); then both, the issue first.
func TestCreditNotes_WaitForTheIssuePosting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	maker, checker := h.staffer(t, false), h.staffer(t, false)
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*35#", 116000, true, "2026-12-01")
	h.ledger.FailWith(errors.New("ledger down"))
	run(t, h, dec1)
	inv := h.invoiceOf(t, c, "recurring")
	n, err := h.raise(t, maker, inv.ID, "Waived", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000})
	if err != nil {
		t.Fatal(err)
	}
	h.ledger.FailWith(nil)
	if _, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.postingOf(t, "credit_note:"+n.ID.String()); ok {
		t.Fatal("the credit posted before its invoice's issue")
	}
	if _, err := h.svc.PostInvoices(ctx); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, p := range h.ledger.Postings() {
		keys = append(keys, p.Key)
	}
	if len(keys) != 2 || keys[0] != "invoice:"+inv.ID.String() || keys[1] != "credit_note:"+n.ID.String() {
		t.Fatalf("postings %v: the issue, then the credit", keys)
	}
}

// TestCreditNotes_ReleaseHolds: a credit note that clears what's owed
// takes the invoice's asset out of dunning's queue at once.
func TestCreditNotes_ReleaseHolds(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	maker, checker := h.staffer(t, false), h.staffer(t, true)
	c := h.client(t, "KE", 1)
	asset := h.asset(t, c, "*384*34#", 116000, true, "2026-12-01")
	run(t, h, dec1)
	inv := h.invoiceOf(t, c, "recurring")
	h.deliver(t, inv.ID, eat(15, 9))
	h.dun(t, eat(29, 9))
	if _, queued, _ := h.assetState(t, asset); !queued {
		t.Fatal("not queued")
	}
	n, err := h.raise(t, maker, inv.ID, "Waived", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID); err != nil {
		t.Fatal(err)
	}
	if st, queued, holder := h.assetState(t, asset); st != "active" || queued || holder != uuid.Nil {
		t.Fatalf("after the credit: %s queued %v held by %s", st, queued, holder)
	}
}
