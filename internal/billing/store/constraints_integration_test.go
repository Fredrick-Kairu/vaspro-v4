//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var errRollback = errors.New("rollback")

// constraintCase inserts its rows as the owner (bypassing RLS but not
// CHECKs, keys or triggers) in a transaction that's always rolled back.
type constraintCase struct {
	name string
	// parents are inserted first, each must succeed.
	parents []tableRow
	row     tableRow
	code    string // "" means accepted
}

type tableRow struct {
	table string
	row   row
}

func runConstraintCases(t *testing.T, db billingDB, cases []constraintCase) {
	t.Helper()
	ctx := context.Background()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got error
			err := pgx.BeginFunc(ctx, db.super, func(tx pgx.Tx) error {
				for _, p := range c.parents {
					if err := insert(ctx, tx, p.table, p.row); err != nil {
						t.Fatalf("parent %s: %v", p.table, err)
					}
				}
				got = insert(ctx, tx, c.row.table, c.row.row)
				return errRollback
			})
			if !errors.Is(err, errRollback) {
				t.Fatalf("transaction: %v", err)
			}
			wantCode(t, got, c.code)
		})
	}
}

func TestConstraints_ProfilesPlansSubscriptions(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	card := uuid.New()
	p := func(r row) tableRow { return tableRow{"billing_profiles", with(profile(tn), r)} }
	pl := plan()
	maker := uuid.New()
	dupPlan := with(plan(), row{"code": pl["code"], "effective_from": pl["effective_from"]})
	s := func(r row) tableRow { return tableRow{"subscriptions", with(topupSubscription(tn), r)} }
	planParent := []tableRow{{"plans", pl}}
	ps := func(r row) tableRow {
		return tableRow{"subscriptions", with(planSubscription(tn, pl["id"].(uuid.UUID)), r)}
	}
	runConstraintCases(t, db, []constraintCase{
		{name: "profile", row: p(row{})},
		{name: "billing day 0", row: p(row{"billing_day": 0}), code: checkViolation},
		{name: "billing day 29", row: p(row{"billing_day": 29}), code: checkViolation},
		{name: "billing day 28", row: p(row{"billing_day": 28})},
		{name: "an unknown mode", row: p(row{"mode": "credit"}), code: checkViolation},
		{name: "a standing order", row: p(row{"auto_pay_sources": []string{"standing_order"}}), code: checkViolation},
		{name: "no auto-pay source", row: p(row{"auto_pay_sources": []string{}}), code: checkViolation},
		{name: "card without a card", row: p(row{"auto_pay_sources": []string{"main_wallet", "card"}}), code: checkViolation},
		{name: "a card that isn't a source", row: p(row{"auto_pay_card_id": card}), code: checkViolation},
		{name: "wallet then card", row: p(row{"auto_pay_sources": []string{"main_wallet", "card"}, "auto_pay_card_id": card})},
		{name: "no time zone", row: p(row{"timezone": drop}), code: "23502"},

		{name: "plan", row: tableRow{"plans", plan()}},
		{name: "a weekly plan", row: tableRow{"plans", with(plan(), row{"interval": "week"})}, code: checkViolation},
		{name: "a negative price", row: tableRow{"plans", with(plan(), row{"price_minor": -1})}, code: checkViolation},
		{name: "a plan twice from one date", parents: planParent, row: tableRow{"plans", dupPlan}, code: uniqueViolation},
		{name: "a pending plan", row: tableRow{"plans", with(plan(), row{"status": "pending", "decided_by": drop, "decided_at": drop})}},
		{name: "pending but decided", row: tableRow{"plans", with(plan(), row{"status": "pending"})}, code: checkViolation},
		{name: "active undecided", row: tableRow{"plans", with(plan(), row{"decided_by": drop, "decided_at": drop})}, code: checkViolation},
		{name: "decided with no time", row: tableRow{"plans", with(plan(), row{"decided_at": drop})}, code: checkViolation},
		{name: "approved by its maker", row: tableRow{"plans", with(plan(), row{"decided_by": maker, "created_by": maker})}, code: checkViolation},
		{name: "rejected", row: tableRow{"plans", with(plan(), row{"status": "rejected"})}},
		{name: "an unknown plan status", row: tableRow{"plans", with(plan(), row{"status": "withdrawn"})}, code: checkViolation},
		{name: "ending before it starts", row: tableRow{"plans", with(plan(), row{"effective_to": now.Add(-time.Hour)})}, code: checkViolation},
		{name: "two active versions overlapping", parents: planParent,
			row: tableRow{"plans", with(plan(), row{"code": pl["code"], "effective_from": now.Add(time.Hour)})}, code: exclusionViolation},
		{name: "a new version after the old one ends",
			parents: []tableRow{{"plans", with(pl, row{"effective_to": now.Add(time.Hour)})}},
			row:     tableRow{"plans", with(plan(), row{"code": pl["code"], "effective_from": now.Add(time.Hour)})}},
		{name: "a pending version overlapping an active one", parents: planParent,
			row: tableRow{"plans", with(plan(), row{"code": pl["code"], "effective_from": now.Add(time.Hour), "status": "pending", "decided_by": drop, "decided_at": drop})}},

		{name: "recurring top-up", row: s(row{})},
		{name: "a plan subscription", parents: planParent, row: ps(row{})},
		{name: "a plan with no plan", row: s(row{"kind": "plan", "topup_minor": drop}), code: checkViolation},
		{name: "a top-up of 0", row: s(row{"topup_minor": 0}), code: checkViolation},
		{name: "a top-up naming a plan", parents: planParent, row: s(row{"plan_id": pl["id"]}), code: checkViolation},
		{name: "a plan with an amount", parents: planParent, row: ps(row{"topup_minor": 100}), code: checkViolation},
		{name: "cancelled with no time", row: s(row{"status": "cancelled"}), code: checkViolation},
		{name: "cancelled", row: s(row{"status": "cancelled", "cancelled_at": now})},
		{name: "active with a cancel time", row: s(row{"cancelled_at": now}), code: checkViolation},
		{name: "an unknown status", row: s(row{"status": "ended"}), code: checkViolation},
	})
}

func TestConstraints_Assets(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	a := func(r row) tableRow { return tableRow{"billable_assets", with(asset(tn), r)} }
	first := asset(tn)
	inv := uuid.New()
	runConstraintCases(t, db, []constraintCase{
		{name: "asset", row: a(row{})},
		{name: "SMS revenue", row: a(row{"revenue_code": "sms"}), code: checkViolation},
		{name: "a plan's revenue", row: a(row{"revenue_code": "plan"}), code: checkViolation},
		{name: "each revenue code", row: a(row{"kind": "sender_id", "revenue_code": "sender_id"})},
		{name: "a negative fee", row: a(row{"fee_minor": -1}), code: checkViolation},
		{name: "an unknown kind", row: a(row{"kind": "keyword"}), code: "22P02"},
		{name: "suspended with no time", row: a(row{"status": "suspended"}), code: checkViolation},
		{name: "suspended", row: a(row{"status": "suspended", "suspended_at": now, "suspension_invoice_id": inv})},
		// Task 9.8: a suspension names the invoice that caused it.
		{name: "suspended for no invoice", row: a(row{"status": "suspended", "suspended_at": now}), code: checkViolation},
		{name: "an invoice while active and not queued", row: a(row{"suspension_invoice_id": inv}), code: checkViolation},
		{name: "released naming an invoice", row: a(row{"status": "released", "released_on": today, "suspension_invoice_id": inv}), code: checkViolation},
		{name: "a suspension time while active", row: a(row{"suspended_at": now}), code: checkViolation},
		{name: "released with no date", row: a(row{"status": "released"}), code: checkViolation},
		{name: "released", row: a(row{"status": "released", "released_on": today})},
		{name: "queued for suspension", row: a(row{"suspension_due_at": now, "suspension_invoice_id": inv})},
		{name: "queued with no invoice", row: a(row{"suspension_due_at": now}), code: checkViolation},
		{name: "queued while suspended", row: a(row{"status": "suspended", "suspended_at": now, "suspension_due_at": now, "suspension_invoice_id": inv}), code: checkViolation},
		{name: "one source twice", parents: []tableRow{{"billable_assets", first}},
			row: a(row{"source_type": first["source_type"], "source_id": first["source_id"]}), code: uniqueViolation},
	})
}

// TestConstraints_UsageAccruals: task 9.5's columns and the month.
func TestConstraints_UsageAccruals(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	u := func(r row) tableRow { return tableRow{"usage_accruals", with(accrual(tn), r)} }
	runConstraintCases(t, db, []constraintCase{
		{name: "accrual", row: u(row{"tokens": "380", "net_minor": 26207, "tax_minor": 4193, "events": 380, "batches": 1})},
		{name: "VAT left in the receivable", row: u(row{"tax_minor": 4864, "receivable_minor": 3864})},
		{name: "more in the receivable than the VAT", row: u(row{"tax_minor": 100, "receivable_minor": 101}), code: checkViolation},
		{name: "a negative receivable", row: u(row{"receivable_minor": -1}), code: checkViolation},
		{name: "negative events", row: u(row{"events": -1}), code: checkViolation},
		{name: "negative tokens", row: u(row{"tokens": "-1"}), code: checkViolation},
		{name: "a negative net", row: u(row{"net_minor": -1}), code: checkViolation},
		{name: "a month that isn't its first day", row: u(row{"period_month": time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)}), code: checkViolation},
	})
}

func TestConstraints_Invoices(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	staffID := uuid.New()
	d := func(r row) tableRow { return tableRow{"invoices", with(draftInvoice(tn), r)} }
	i := func(r row) tableRow { return tableRow{"invoices", with(issuedInvoice(tn), r)} }
	first := draftInvoice(tn)
	runConstraintCases(t, db, []constraintCase{
		{name: "draft", row: d(row{})},
		{name: "a draft with a number", row: d(row{"number": "VKE-INV-000001"}), code: checkViolation},
		{name: "a draft with an issue time", row: d(row{"issued_at": now}), code: checkViolation},
		{name: "issued", row: i(row{})},
		{name: "issued with no number", row: i(row{"number": drop}), code: checkViolation},
		{name: "issued with no eTIMS status", row: i(row{"etims_status": drop}), code: checkViolation},
		{name: "an unknown eTIMS status", row: i(row{"etims_status": "sent"}), code: checkViolation},
		{name: "delivered while eTIMS is pending", row: i(row{"delivered_at": now, "due_at": now}), code: checkViolation},
		{name: "delivered once accepted", row: i(row{"etims_status": "accepted", "delivered_at": now, "due_at": now, "etims_number": "KRACU/1",
			"etims_signature": "SIG", "etims_receipt": []byte(`{}`), "etims_invoice_no": int64(1)})},
		// Task 9.10a: accepted keeps KRA's number, signature, receipt and the device's number.
		{name: "accepted with no receipt", row: i(row{"etims_status": "accepted", "etims_number": "KRACU/1", "etims_signature": "SIG",
			"etims_invoice_no": int64(1)}), code: checkViolation},
		{name: "accepted with no signature", row: i(row{"etims_status": "accepted", "etims_number": "KRACU/1", "etims_receipt": []byte(`{}`),
			"etims_invoice_no": int64(1)}), code: checkViolation},
		{name: "delivered where eTIMS isn't needed", row: i(row{"etims_status": "not_required", "delivered_at": now, "due_at": now})},
		{name: "due before it's delivered", row: i(row{"due_at": now}), code: checkViolation},
		{name: "delivered with no due date", row: i(row{"etims_status": "not_required", "delivered_at": now}), code: checkViolation},
		{name: "a v3 invoice due, never delivered", row: i(row{"due_at": now, "pre_v4": true})},
		{name: "a total that isn't the sum", row: i(row{"total_minor": 1161}), code: checkViolation},
		{name: "paid and credited past the total", row: i(row{"paid_minor": 1000, "credited_minor": 161}), code: checkViolation},
		{name: "paid and credited to the total", row: i(row{"paid_minor": 1000, "credited_minor": 160, "status": "paid"})},
		{name: "a negative payment", row: i(row{"paid_minor": -1}), code: checkViolation},
		{name: "void", row: i(row{"status": "void", "voided_at": now, "void_reason": "Raised in error", "voided_by": staffID})},
		{name: "void with no reason", row: i(row{"status": "void", "voided_at": now, "voided_by": staffID}), code: checkViolation},
		{name: "void by nobody", row: i(row{"status": "void", "voided_at": now, "void_reason": "x"}), code: checkViolation},
		{name: "a void time while issued", row: i(row{"voided_at": now, "void_reason": "x"}), code: checkViolation},
		{name: "a voider while issued", row: i(row{"voided_by": staffID}), code: checkViolation},
		{name: "void after a payment", row: i(row{"status": "void", "voided_at": now, "void_reason": "x", "voided_by": staffID, "paid_minor": 1}), code: checkViolation},
		{name: "a void posting while issued", row: i(row{"ledger_transaction_id": uuid.New(), "void_transaction_id": uuid.New()}), code: checkViolation},
		{name: "a void posting with no issue posting", row: i(row{"status": "void", "voided_at": now, "void_reason": "x", "voided_by": staffID,
			"void_transaction_id": uuid.New()}), code: checkViolation},
		{name: "void, both postings", row: i(row{"status": "void", "voided_at": now, "void_reason": "x", "voided_by": staffID,
			"ledger_transaction_id": uuid.New(), "void_transaction_id": uuid.New()})},
		{name: "one source key twice", parents: []tableRow{{"invoices", first}},
			row: d(row{"source_key": first["source_key"]}), code: uniqueViolation},
		{name: "one number twice", parents: []tableRow{{"invoices", with(issuedInvoice(tn), row{"number": "VKE-INV-000009"})}},
			row: i(row{"number": "VKE-INV-000009"}), code: uniqueViolation},
	})
}

func TestConstraints_Lines(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	inv := draftInvoice(tn)
	other := draftInvoice(tn)
	id := inv["id"].(uuid.UUID)
	parents := []tableRow{{"invoices", inv}}
	l := func(r row) tableRow { return tableRow{"invoice_lines", with(line(id, tn, 1), r)} }
	item := uuid.New()
	period := "[" + today.Format(time.DateOnly) + "," + today.AddDate(0, 1, 0).Format(time.DateOnly) + ")"
	overlap := "[" + today.AddDate(0, 0, 14).Format(time.DateOnly) + "," + today.AddDate(0, 1, 14).Format(time.DateOnly) + ")"
	next := "[" + today.AddDate(0, 1, 0).Format(time.DateOnly) + "," + today.AddDate(0, 2, 0).Format(time.DateOnly) + ")"
	assetLine := func(invoice uuid.UUID, n int, p string) row {
		return with(line(invoice, tn, n), row{"item_type": "asset", "item_id": item, "service_period": p})
	}
	topupLine := func(invoice uuid.UUID, n int, p string) row {
		return with(line(invoice, tn, n), row{"item_type": "topup", "item_id": item, "service_period": p,
			"revenue_code": drop, "tax_code": drop, "tax_rate": drop, "tax_minor": 0})
	}
	runConstraintCases(t, db, []constraintCase{
		{name: "line", parents: parents, row: l(row{})},
		{name: "a top-up line", parents: parents, row: l(row{"item_type": "topup", "revenue_code": drop, "tax_code": drop, "tax_rate": drop, "tax_minor": 0})},
		{name: "a top-up with revenue", parents: parents, row: l(row{"item_type": "topup", "tax_code": drop}), code: checkViolation},
		{name: "a top-up with VAT", parents: parents, row: l(row{"item_type": "topup", "revenue_code": drop}), code: checkViolation},
		{name: "a fee with no revenue code", parents: parents, row: l(row{"revenue_code": drop}), code: checkViolation},
		{name: "a fee with no tax code", parents: parents, row: l(row{"tax_code": drop}), code: checkViolation},
		{name: "an unknown item type", parents: parents, row: l(row{"item_type": "discount"}), code: checkViolation},
		{name: "a line number twice", parents: []tableRow{{"invoices", inv}, {"invoice_lines", line(id, tn, 1)}},
			row: l(row{}), code: uniqueViolation},
		{name: "an asset billed twice for a period",
			parents: []tableRow{{"invoices", inv}, {"invoices", other}, {"invoice_lines", assetLine(id, 1, period)}},
			row:     tableRow{"invoice_lines", assetLine(other["id"].(uuid.UUID), 1, period)}, code: exclusionViolation},
		{name: "an asset billed twice for part of a period",
			parents: []tableRow{{"invoices", inv}, {"invoices", other}, {"invoice_lines", assetLine(id, 1, period)}},
			row:     tableRow{"invoice_lines", assetLine(other["id"].(uuid.UUID), 1, overlap)}, code: exclusionViolation},
		{name: "a top-up billed twice for part of a period",
			parents: []tableRow{{"invoices", inv}, {"invoices", other}, {"invoice_lines", topupLine(id, 1, period)}},
			row:     tableRow{"invoice_lines", topupLine(other["id"].(uuid.UUID), 1, overlap)}, code: exclusionViolation},
		{name: "a one-off line for the same item and period",
			parents: []tableRow{{"invoices", inv}, {"invoices", other}, {"invoice_lines", assetLine(id, 1, period)}},
			row:     tableRow{"invoice_lines", with(assetLine(other["id"].(uuid.UUID), 1, period), row{"item_type": "one_off"})}},
		{name: "an asset in the next period",
			parents: []tableRow{{"invoices", inv}, {"invoices", other}, {"invoice_lines", assetLine(id, 1, period)}},
			row:     tableRow{"invoice_lines", assetLine(other["id"].(uuid.UUID), 1, next)}},
		{name: "an unknown invoice", row: tableRow{"invoice_lines", line(uuid.New(), tn, 1)}, code: fkViolation},
	})
}

func TestConstraints_PaymentsAndCreditNotes(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	inv := issuedInvoice(tn)
	id := inv["id"].(uuid.UUID)
	parents := []tableRow{{"invoices", inv}}
	pay := func(r row) tableRow { return tableRow{"invoice_payments", with(payment(id, tn), r)} }
	first := payment(id, tn)
	cn := func(r row) tableRow { return tableRow{"credit_notes", with(creditNote(id, tn), r)} }
	maker := uuid.New()
	issued := row{
		"status": "issued", "created_by": maker, "approved_by": uuid.New(), "decided_at": now,
		"number": "VKE-CN-000001", "issued_at": now, "etims_status": "pending",
	}
	runConstraintCases(t, db, []constraintCase{
		{name: "payment", parents: parents, row: pay(row{})},
		{name: "a payment of 0", parents: parents, row: pay(row{"amount_minor": 0}), code: checkViolation},
		{name: "a standing order", parents: parents, row: pay(row{"source": "auto_pay_standing_order"}), code: checkViolation},
		{name: "Pay now with no intent", parents: parents, row: pay(row{"source": "pay_now"}), code: checkViolation},
		{name: "Pay now", parents: parents, row: pay(row{"source": "pay_now", "payment_intent_id": uuid.New()})},
		{name: "a card with no intent", parents: parents, row: pay(row{"source": "auto_pay_card"}), code: checkViolation},
		{name: "the wallet naming an intent", parents: parents, row: pay(row{"payment_intent_id": uuid.New()}), code: checkViolation},
		{name: "one ledger posting twice", parents: []tableRow{{"invoices", inv}, {"invoice_payments", first}},
			row: pay(row{"ledger_transaction_id": first["ledger_transaction_id"]}), code: uniqueViolation},

		{name: "credit note", parents: parents, row: cn(row{})},
		{name: "parts that don't add up", parents: parents, row: cn(row{"receivable_minor": 100}), code: checkViolation},
		{name: "split across receivable and wallet", parents: parents, row: cn(row{"receivable_minor": 16, "wallet_credit_minor": 100})},
		{name: "a negative tax", parents: parents, row: cn(row{"tax_minor": -16, "receivable_minor": 84}), code: checkViolation},
		{name: "issued", parents: parents, row: cn(issued)},
		{name: "issued with no approver", parents: parents, row: cn(with(issued, row{"approved_by": drop})), code: checkViolation},
		{name: "issued with no number", parents: parents, row: cn(with(issued, row{"number": drop})), code: checkViolation},
		{name: "approved by its maker", parents: parents, row: cn(with(issued, row{"approved_by": maker})), code: checkViolation},
		{name: "rejected", parents: parents, row: cn(row{"status": "rejected", "rejected_by": uuid.New(), "rejection_reason": "No evidence", "decided_at": now})},
		{name: "rejected with no reason", parents: parents, row: cn(row{"status": "rejected", "rejected_by": uuid.New(), "decided_at": now}), code: checkViolation},
		{name: "rejected by its maker", parents: parents, row: cn(row{"status": "rejected", "created_by": maker, "rejected_by": maker, "rejection_reason": "x", "decided_at": now}), code: checkViolation},
		{name: "pending but decided", parents: parents, row: cn(row{"decided_at": now}), code: checkViolation},
		{name: "delivered while eTIMS is pending", parents: parents, row: cn(with(issued, row{"delivered_at": now})), code: checkViolation},
		{name: "an unknown status", parents: parents, row: cn(row{"status": "draft"}), code: checkViolation},
		// Task 9.9: posted only once issued.
		{name: "posted while pending", parents: parents, row: cn(row{"ledger_transaction_id": uuid.New()}), code: checkViolation},
		{name: "issued and posted", parents: parents, row: cn(with(issued, row{"ledger_transaction_id": uuid.New()}))},
	})
}

// TestConstraints_CreditNoteLines: a credit note's lines (task 9.9),
// each a positive amount of one line, once, never another client's.
func TestConstraints_CreditNoteLines(t *testing.T) {
	db := newBillingDB(t)
	tn, other := uuid.New(), uuid.New()
	inv, otherInv := draftInvoice(tn), draftInvoice(other)
	id, otherID := inv["id"].(uuid.UUID), otherInv["id"].(uuid.UUID)
	ln, otherLn := line(id, tn, 1), line(otherID, other, 1)
	note := creditNote(id, tn)
	parents := []tableRow{{"invoices", inv}, {"invoice_lines", ln}, {"invoices", otherInv}, {"invoice_lines", otherLn}, {"credit_notes", note}}
	cl := func(r row) tableRow {
		return tableRow{"credit_note_lines", with(row{"id": uuid.New(), "credit_note_id": note["id"], "tenant_id": tn,
			"invoice_line_id": ln["id"], "net_minor": 100, "tax_minor": 16}, r)}
	}
	first := cl(row{})
	runConstraintCases(t, db, []constraintCase{
		{name: "credit note line", parents: parents, row: cl(row{})},
		{name: "nothing credited", parents: parents, row: cl(row{"net_minor": 0}), code: checkViolation},
		{name: "a negative tax", parents: parents, row: cl(row{"tax_minor": -1}), code: checkViolation},
		{name: "another client's invoice line", parents: parents, row: cl(row{"invoice_line_id": otherLn["id"]}), code: fkViolation},
		{name: "an unknown credit note", parents: parents, row: cl(row{"credit_note_id": uuid.New()}), code: fkViolation},
		{name: "one line twice", parents: append(append([]tableRow{}, parents...), first), row: cl(row{}), code: uniqueViolation},
	})
}

func TestConstraints_LinksDunningEtimsRunsSeries(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	inv := issuedInvoice(tn)
	id := inv["id"].(uuid.UUID)
	parents := []tableRow{{"invoices", inv}}
	link := payLink(id, tn)
	step := dunningStep(id, tn)
	sub := etimsSubmission(id, tn)
	run := billingRun()
	ds := func(r row) tableRow { return tableRow{"dunning_steps", with(dunningStep(id, tn), r)} }
	runConstraintCases(t, db, []constraintCase{
		{name: "pay link", parents: parents, row: tableRow{"pay_links", payLink(id, tn)}},
		{name: "a link status", parents: parents, row: tableRow{"pay_links", with(payLink(id, tn), row{"status": "open"})}, code: checkViolation},
		{name: "one token twice", parents: []tableRow{{"invoices", inv}, {"pay_links", link}},
			row: tableRow{"pay_links", with(payLink(id, tn), row{"token_hash": link["token_hash"]})}, code: uniqueViolation},

		{name: "dunning step", parents: parents, row: ds(row{})},
		{name: "an unknown step", parents: parents, row: ds(row{"step": "sms"}), code: checkViolation},
		{name: "done with no outcome", parents: parents, row: ds(row{"done_at": now}), code: checkViolation},
		{name: "an outcome before it's done", parents: parents, row: ds(row{"outcome": "sent"}), code: checkViolation},
		{name: "an unknown outcome", parents: parents, row: ds(row{"done_at": now, "outcome": "emailed"}), code: checkViolation},
		{name: "queued for staff", parents: parents, row: ds(row{"step": "suspend_assets", "done_at": now, "outcome": "queued_for_staff"})},
		// Task 9.8: the overdue step; outcomes of a suspension only on its step.
		{name: "the overdue step", parents: parents, row: ds(row{"step": "overdue", "done_at": now, "outcome": "sent"})},
		{name: "superseded", parents: parents, row: ds(row{"done_at": now, "outcome": "superseded"})},
		{name: "nothing to suspend", parents: parents, row: ds(row{"step": "suspend_assets", "done_at": now, "outcome": "no_assets"})},
		{name: "a reminder that suspended", parents: parents, row: ds(row{"done_at": now, "outcome": "suspended"}), code: checkViolation},
		{name: "a step twice", parents: []tableRow{{"invoices", inv}, {"dunning_steps", step}}, row: ds(row{}), code: uniqueViolation},

		{name: "eTIMS submission", row: tableRow{"etims_submissions", etimsSubmission(id, tn)}},
		{name: "an unknown eTIMS outcome", row: tableRow{"etims_submissions", with(etimsSubmission(id, tn), row{"outcome": "ok"})}, code: checkViolation},
		{name: "an attempt twice", parents: []tableRow{{"etims_submissions", sub}},
			row: tableRow{"etims_submissions", with(etimsSubmission(id, tn), row{"document_id": sub["document_id"]})}, code: uniqueViolation},

		{name: "a run", row: tableRow{"billing_runs", billingRun()}},
		{name: "a paused run", row: tableRow{"billing_runs", with(billingRun(), row{"status": "paused"})}, code: checkViolation},
		{name: "two runs for a day", parents: []tableRow{{"billing_runs", run}},
			row: tableRow{"billing_runs", with(billingRun(), row{"run_date": run["run_date"]})}, code: uniqueViolation},

		{name: "a series", row: tableRow{"number_series", row{"country_code": "KE", "doc_type": "invoice", "prefix": "VKE-INV-", "next_value": 1}}},
		{name: "a top-up request series", row: tableRow{"number_series", row{"country_code": "KE", "doc_type": "topup_request", "prefix": "VKE-TR-", "next_value": 1}}},
		{name: "a series from 0", row: tableRow{"number_series", row{"country_code": "KE", "doc_type": "invoice", "prefix": "VKE-INV-", "next_value": 0}}, code: checkViolation},
		{name: "a lower-case prefix", row: tableRow{"number_series", row{"country_code": "KE", "doc_type": "invoice", "prefix": "vke-inv-", "next_value": 1}}, code: checkViolation},
		{name: "a receipt series", row: tableRow{"number_series", row{"country_code": "KE", "doc_type": "receipt", "prefix": "VKE-R-", "next_value": 1}}, code: checkViolation},
	})
}

// TestConstraints_ETIMSDevices: VASPRO's eTIMS device per country (task
// 9.10a): a KRA PIN, a two-digit branch, numbers from 1.
func TestConstraints_ETIMSDevices(t *testing.T) {
	db := newBillingDB(t)
	dev := func(r row) tableRow {
		return tableRow{"etims_devices", with(row{"country_code": "KE", "tin": "P051234567X", "branch_id": "00", "device_serial": "OSCU-1",
			"cmc_key_ciphertext": []byte{1, 2}, "kms_key_id": "billing-etims-devices", "initialized_by": uuid.New(), "initialized_at": now}, r)}
	}
	runConstraintCases(t, db, []constraintCase{
		{name: "a device", row: dev(row{})},
		{name: "a PIN that isn't one", row: dev(row{"tin": "P05123456"}), code: checkViolation},
		{name: "a branch of three digits", row: dev(row{"branch_id": "000"}), code: checkViolation},
		{name: "no serial", row: dev(row{"device_serial": ""}), code: checkViolation},
		{name: "number 0", row: dev(row{"next_invoice_no": int64(0)}), code: checkViolation},
		{name: "two for one country", parents: []tableRow{dev(row{})}, row: dev(row{}), code: uniqueViolation},
	})
}

// TestConstraints_SourceInvoices: another service's one-off invoice's own
// payment terms, and the credit note billing raises itself when a payment
// window lapses (task 10.5, OQ-54).
func TestConstraints_SourceInvoices(t *testing.T) {
	db := newBillingDB(t)
	tn := uuid.New()
	inv := issuedInvoice(tn)
	parents := []tableRow{{"invoices", inv}}
	d := func(r row) tableRow { return tableRow{"invoices", with(draftInvoice(tn), r)} }
	lapse := func(r row) tableRow {
		return tableRow{"credit_notes", with(creditNote(inv["id"].(uuid.UUID), tn), with(row{"raised_by": "lapse", "created_by": drop,
			"status": "issued", "number": "VKE-CN-" + uuid.NewString()[:6], "issued_at": now, "decided_at": now,
			"etims_status": "pending"}, r))}
	}
	staff := func(r row) tableRow { return tableRow{"credit_notes", with(creditNote(inv["id"].(uuid.UUID), tn), r)} }
	runConstraintCases(t, db, []constraintCase{
		{name: "an invoice with its own terms", row: d(row{"payment_terms_days": 7})},
		{name: "terms of 0", row: d(row{"payment_terms_days": 0}), code: checkViolation},
		{name: "terms of 91", row: d(row{"payment_terms_days": 91}), code: checkViolation},
		{name: "a lapse's note, issued with no maker or checker", parents: parents, row: lapse(row{})},
		{name: "a lapse's note pending", parents: parents, row: lapse(row{"status": "pending_approval", "number": drop, "issued_at": drop,
			"decided_at": drop, "etims_status": drop})},
		{name: "a lapse's note with a maker", parents: parents, row: lapse(row{"created_by": uuid.New()}), code: checkViolation},
		{name: "a lapse's note with a checker", parents: parents, row: lapse(row{"approved_by": uuid.New()}), code: checkViolation},
		{name: "a lapse's note rejected", parents: parents, row: lapse(row{"status": "rejected", "rejected_by": uuid.New(),
			"rejection_reason": "x", "number": drop, "issued_at": drop, "etims_status": drop}), code: checkViolation},
		{name: "an unknown source of note", parents: parents, row: lapse(row{"raised_by": "system"}), code: checkViolation},
		{name: "a staff note with no maker", parents: parents, row: staff(row{"created_by": drop}), code: checkViolation},
		{name: "a staff note issued with no checker", parents: parents, row: staff(row{"status": "issued", "number": "VKE-CN-999999",
			"issued_at": now, "decided_at": now, "etims_status": "pending"}), code: checkViolation},
	})
}
