//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

// eat is Nairobi's time, as UTC.
func eat(day, hour int) time.Time {
	return time.Date(2026, 12, day, hour, 0, 0, 0, time.FixedZone("EAT", 3*3600)).UTC()
}

// deliver gives an invoice its due date as 9.10's delivery will: eTIMS
// accepted, delivered seven days before it's due.
func (h *harness) deliver(t *testing.T, id uuid.UUID, due time.Time) {
	t.Helper()
	h.exec(t, `UPDATE invoices SET etims_status = 'accepted', etims_number = 'KRACU/' || id, etims_signature = 'SIG', etims_receipt = '{}',
		etims_invoice_no = abs(hashtext(id::text)), delivered_at = $2, due_at = $3 WHERE id = $1`, id, due.Add(-7*24*time.Hour), due)
}

// dun runs dunning at t.
func (h *harness) dun(t *testing.T, at time.Time) {
	t.Helper()
	h.clk.Set(at)
	if _, err := h.svc.RunDunning(context.Background()); err != nil {
		t.Fatalf("dunning at %s: %v", at, err)
	}
}

// steps is an invoice's steps as "step:outcome" ("step:-" while undone).
func (h *harness) steps(t *testing.T, invoice uuid.UUID) map[string]string {
	t.Helper()
	rows, err := h.super.Query(context.Background(), `SELECT step, coalesce(outcome, '-') FROM dunning_steps WHERE invoice_id = $1`, invoice)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var s, o string
		if err := rows.Scan(&s, &o); err != nil {
			t.Fatal(err)
		}
		out[s] = o
	}
	return out
}

func (h *harness) status(t *testing.T, invoice uuid.UUID) string {
	t.Helper()
	var s string
	if err := h.super.QueryRow(context.Background(), `SELECT status::text FROM invoices WHERE id = $1`, invoice).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// assetState is "status queued-invoice" for an asset.
func (h *harness) assetState(t *testing.T, asset uuid.UUID) (status string, queued bool, holder uuid.UUID) {
	t.Helper()
	var held *uuid.UUID
	if err := h.super.QueryRow(context.Background(), `SELECT status, suspension_due_at IS NOT NULL, suspension_invoice_id FROM billable_assets WHERE id = $1`,
		asset).Scan(&status, &queued, &held); err != nil {
		t.Fatal(err)
	}
	if held != nil {
		holder = *held
	}
	return status, queued, holder
}

// TestDunning_Steps: an unpaid rental invoice chased by KE's schedule
// (task 9.8, your answers of 7 Dec): reminders at 09:00 Nairobi with a
// fresh Pay now link each, overdue the day after it's due, only the
// latest of the reminders due at once sent, and its unpaid asset put in
// staff's queue. A top-up request isn't chased.
func TestDunning_Steps(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	asset := h.asset(t, c, "*384*7#", 116000, true, "2026-12-01")
	h.recurringTopup(t, c, 50000, "2026-12-01")
	run(t, h, dec1)
	inv, topup := h.invoiceOf(t, c, "recurring"), h.invoiceOf(t, c, "topup_request")
	h.deliver(t, inv.ID, eat(15, 9))
	h.deliver(t, topup.ID, eat(15, 9))

	h.dun(t, eat(8, 9))
	if got := h.steps(t, inv.ID); len(got) != 6 || got["reminder_before"] != "-" || got["suspend_assets"] != "-" {
		t.Fatalf("scheduled %v", got)
	}
	if got := h.steps(t, topup.ID); len(got) != 0 {
		t.Fatalf("a top-up request is chased: %v", got)
	}
	var first time.Time
	if err := h.super.QueryRow(context.Background(), `SELECT scheduled_for FROM dunning_steps WHERE invoice_id = $1 AND step = 'reminder_before'`,
		inv.ID).Scan(&first); err != nil || !first.Equal(eat(12, 9)) {
		t.Fatalf("the first reminder at %v (%v), want 12 Dec 09:00 Nairobi", first, err)
	}

	h.dun(t, eat(12, 9).Add(-time.Second))
	if n := len(h.mailer.Reminders()); n != 0 {
		t.Fatalf("%d reminders a second early", n)
	}
	h.dun(t, eat(12, 9))
	h.dun(t, eat(12, 10)) // again: nothing more
	rs := h.mailer.Reminders()
	if len(rs) != 1 {
		t.Fatalf("%d reminders, want 1", len(rs))
	}
	r := rs[0]
	if r.To != "billing@example.com" || r.Step != "reminder_before" || r.Number != inv.Number || r.Owed != "1160.00 KES" ||
		r.DueOn != "2026-12-15" || r.BillingName != "Example Ltd" || !strings.HasPrefix(r.PayURL, "https://pay.example.test/pay/i/") {
		t.Fatalf("reminder %+v", r)
	}
	if h.count(t, `SELECT count(*) FROM pay_links WHERE invoice_id = $1 AND status = 'active'`, inv.ID) != 1 {
		t.Fatal("no live Pay now link for the reminder")
	}

	h.dun(t, eat(15, 9))
	if rs := h.mailer.Reminders(); len(rs) != 2 || rs[1].Step != "due" || rs[1].PayURL == r.PayURL {
		t.Fatalf("the due date's reminder: %+v", rs)
	}
	if h.count(t, `SELECT count(*) FROM pay_links WHERE invoice_id = $1 AND status = 'revoked'`, inv.ID) != 1 {
		t.Fatal("the earlier link isn't revoked")
	}
	if h.status(t, inv.ID) != "issued" {
		t.Fatal("overdue on its due date")
	}

	h.dun(t, eat(16, 0).Add(-time.Second))
	if h.status(t, inv.ID) != "issued" {
		t.Fatal("overdue a second before the day after")
	}
	h.dun(t, eat(16, 0))
	h.dun(t, eat(16, 1))
	evs := h.events(t, "invoice.overdue")
	if h.status(t, inv.ID) != "overdue" || len(evs) != 1 {
		t.Fatalf("overdue: %s, %d events", h.status(t, inv.ID), len(evs))
	}
	assertEventValid(t, evs[0])

	// Nobody ran dunning on the 18th: the 22nd's final notice is sent,
	// the 18th's reminder superseded.
	h.dun(t, eat(22, 9))
	rs = h.mailer.Reminders()
	if len(rs) != 3 || rs[2].Step != "final_notice" {
		t.Fatalf("reminders %+v", rs)
	}
	if got := h.steps(t, inv.ID); got["reminder_after"] != "superseded" || got["final_notice"] != "sent" || got["overdue"] != "sent" {
		t.Fatalf("steps %v", got)
	}

	h.dun(t, eat(29, 9).Add(-time.Second))
	if _, queued, _ := h.assetState(t, asset); queued {
		t.Fatal("queued a second early")
	}
	h.dun(t, eat(29, 9))
	status, queued, holder := h.assetState(t, asset)
	if status != "active" || !queued || holder != inv.ID || h.steps(t, inv.ID)["suspend_assets"] != "queued_for_staff" {
		t.Fatalf("asset %s queued %v holder %s, steps %v", status, queued, holder, h.steps(t, inv.ID))
	}
	q := h.events(t, "asset.due_for_suspension")
	if len(q) != 1 || len(h.events(t, "asset.suspended")) != 0 {
		t.Fatalf("%d queue events", len(q))
	}
	assertEventValid(t, q[0])
	if strings.Contains(h.logs.String(), "/pay/i/") {
		t.Fatal("a Pay now link reached the logs")
	}
}

// TestDunning_AutoPayRetries: auto-pay tried again on the due date and
// at the final notice (your answer of 7 Dec): the wallet, now funded,
// pays it and nothing more is sent; a card is asked again, once per
// step.
func TestDunning_AutoPayRetries(t *testing.T) {
	h := newHarness(t)
	wallet, card := h.client(t, "KE", 1), h.client(t, "KE", 1)
	for _, c := range []client{wallet, card} {
		h.asset(t, c, "*384*8#", 116000, true, "2026-12-01")
	}
	h.autoPay(t, wallet)
	cardID := uuid.New()
	h.exec(t, `UPDATE billing_profiles SET auto_pay = true, auto_pay_sources = '{card}', auto_pay_card_id = $2 WHERE tenant_id = $1`, card.id, cardID)
	h.ledger.SetMainWallet(wallet.id, 1000) // auto-pay's first try fails
	run(t, h, dec1)
	w, c := h.invoiceOf(t, wallet, "recurring"), h.invoiceOf(t, card, "recurring")
	if w.Status != "issued" || !h.attempted(t, w.ID) || len(h.events(t, "card_charge.requested")) != 1 {
		t.Fatalf("the first try: %s, %d card requests", w.Status, len(h.events(t, "card_charge.requested")))
	}
	h.deliver(t, w.ID, eat(15, 9))
	h.deliver(t, c.ID, eat(15, 9))
	h.dun(t, eat(12, 9)) // a reminder, no retry
	if len(h.payments(t, w.ID)) != 0 || len(h.events(t, "card_charge.requested")) != 1 {
		t.Fatal("auto-pay retried before the due date")
	}

	h.ledger.SetMainWallet(wallet.id, 200000)
	h.dun(t, eat(15, 9))
	ps := h.payments(t, w.ID)
	if h.status(t, w.ID) != "paid" || len(ps) != 1 || ps[0].Source != "auto_pay_wallet" || ps[0].Amount != 116000 {
		t.Fatalf("the retry: %s, %+v", h.status(t, w.ID), ps)
	}
	for _, r := range h.mailer.Reminders() {
		if r.Number == w.Number && r.Step != "reminder_before" {
			t.Fatalf("a reminder after it was paid: %+v", r)
		}
	}
	steps := h.steps(t, w.ID)
	for _, s := range []string{"due", "overdue", "reminder_after", "final_notice", "suspend_assets"} {
		if steps[s] != "skipped_paid" {
			t.Fatalf("steps after paying %v", steps)
		}
	}

	attempts := func() []string {
		var out []string
		for _, e := range h.events(t, "card_charge.requested") {
			assertEventValid(t, e)
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			a, _ := d["attempt"].(string)
			out = append(out, a)
		}
		return out
	}
	h.dun(t, eat(22, 9))
	h.dun(t, eat(22, 10))
	if got := attempts(); strings.Join(got, ",") != ",due,final_notice" {
		t.Fatalf("card attempts %q", got)
	}
}

// TestDunning_ReactivatedOnPayment: paying or voiding the invoice that
// holds an asset takes it out of the queue, or reactivates it with
// asset.reactivated, at once; an asset two unpaid invoices hold stays
// held until both are paid (your answer of 7 Dec). With the pack's
// auto_suspend, the asset is suspended at the step itself.
func TestDunning_ReactivatedOnPayment(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.packs["KE"].Billing.AutoSuspend = true
	c := h.client(t, "KE", 1)
	asset := h.asset(t, c, "*384*9#", 116000, true, "2026-12-01")
	manager := uuid.New()
	h.accounts.AddMember(c.id, manager, app.PermBillingRead, app.PermBillingManage)
	run(t, h, dec1)
	run(t, h, "2026-12-31T21:30:00Z")
	invs := h.invoices(t, c)
	dec, jan := invs[0], invs[1]
	h.deliver(t, dec.ID, eat(15, 9))
	h.deliver(t, jan.ID, eat(16, 9))
	h.dun(t, eat(29, 9))
	if st, _, holder := h.assetState(t, asset); st != "suspended" || holder != dec.ID || h.steps(t, dec.ID)["suspend_assets"] != "suspended" {
		t.Fatalf("auto-suspended: %s held by %s, steps %v", st, holder, h.steps(t, dec.ID))
	}
	sus := h.events(t, "asset.suspended")
	var by map[string]any
	if len(sus) == 1 {
		_ = json.Unmarshal(sus[0].Data, &by)
	}
	if v, ok := by["suspended_by"]; len(sus) != 1 || !ok || v != nil {
		t.Fatalf("asset.suspended %d: %v", len(sus), by)
	}
	assertEventValid(t, sus[0])
	h.dun(t, eat(30, 9)) // January's invoice reaches its step: the asset is already held
	if h.steps(t, jan.ID)["suspend_assets"] != "suspended" {
		t.Fatalf("January's steps %v", h.steps(t, jan.ID))
	}

	h.ledger.SetMainWallet(c.id, 1000000)
	if _, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, dec.ID); err != nil {
		t.Fatal(err)
	}
	if st, _, holder := h.assetState(t, asset); st != "suspended" || holder != jan.ID || len(h.events(t, "asset.reactivated")) != 0 {
		t.Fatalf("after December's payment: %s held by %s", st, holder)
	}
	if _, err := h.svc.PayInvoiceFromWallet(ctx, manager, c.id, jan.ID); err != nil {
		t.Fatal(err)
	}
	re := h.events(t, "asset.reactivated")
	if st, queued, holder := h.assetState(t, asset); st != "active" || queued || holder != uuid.Nil || len(re) != 1 {
		t.Fatalf("after both: %s queued %v held by %s, %d events", st, queued, holder, len(re))
	}
	assertEventValid(t, re[0])

	t.Run("voiding takes it out of the queue", func(t *testing.T) {
		h := newHarness(t)
		d := h.client(t, "KE", 1)
		a := h.asset(t, d, "*384*10#", 116000, true, "2026-12-01")
		run(t, h, dec1)
		inv := h.invoiceOf(t, d, "recurring")
		h.deliver(t, inv.ID, eat(15, 9))
		h.dun(t, eat(29, 9))
		if _, queued, _ := h.assetState(t, a); !queued {
			t.Fatal("not queued")
		}
		staff, session := uuid.New(), uuid.New()
		h.identity.AddStaff(staff)
		h.identity.StepUp(staff, session)
		h.exec(t, `UPDATE invoices SET etims_status = 'not_required' WHERE id = $1`, inv.ID) // KRA hasn't accepted it
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, "billed in error"); err != nil {
			t.Fatal(err)
		}
		if st, queued, holder := h.assetState(t, a); st != "active" || queued || holder != uuid.Nil {
			t.Fatalf("after the void: %s queued %v held by %s", st, queued, holder)
		}
	})
}

// TestDunning_UsageVoidAndFailures: a partly paid usage invoice is
// chased with nothing to suspend; a voided invoice's steps are skipped;
// a reminder whose email fails is recorded failed and not sent twice;
// four sweeps at once send each reminder once.
func TestDunning_UsageVoidAndFailures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("usage: chased, nothing to suspend", func(t *testing.T) {
		c := h.client(t, "KE", 1)
		id := uuid.New()
		h.exec(t, `INSERT INTO invoices (id, tenant_id, number, kind, status, source_key, country_code, currency, subtotal_minor, tax_minor,
			total_minor, paid_minor, bill_to, issued_at, etims_status, etims_number, etims_signature, etims_receipt, etims_invoice_no, delivered_at, due_at)
			VALUES ($1, $2, 'VKE-INV-900001', 'usage', 'partially_paid', 'usage:2026-11', 'KE', 'KES', 30400, 4864, 35264, 31400,
			'{"name":"Example Ltd"}', $3, 'accepted', 'KRACU/900001', 'SIG', '{}', 900001, $3, $4)`, id, c.id, eat(2, 9), eat(15, 9))
		h.dun(t, eat(29, 9))
		got := h.steps(t, id)
		if got["suspend_assets"] != "no_assets" || got["final_notice"] != "sent" || h.status(t, id) != "overdue" {
			t.Fatalf("steps %v, %s", got, h.status(t, id))
		}
		rs := h.mailer.Reminders()
		if last := rs[len(rs)-1]; last.Number != "VKE-INV-900001" || last.Owed != "38.64 KES" {
			t.Fatalf("reminder %+v", last)
		}
	})

	t.Run("void: skipped", func(t *testing.T) {
		h := newHarness(t)
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*11#", 116000, true, "2026-12-01")
		run(t, h, dec1)
		inv := h.invoiceOf(t, c, "recurring")
		h.deliver(t, inv.ID, eat(15, 9))
		h.dun(t, eat(12, 9))
		staff, session := uuid.New(), uuid.New()
		h.identity.AddStaff(staff)
		h.identity.StepUp(staff, session)
		h.exec(t, `UPDATE invoices SET etims_status = 'not_required' WHERE id = $1`, inv.ID) // KRA hasn't accepted it
		if _, err := h.svc.VoidInvoice(ctx, staff, session, inv.ID, "billed in error"); err != nil {
			t.Fatal(err)
		}
		before := len(h.mailer.Reminders())
		h.dun(t, eat(29, 9))
		got := h.steps(t, inv.ID)
		if got["reminder_before"] != "sent" || got["due"] != "skipped_void" || got["suspend_assets"] != "skipped_void" || len(h.mailer.Reminders()) != before {
			t.Fatalf("steps %v", got)
		}
	})

	t.Run("an email that fails", func(t *testing.T) {
		h := newHarness(t)
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*12#", 116000, true, "2026-12-01")
		run(t, h, dec1)
		inv := h.invoiceOf(t, c, "recurring")
		h.deliver(t, inv.ID, eat(15, 9))
		h.dun(t, eat(8, 9))
		h.mailer.FailWith(errors.New("smtp down"))
		h.dun(t, eat(12, 9))
		h.mailer.FailWith(nil)
		h.dun(t, eat(12, 10))
		if got := h.steps(t, inv.ID); got["reminder_before"] != "failed" {
			t.Fatalf("steps %v", got)
		}
		for _, r := range h.mailer.Reminders() {
			if r.Number == inv.Number {
				t.Fatal("a failed reminder sent again")
			}
		}
	})

	t.Run("four sweeps at once", func(t *testing.T) {
		h := newHarness(t)
		var ids []uuid.UUID
		for range 5 {
			c := h.client(t, "KE", 1)
			h.asset(t, c, "*384*13#", 116000, true, "2026-12-01")
			ids = append(ids, c.id)
		}
		run(t, h, dec1)
		var invs []invoice
		for _, id := range ids {
			inv := h.invoiceOf(t, client{id: id}, "recurring")
			h.deliver(t, inv.ID, eat(15, 9))
			invs = append(invs, inv)
		}
		warmPool(t, h.app, 8)
		h.clk.Set(eat(15, 9))
		before := len(h.mailer.Reminders())
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := h.svc.RunDunning(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		sent := map[string]int{}
		for _, r := range h.mailer.Reminders()[before:] {
			sent[r.Number]++
		}
		for _, inv := range invs {
			if sent[inv.Number] != 1 {
				t.Fatalf("%s: %d reminders", inv.Number, sent[inv.Number])
			}
		}
	})
}

// TestSuspensionQueue: staff's due-for-suspension queue (your answers of
// 7 Dec): read by staff only; an asset suspended or dismissed with a
// fresh step-up and a reason, each once, named in an audit line.
func TestSuspensionQueue(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	a1, a2 := h.asset(t, c, "*384*20#", 116000, true, "2026-12-01"), h.asset(t, c, "*384*21#", 58000, true, "2026-12-01")
	run(t, h, dec1)
	inv := h.invoiceOf(t, c, "recurring")
	h.deliver(t, inv.ID, eat(15, 9))
	h.dun(t, eat(29, 9))
	staff, session, stranger := uuid.New(), uuid.New(), uuid.New()
	h.identity.AddStaff(staff)

	if _, err := h.svc.ListSuspensionQueue(ctx, stranger, nil, 50); !errors.Is(err, app.ErrNotStaff) {
		t.Fatalf("a stranger: %v", err)
	}
	page, err := h.svc.ListSuspensionQueue(ctx, staff, nil, 1)
	if err != nil || len(page.Items) != 1 || page.Next == nil {
		t.Fatalf("page 1 %+v, %v", page, err)
	}
	page2, err := h.svc.ListSuspensionQueue(ctx, staff, page.Next, 1)
	if err != nil || len(page2.Items) != 1 || page2.Items[0].Asset.ID == page.Items[0].Asset.ID {
		t.Fatalf("page 2 %+v, %v", page2, err)
	}
	q := page.Items[0]
	if q.InvoiceID != inv.ID || q.InvoiceNumber != inv.Number || q.OwedMinor != 174000 || q.Since.IsZero() {
		t.Fatalf("queued %+v", q)
	}

	if _, err := h.svc.ConfirmSuspension(ctx, staff, session, a1, "unpaid"); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("no step-up: %v", err)
	}
	h.identity.StepUp(staff, session)
	if _, err := h.svc.ConfirmSuspension(ctx, staff, session, a1, " "); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("no reason: %v", err)
	}
	if _, err := h.svc.ConfirmSuspension(ctx, staff, session, uuid.New(), "unpaid"); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown asset: %v", err)
	}
	got, err := h.svc.ConfirmSuspension(ctx, staff, session, a1, "unpaid since 15 Dec")
	if err != nil || got.Status != "suspended" {
		t.Fatalf("confirm %+v, %v", got, err)
	}
	sus := h.events(t, "asset.suspended")
	if len(sus) != 1 || !strings.Contains(string(sus[0].Data), staff.String()) {
		t.Fatalf("asset.suspended %v", sus)
	}
	assertEventValid(t, sus[0])
	if _, err := h.svc.ConfirmSuspension(ctx, staff, session, a1, "again"); !errors.Is(err, app.ErrNotQueued) {
		t.Fatalf("again: %v", err)
	}

	got, err = h.svc.DismissSuspension(ctx, staff, session, a2, "paying by transfer this week")
	if err != nil || got.Status != "active" {
		t.Fatalf("dismiss %+v, %v", got, err)
	}
	if st, queued, holder := h.assetState(t, a2); st != "active" || queued || holder != uuid.Nil {
		t.Fatalf("dismissed: %s %v %s", st, queued, holder)
	}
	if _, err := h.svc.DismissSuspension(ctx, staff, session, a2, "again"); !errors.Is(err, app.ErrNotQueued) {
		t.Fatalf("dismissed again: %v", err)
	}
	if page, _ := h.svc.ListSuspensionQueue(ctx, staff, nil, 50); len(page.Items) != 0 {
		t.Fatalf("the queue after both %+v", page.Items)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, "staff suspended an asset") || !strings.Contains(logs, "staff dismissed an asset's suspension") ||
		!strings.Contains(logs, "paying by transfer this week") {
		t.Fatal("no audit lines")
	}
}
