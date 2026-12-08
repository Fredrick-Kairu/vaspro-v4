//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestGrants: billing_service changes only what billing moves. An
// invoice's tenant and source, a line, a payment, a credit note's
// amounts, an eTIMS request and a profile's country never change, and
// nothing but an idempotency key is ever deleted.
func TestGrants(t *testing.T) {
	db := newBillingDB(t)
	ctx := context.Background()
	tn := uuid.New()
	pl := seed(t, db, "plans", plan())
	seed(t, db, "billing_profiles", profile(tn))
	sub := seed(t, db, "subscriptions", planSubscription(tn, pl))
	ast := seed(t, db, "billable_assets", asset(tn))
	mustInsert(t, db.super, "usage_accruals", accrual(tn))
	draft := seed(t, db, "invoices", draftInvoice(tn))
	seed(t, db, "invoice_lines", line(draft, tn, 1))
	inv := seed(t, db, "invoices", issuedInvoice(tn))
	seed(t, db, "invoice_payments", payment(inv, tn))
	seed(t, db, "credit_notes", creditNote(inv, tn))
	seed(t, db, "pay_links", payLink(inv, tn))
	seed(t, db, "dunning_steps", dunningStep(inv, tn))
	seed(t, db, "etims_submissions", etimsSubmission(inv, tn))
	seed(t, db, "billing_runs", billingRun())
	mustInsert(t, db.super, "number_series", row{"country_code": "KE", "doc_type": "invoice", "prefix": "VKE-INV-", "next_value": 1})

	allowed := map[string]string{
		"a profile's billing day":    `UPDATE billing_profiles SET billing_day = 15, version = version + 1`,
		"a profile's auto-pay":       `UPDATE billing_profiles SET auto_pay = true, auto_pay_sources = '{main_wallet}'`,
		"a subscription's next bill": `UPDATE subscriptions SET next_bill_on = next_bill_on + 30 WHERE id = '` + sub.String() + `'`,
		"an asset's status":          `UPDATE billable_assets SET status = 'suspended', suspended_at = now(), suspension_invoice_id = gen_random_uuid() WHERE id = '` + ast.String() + `'`,
		"an accrual's totals":        `UPDATE usage_accruals SET tokens = tokens + 1, net_minor = net_minor + 80, tax_minor = tax_minor + 13, batches = batches + 1`,
		"an invoice's payment":       `UPDATE invoices SET paid_minor = 100, status = 'partially_paid' WHERE id = '` + inv.String() + `'`,
		"an invoice's eTIMS result":  `UPDATE invoices SET etims_status = 'accepted', etims_number = 'KRA1', etims_signature = 'sig', etims_receipt = '{}', etims_invoice_no = 1 WHERE id = '` + inv.String() + `'`,
		"a credit note's decision":   `UPDATE credit_notes SET status = 'rejected', rejected_by = gen_random_uuid(), rejection_reason = 'x', decided_at = now()`,
		"a pay link's status":        `UPDATE pay_links SET status = 'used'`,
		"a dunning step done":        `UPDATE dunning_steps SET done_at = now(), outcome = 'sent'`,
		"an eTIMS answer":            `UPDATE etims_submissions SET response = '{}', outcome = 'accepted'`,
		"an idempotency key deleted": `DELETE FROM idempotency_keys`,
	}
	refused := map[string]string{
		"a profile's country":        `UPDATE billing_profiles SET country_code = 'TZ'`,
		"a profile's currency":       `UPDATE billing_profiles SET currency = 'TZS'`,
		"a profile's tenant":         `UPDATE billing_profiles SET tenant_id = gen_random_uuid()`,
		"a profile deleted":          `DELETE FROM billing_profiles`,
		"a subscription's plan":      `UPDATE subscriptions SET plan_id = NULL, topup_minor = 1`,
		"an asset's fee":             `UPDATE billable_assets SET fee_minor = 1`,
		"an asset's source":          `UPDATE billable_assets SET source_id = gen_random_uuid()`,
		"an asset deleted":           `DELETE FROM billable_assets`,
		"an accrual's month":         `UPDATE usage_accruals SET period_month = period_month - 31`,
		"an invoice's tenant":        `UPDATE invoices SET tenant_id = gen_random_uuid()`,
		"an invoice's source key":    `UPDATE invoices SET source_key = 'x'`,
		"an invoice deleted":         `DELETE FROM invoices`,
		"a line changed":             `UPDATE invoice_lines SET net_minor = 1`,
		"a line deleted":             `DELETE FROM invoice_lines`,
		"a payment's amount":         `UPDATE invoice_payments SET amount_minor = 1`,
		"a payment deleted":          `DELETE FROM invoice_payments`,
		"a credit note's amount":     `UPDATE credit_notes SET net_minor = 1, receivable_minor = 17`,
		"a credit note deleted":      `DELETE FROM credit_notes`,
		"a pay link's token":         `UPDATE pay_links SET token_hash = '\x00'`,
		"a dunning step deleted":     `DELETE FROM dunning_steps`,
		"an eTIMS request rewritten": `UPDATE etims_submissions SET request = '{"x":1}'`,
		"an eTIMS attempt deleted":   `DELETE FROM etims_submissions`,
	}
	run := func(stmt string) error {
		return asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
	}
	for name, stmt := range allowed {
		t.Run("may change "+name, func(t *testing.T) { wantCode(t, run(stmt), "") })
	}
	for name, stmt := range refused {
		t.Run("may not change "+name, func(t *testing.T) { wantCode(t, run(stmt), rlsViolation) })
	}

	// The global tables, outside any tenant.
	for name, c := range map[string]struct{ stmt, code string }{
		"a plan's end":              {`UPDATE plans SET effective_to = effective_from + interval '1 day'`, ""},
		"a plan decided":            {`UPDATE plans SET status = 'rejected', decided_by = gen_random_uuid(), decided_at = now()`, ""},
		"a plan's maker":            {`UPDATE plans SET created_by = gen_random_uuid()`, rlsViolation},
		"a plan's price":            {`UPDATE plans SET price_minor = 1`, rlsViolation},
		"a plan deleted":            {`DELETE FROM plans`, rlsViolation},
		"the next number":           {`UPDATE number_series SET next_value = next_value + 1`, ""},
		"a series' prefix":          {`UPDATE number_series SET prefix = 'VKE-I-'`, ""},
		"a series' country":         {`UPDATE number_series SET country_code = 'TZ'`, rlsViolation},
		"a series deleted":          {`DELETE FROM number_series`, rlsViolation},
		"a run finished":            {`UPDATE billing_runs SET status = 'completed', finished_at = now(), invoices_created = 1`, ""},
		"a run's date":              {`UPDATE billing_runs SET run_date = run_date - 1`, rlsViolation},
		"a run deleted":             {`DELETE FROM billing_runs`, rlsViolation},
		"an event processed":        {`INSERT INTO processed_events (event_id) VALUES (gen_random_uuid())`, ""},
		"a processed event deleted": {`DELETE FROM processed_events`, rlsViolation},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := db.app.Exec(ctx, c.stmt)
			wantCode(t, err, c.code)
		})
	}
}

// TestIssuedInvoicesAreNeverEdited: once an invoice leaves draft, what it
// says (number, kind, period, amounts, bill-to, issue time) is fixed for
// everyone, the owner included, and it never goes back to draft. Its
// lines are added only while it's a draft.
func TestIssuedInvoicesAreNeverEdited(t *testing.T) {
	db := newBillingDB(t)
	ctx := context.Background()
	tn := uuid.New()
	inv := seed(t, db, "invoices", issuedInvoice(tn))
	for name, stmt := range map[string]string{
		"the number":    `UPDATE invoices SET number = 'VKE-INV-999999'`,
		"the kind":      `UPDATE invoices SET kind = 'one_off'`,
		"the total":     `UPDATE invoices SET subtotal_minor = 2000, total_minor = 2160`,
		"the tax":       `UPDATE invoices SET tax_minor = 0, total_minor = 1000`,
		"the bill-to":   `UPDATE invoices SET bill_to = '{"name":"Someone else"}'`,
		"the period":    `UPDATE invoices SET period_start = current_date`,
		"the currency":  `UPDATE invoices SET currency = 'TZS'`,
		"issue time":    `UPDATE invoices SET issued_at = issued_at - interval '1 day'`,
		"back to draft": `UPDATE invoices SET status = 'draft', number = NULL, issued_at = NULL`,
	} {
		t.Run("may not change "+name, func(t *testing.T) {
			_, err := db.super.Exec(ctx, stmt+` WHERE id = $1`, inv)
			wantCode(t, err, checkViolation)
		})
	}
	t.Run("a line on an issued invoice", func(t *testing.T) {
		wantCode(t, insert(ctx, db.super, "invoice_lines", line(inv, tn, 1)), checkViolation)
		wantCode(t, asTenant(ctx, db.app, tn, func(tx pgx.Tx) error { return insert(ctx, tx, "invoice_lines", line(inv, tn, 2)) }), checkViolation)
	})
	t.Run("payments and eTIMS still move", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE invoices SET paid_minor = 1160, status = 'paid', paid_at = now(),
			etims_status = 'accepted', etims_number = 'KRA1', etims_signature = 'sig', etims_receipt = '{}', etims_invoice_no = 2, delivered_at = now(), due_at = now() WHERE id = $1`, inv)
		wantCode(t, err, "")
	})
	t.Run("a draft is built, then issued, then fixed", func(t *testing.T) {
		draft := seed(t, db, "invoices", draftInvoice(tn))
		err := asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			if err := insert(ctx, tx, "invoice_lines", line(draft, tn, 1)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE invoices SET subtotal_minor = 1000, tax_minor = 160, total_minor = 1160 WHERE id = $1`, draft); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE invoices SET status = 'issued', number = 'VKE-INV-000002', issued_at = now(), etims_status = 'pending' WHERE id = $1`, draft)
			return err
		})
		wantCode(t, err, "")
		_, err = db.super.Exec(ctx, `UPDATE invoices SET total_minor = 1161, tax_minor = 161 WHERE id = $1`, draft)
		wantCode(t, err, checkViolation)
	})
}
