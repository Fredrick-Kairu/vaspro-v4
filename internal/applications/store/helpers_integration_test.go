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

const migrationsDir = "../../../migrations/applications"

const systemRole = "applications_system"

// appsDB is one migrated Postgres with two pools: super (the
// migration-running superuser and table owner, which bypasses RLS but
// not CHECKs) and app (applications_app, a login role whose only privileges
// come from applications_service, as the service will connect). RLS and
// grants apply to app.
type appsDB struct {
	pg    *testkit.Postgres
	super *vasdb.Pool
	app   *vasdb.Pool
}

func newAppsDB(t *testing.T) appsDB {
	t.Helper()
	ctx := context.Background()

	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `
		CREATE ROLE applications_app LOGIN PASSWORD 'applications_app';
		GRANT applications_service TO applications_app;
	`); err != nil {
		t.Fatalf("failed to set up applications_app: %v", err)
	}

	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=applications,public")
	if err != nil {
		t.Fatalf("failed to connect as superuser: %v", err)
	}
	t.Cleanup(super.Close)
	app, err := vasdb.NewPool(ctx, pg.RoleDSN("applications_app", "applications_app")+"&search_path=applications,public")
	if err != nil {
		t.Fatalf("failed to connect as applications_app: %v", err)
	}
	t.Cleanup(app.Close)
	return appsDB{pg: pg, super: super, app: app}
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
func tenantCount(t *testing.T, db appsDB, tenant uuid.UUID, query string, args ...any) int {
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
func roleCount(t *testing.T, db appsDB, role, query string, args ...any) int {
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

var now = time.Now().UTC().Truncate(time.Second)

// senderIDApplication is a draft application for a sender ID.
func senderIDApplication(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "environment": "live", "kind": "sender_id", "country_code": "KE",
		"currency": "KES", "name": "ACME", "purpose": "Order alerts", "created_by": uuid.New(),
		"created_at": now, "updated_at": now,
	}
}

// codeApplication is a draft application for a shortcode.
func codeApplication(tenant uuid.UUID) row {
	return with(senderIDApplication(tenant), row{"id": uuid.New(), "kind": "shortcode", "name": drop, "preference": "Something short"})
}

func item(application, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "application_id": application, "network": "SAFARICOM",
		"state_changed_at": now,
	}
}

func option(itemID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "item_id": itemID, "round": 1, "code": "ACME", "currency": "KES",
		"setup_fee_minor": 500000, "recurring_fee_minor": 100000, "interval": "month", "prices_include_tax": true,
		"offered_by": uuid.New(), "created_at": now,
	}
}

func ticket(application, tenant uuid.UUID) row {
	return row{"id": uuid.New(), "tenant_id": tenant, "application_id": application, "opened_at": now}
}

func note(ticketID, tenant uuid.UUID) row {
	return row{"id": uuid.New(), "tenant_id": tenant, "ticket_id": ticketID, "author_id": uuid.New(), "body": "Asked Safaricom", "created_at": now}
}

func timer(itemID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "item_id": itemID, "phase": "sourcing", "started_at": now,
		"warn_at": now.Add(48 * time.Hour), "breach_at": now.Add(72 * time.Hour),
	}
}

func stateChange(itemID, tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "item_id": itemID, "from_state": "draft", "to_state": "submitted",
		"event": "submit", "actor": "client", "actor_id": uuid.New(), "at": now,
	}
}

func notification(change, tenant uuid.UUID) row {
	return row{"id": uuid.New(), "tenant_id": tenant, "state_change_id": change, "email_status": "none", "created_at": now}
}

func check(ticketID, tenant uuid.UUID) row {
	return row{"id": uuid.New(), "tenant_id": tenant, "ticket_id": ticketID, "document_type": "incorporation_cert",
		"verified": true, "checked_by": uuid.New(), "checked_at": now}
}

func batch() row {
	return row{"id": uuid.New(), "network": "SAFARICOM", "kind": "sender_id", "created_by": uuid.New(), "created_at": now}
}

func batchItem(batchID, itemID, tenant uuid.UUID) row {
	return row{"batch_id": batchID, "tenant_id": tenant, "item_id": itemID}
}

// tree is one application with an item, an option, a ticket, a note, a
// timer, a state change and its notification, a checklist line, and the
// item in an operator batch (VASPRO's), all one tenant's, in the order
// they must be inserted.
type tree struct {
	app, item, option, ticket, note, timer, change, notification, check, batch, batchItem row
}

func newTree(tenant uuid.UUID) tree {
	a := senderIDApplication(tenant)
	it := item(a["id"].(uuid.UUID), tenant)
	itemID := it["id"].(uuid.UUID)
	tk := ticket(a["id"].(uuid.UUID), tenant)
	sc := stateChange(itemID, tenant)
	b := batch()
	return tree{
		check: check(tk["id"].(uuid.UUID), tenant), batch: b, batchItem: batchItem(b["id"].(uuid.UUID), itemID, tenant),
		app: a, item: it, option: option(itemID, tenant), ticket: tk,
		note: note(tk["id"].(uuid.UUID), tenant), timer: timer(itemID, tenant), change: sc,
		notification: notification(sc["id"].(uuid.UUID), tenant),
	}
}

// rows lists the tree's rows by table, parents first.
func (tr tree) rows() []tableRow {
	return []tableRow{
		{"applications", tr.app}, {"application_items", tr.item}, {"mno_options", tr.option},
		{"ops_tickets", tr.ticket}, {"ticket_notes", tr.note}, {"sla_timers", tr.timer},
		{"state_changes", tr.change}, {"notifications", tr.notification}, {"ticket_checks", tr.check},
		{"operator_batches", tr.batch}, {"operator_batch_items", tr.batchItem},
	}
}

type tableRow struct {
	table string
	row   row
}

// seedTree inserts a whole tree as the owner.
func seedTree(t *testing.T, db appsDB, tr tree) {
	t.Helper()
	for _, r := range tr.rows() {
		mustInsert(t, db.super, r.table, r.row)
	}
}

func id(r row) uuid.UUID { return r["id"].(uuid.UUID) }

// seed inserts r into table as the owner and returns its id.
func seed(t *testing.T, db appsDB, table string, r row) uuid.UUID {
	t.Helper()
	mustInsert(t, db.super, table, r)
	return id(r)
}
