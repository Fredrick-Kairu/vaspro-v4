//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

const migrationsDir = "../../../migrations/billing"

const systemRole = "billing_system"

// billingDB is one migrated Postgres with two pools: super (the
// migration-running superuser and table owner, which bypasses RLS but
// not CHECKs) and app (billing_app, a login role whose only privileges
// come from billing_service, as the service will connect). RLS and
// grants apply to app.
type billingDB struct {
	pg    *testkit.Postgres
	super *vasdb.Pool
	app   *vasdb.Pool
}

func newBillingDB(t *testing.T) billingDB {
	t.Helper()
	ctx := context.Background()

	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `
		CREATE ROLE billing_app LOGIN PASSWORD 'billing_app';
		GRANT billing_service TO billing_app;
	`); err != nil {
		t.Fatalf("failed to set up billing_app: %v", err)
	}

	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=billing,public")
	if err != nil {
		t.Fatalf("failed to connect as superuser: %v", err)
	}
	t.Cleanup(super.Close)
	app, err := vasdb.NewPool(ctx, pg.RoleDSN("billing_app", "billing_app")+"&search_path=billing,public")
	if err != nil {
		t.Fatalf("failed to connect as billing_app: %v", err)
	}
	t.Cleanup(app.Close)
	return billingDB{pg: pg, super: super, app: app}
}

// querier is satisfied by both a pool and a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// wantCode checks err has SQLSTATE code; "" means success.
func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if code == "" {
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected SQLSTATE %s, got success", code)
	}
	if got := pgCode(err); got != code {
		t.Fatalf("expected SQLSTATE %s, got %q: %v", code, got, err)
	}
}

func count(ctx context.Context, q querier, query string, args ...any) int {
	var n int
	if err := q.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		panic(fmt.Sprintf("count %q: %v", query, err))
	}
	return n
}

// row is one row to insert, by column. Test-only: the table and column
// names are this file's constants, never input.
type row map[string]any

// drop removes a column from a row in with.
var drop = &struct{}{}

// with copies base and applies changes; a change to drop removes it.
func with(base row, changes row) row {
	r := maps.Clone(base)
	for k, v := range changes {
		if v == drop {
			delete(r, k)
			continue
		}
		r[k] = v
	}
	return r
}

func insert(ctx context.Context, q querier, table string, r row) error {
	cols := slices.Sorted(maps.Keys(r))
	ph := make([]string, len(cols))
	args := make([]any, len(cols))
	for i, c := range cols {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = r[c]
	}
	_, err := q.Exec(ctx, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(cols, ", "), strings.Join(ph, ", ")), args...)
	return err
}

func mustInsert(t *testing.T, q querier, table string, r row) {
	t.Helper()
	if err := insert(context.Background(), q, table, r); err != nil {
		t.Fatalf("insert into %s: %v", table, err)
	}
}

func asTenant(ctx context.Context, pool *vasdb.Pool, tenant uuid.UUID, fn func(tx pgx.Tx) error) error {
	return pool.WithTenantTx(ctx, tenant, func(_ context.Context, tx pgx.Tx) error { return fn(tx) })
}

func asRole(ctx context.Context, pool *vasdb.Pool, role string, fn func(tx pgx.Tx) error) error {
	return pool.WithRoleTx(ctx, role, func(_ context.Context, tx pgx.Tx) error { return fn(tx) })
}

// tenantCount counts rows visible to tenant.
func tenantCount(t *testing.T, db billingDB, tenant uuid.UUID, query string, args ...any) int {
	t.Helper()
	var n int
	if err := asTenant(context.Background(), db.app, tenant, func(tx pgx.Tx) error {
		n = count(context.Background(), tx, query, args...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// roleCount counts rows visible to a narrow role.
func roleCount(t *testing.T, db billingDB, role, query string, args ...any) int {
	t.Helper()
	var n int
	if err := asRole(context.Background(), db.app, role, func(tx pgx.Tx) error {
		n = count(context.Background(), tx, query, args...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// Fixtures. Each returns a row valid as it stands; tests change one
// column at a time.

var (
	now   = time.Now().UTC().Truncate(time.Second)
	today = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
)

func profile(tenant uuid.UUID) row {
	return row{
		"tenant_id": tenant, "currency": "KES", "country_code": "KE", "timezone": "Africa/Nairobi",
		"billing_email": "billing@example.com", "billing_name": "Example Ltd",
	}
}

func plan() row {
	return row{
		"id": uuid.New(), "code": "support-" + uuid.NewString()[:8], "name": "Support", "country_code": "KE",
		"currency": "KES", "interval": "month", "price_minor": 500000, "prices_include_tax": true,
		"effective_from": now, "status": "active", "created_by": uuid.New(), "decided_by": uuid.New(), "decided_at": now,
	}
}

func planSubscription(tenant, planID uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "kind": "plan", "plan_id": planID, "status": "active",
		"started_on": today, "next_bill_on": today, "created_by": uuid.New(),
	}
}

func topupSubscription(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "kind": "recurring_topup", "topup_minor": 1000000,
		"status": "active", "started_on": today, "next_bill_on": today, "created_by": uuid.New(),
	}
}

func asset(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "kind": "ussd_code", "label": "*384*12#", "country_code": "KE",
		"source_type": "ussd_code", "source_id": uuid.New(), "revenue_code": "ussd", "fee_minor": 1000000,
		"currency": "KES", "prices_include_tax": true, "status": "active", "billing_starts_on": today,
		"next_bill_on": today,
	}
}

func accrual(tenant uuid.UUID) row {
	return row{
		"tenant_id": tenant, "period_month": time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC),
		"service_code": "sms", "currency": "KES",
	}
}

func draftInvoice(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "kind": "recurring", "status": "draft",
		"source_key": "recurring:" + uuid.NewString(), "country_code": "KE", "currency": "KES",
		"bill_to": `{"name":"Example Ltd"}`,
	}
}

func issuedInvoice(tenant uuid.UUID) row {
	return with(draftInvoice(tenant), row{
		"status": "issued", "number": "VKE-INV-" + uuid.NewString()[:6], "issued_at": now,
		"etims_status": "pending", "subtotal_minor": 1000, "tax_minor": 160, "total_minor": 1160,
	})
}

func line(invoiceID, tenant uuid.UUID, n int) row {
	return row{
		"id": uuid.New(), "invoice_id": invoiceID, "tenant_id": tenant, "line_no": n, "item_type": "one_off",
		"description": "Setup fee", "unit_price_minor": 1000, "net_minor": 1000, "revenue_code": "ussd",
		"tax_code": "VAT", "tax_rate": "0.16", "tax_minor": 160,
	}
}

func payment(invoiceID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "invoice_id": invoiceID, "tenant_id": tenant, "source": "wallet", "amount_minor": 100,
		"ledger_transaction_id": uuid.New(), "paid_at": now,
	}
}

func creditNote(invoiceID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "invoice_id": invoiceID, "reason": "Billed twice",
		"net_minor": 100, "tax_minor": 16, "receivable_minor": 116, "status": "pending_approval",
		"created_by": uuid.New(),
	}
}

func payLink(invoiceID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "invoice_id": invoiceID, "tenant_id": tenant, "token_hash": uuid.New().NodeID(),
		"status": "active", "expires_at": now.Add(7 * 24 * time.Hour),
	}
}

func dunningStep(invoiceID, tenant uuid.UUID) row {
	return row{"id": uuid.New(), "invoice_id": invoiceID, "tenant_id": tenant, "step": "due", "scheduled_for": now}
}

func etimsSubmission(documentID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "document_type": "invoice", "document_id": documentID,
		"attempt": 1, "request": `{}`, "outcome": "pending",
	}
}

func billingRun() row {
	return row{"id": uuid.New(), "run_date": today.AddDate(0, 0, -int(uuid.New()[0])), "status": "running"}
}

// seed inserts r into table as the owner and returns its id.
func seed(t *testing.T, db billingDB, table string, r row) uuid.UUID {
	t.Helper()
	mustInsert(t, db.super, table, r)
	id, _ := r["id"].(uuid.UUID)
	return id
}
