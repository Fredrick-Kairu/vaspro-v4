//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx" database/sql driver, for goose's Down round trip only
	"github.com/pressly/goose/v3"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

const (
	rlsViolation       = "42501" // also insufficient_privilege
	checkViolation     = "23514"
	fkViolation        = "23503"
	uniqueViolation    = "23505"
	exclusionViolation = "23P01"
)

// TestMigration_DownThenUp: Down really undoes Up, schema and roles.
func TestMigration_DownThenUp(t *testing.T) {
	ctx := context.Background()
	db := newBillingDB(t)
	if _, err := db.super.Exec(ctx, `DROP ROLE billing_app`); err != nil {
		t.Fatalf("drop billing_app: %v", err)
	}
	sqlDB, err := sql.Open("pgx", db.pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS(migrationsDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("DownTo(0): %v", err)
	}
	var schema, roles int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = 'billing'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_roles WHERE rolname IN ('billing_service', 'billing_system')`).Scan(&roles); err != nil {
		t.Fatal(err)
	}
	if schema != 0 || roles != 0 {
		t.Fatalf("after DownTo(0): %d billing schema(s), %d billing role(s) remain", schema, roles)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
}

// TestRLS_ClientTables: every client table carries the standard tenant
// policy, checked the canonical way. A child's parent invoice is made in
// the same tenant transaction; each count looks only at the rows the case
// tags.
func TestRLS_ClientTables(t *testing.T) {
	db := newBillingDB(t)
	ctx := context.Background()
	parent := func(tx pgx.Tx, tenant uuid.UUID) (uuid.UUID, error) {
		inv := draftInvoice(tenant)
		return inv["id"].(uuid.UUID), insert(ctx, tx, "invoices", inv)
	}
	cases := map[string]struct {
		insert func(tx pgx.Tx, tenant uuid.UUID) error
		count  string
	}{
		"billing_profiles": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "billing_profiles", with(profile(tenant), row{"billing_name": "rls"}))
			}, `SELECT count(*) FROM billing_profiles WHERE billing_name = 'rls'`},
		"subscriptions": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "subscriptions", with(topupSubscription(tenant), row{"topup_minor": 4242}))
			}, `SELECT count(*) FROM subscriptions WHERE topup_minor = 4242`},
		"billable_assets": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "billable_assets", with(asset(tenant), row{"label": "rls"}))
			}, `SELECT count(*) FROM billable_assets WHERE label = 'rls'`},
		"usage_accruals": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "usage_accruals", with(accrual(tenant), row{"service_code": "rls"}))
			}, `SELECT count(*) FROM usage_accruals WHERE service_code = 'rls'`},
		"invoices": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "invoices", with(draftInvoice(tenant), row{"source_key": "rls:" + tenant.String()}))
			}, `SELECT count(*) FROM invoices WHERE source_key LIKE 'rls:%'`},
		"invoice_lines": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				inv, err := parent(tx, tenant)
				if err != nil {
					return err
				}
				return insert(ctx, tx, "invoice_lines", with(line(inv, tenant, 1), row{"description": "rls"}))
			}, `SELECT count(*) FROM invoice_lines WHERE description = 'rls'`},
		"invoice_payments": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				inv, err := parent(tx, tenant)
				if err != nil {
					return err
				}
				return insert(ctx, tx, "invoice_payments", with(payment(inv, tenant), row{"amount_minor": 4242}))
			}, `SELECT count(*) FROM invoice_payments WHERE amount_minor = 4242`},
		"credit_notes": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				inv, err := parent(tx, tenant)
				if err != nil {
					return err
				}
				return insert(ctx, tx, "credit_notes", with(creditNote(inv, tenant), row{"reason": "rls"}))
			}, `SELECT count(*) FROM credit_notes WHERE reason = 'rls'`},
		"credit_note_lines": { // task 9.9
			func(tx pgx.Tx, tenant uuid.UUID) error {
				inv := draftInvoice(tenant)
				ln, note := line(inv["id"].(uuid.UUID), tenant, 1), creditNote(inv["id"].(uuid.UUID), tenant)
				for _, r := range []tableRow{{"invoices", inv}, {"invoice_lines", ln}, {"credit_notes", note}} {
					if err := insert(ctx, tx, r.table, r.row); err != nil {
						return err
					}
				}
				return insert(ctx, tx, "credit_note_lines", row{"id": uuid.New(), "credit_note_id": note["id"], "tenant_id": tenant,
					"invoice_line_id": ln["id"], "net_minor": 4242})
			}, `SELECT count(*) FROM credit_note_lines WHERE net_minor = 4242`},
		"pay_links": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				inv, err := parent(tx, tenant)
				if err != nil {
					return err
				}
				return insert(ctx, tx, "pay_links", with(payLink(inv, tenant), row{"status": "revoked"}))
			}, `SELECT count(*) FROM pay_links WHERE status = 'revoked'`},
		"dunning_steps": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				inv, err := parent(tx, tenant)
				if err != nil {
					return err
				}
				return insert(ctx, tx, "dunning_steps", with(dunningStep(inv, tenant), row{"step": "final_notice"}))
			}, `SELECT count(*) FROM dunning_steps WHERE step = 'final_notice'`},
		"etims_submissions": {
			func(tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "etims_submissions", with(etimsSubmission(uuid.New(), tenant), row{"attempt": 7}))
			}, `SELECT count(*) FROM etims_submissions WHERE attempt = 7`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			testkit.AssertRowLevelSecurity(t, db.app,
				func(_ context.Context, tx pgx.Tx, tenant uuid.UUID) error { return c.insert(tx, tenant) },
				func(ctx context.Context, tx pgx.Tx) (int, error) { return count(ctx, tx, c.count), nil })
		})
	}
	// The global tables carry no tenant and no policy: they're read by
	// every client transaction (plans) or only by the service itself.
	for _, table := range []string{"plans", "number_series", "billing_runs", "processed_events", "outbox_events", "idempotency_keys"} {
		if n := count(ctx, db.super, `SELECT count(*) FROM pg_policies WHERE schemaname = 'billing' AND tablename = $1`, table); n != 0 {
			t.Errorf("%s has %d policies; it's global", table, n)
		}
	}
}

// TestKeys_ChildrenStayWithTheirTenant: a foreign key check ignores RLS,
// so children reference (id, tenant_id); a client that learned another
// client's invoice ID can't attach anything to it.
func TestKeys_ChildrenStayWithTheirTenant(t *testing.T) {
	db := newBillingDB(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	theirs := seed(t, db, "invoices", draftInvoice(b))
	for name, r := range map[string]struct {
		table string
		row   row
	}{
		"a line":         {"invoice_lines", line(theirs, a, 1)},
		"a payment":      {"invoice_payments", payment(theirs, a)},
		"a credit note":  {"credit_notes", creditNote(theirs, a)},
		"a pay link":     {"pay_links", payLink(theirs, a)},
		"a dunning step": {"dunning_steps", dunningStep(theirs, a)},
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, asTenant(ctx, db.app, a, func(tx pgx.Tx) error { return insert(ctx, tx, r.table, r.row) }), fkViolation)
		})
	}
}

// TestSystemRole: billing_system reads every client's rows (the run, the
// sweeps and staff's queues find their work), stamps a Pay now link, and
// writes nothing else. It applies only inside WithRoleTx.
func TestSystemRole(t *testing.T) {
	db := newBillingDB(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	var link uuid.UUID
	for _, tenant := range []uuid.UUID{a, b} {
		seed(t, db, "billing_profiles", profile(tenant))
		seed(t, db, "billable_assets", asset(tenant))
		seed(t, db, "subscriptions", topupSubscription(tenant))
		mustInsert(t, db.super, "usage_accruals", accrual(tenant))
		inv := seed(t, db, "invoices", draftInvoice(tenant))
		seed(t, db, "invoice_lines", line(inv, tenant, 1))
		seed(t, db, "invoice_payments", payment(inv, tenant))
		seed(t, db, "credit_notes", creditNote(inv, tenant))
		link = seed(t, db, "pay_links", payLink(inv, tenant))
		seed(t, db, "dunning_steps", dunningStep(inv, tenant))
		seed(t, db, "etims_submissions", etimsSubmission(inv, tenant))
	}
	for _, table := range []string{"billing_profiles", "billable_assets", "subscriptions", "usage_accruals", "invoices",
		"invoice_lines", "invoice_payments", "credit_notes", "pay_links", "dunning_steps", "etims_submissions"} {
		if n := roleCount(t, db, systemRole, "SELECT count(*) FROM "+table); n != 2 {
			t.Errorf("billing_system sees %d of %s's 2 rows", n, table)
		}
		if n := count(ctx, db.app, "SELECT count(*) FROM "+table); n != 0 {
			t.Errorf("outside WithRoleTx and a tenant, %s shows %d rows", table, n)
		}
	}
	wantCode(t, asRole(ctx, db.app, systemRole, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE pay_links SET last_opened_at = now() WHERE id = $1`, link)
		return err
	}), "")
	for name, stmt := range map[string]string{
		"insert an invoice":     `INSERT INTO invoices (id, tenant_id, kind, source_key, country_code, currency, bill_to) VALUES (gen_random_uuid(), gen_random_uuid(), 'one_off', 'x', 'KE', 'KES', '{}')`,
		"pay an invoice":        `UPDATE invoices SET paid_minor = 1`,
		"revoke a pay link":     `UPDATE pay_links SET status = 'revoked'`,
		"suspend an asset":      `UPDATE billable_assets SET status = 'suspended', suspended_at = now()`,
		"change a profile":      `UPDATE billing_profiles SET billing_day = 2`,
		"delete a dunning step": `DELETE FROM dunning_steps`,
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, asRole(ctx, db.app, systemRole, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, stmt)
				return err
			}), rlsViolation)
		})
	}
	var inherit bool
	if err := db.super.QueryRow(ctx, `
		SELECT m.inherit_option FROM pg_auth_members m
		JOIN pg_roles r ON r.oid = m.roleid JOIN pg_roles g ON g.oid = m.member
		WHERE r.rolname = 'billing_system' AND g.rolname = 'billing_service'`).Scan(&inherit); err != nil {
		t.Fatal(err)
	}
	if inherit {
		t.Error("billing_system is granted to billing_service with inheritance")
	}
}
