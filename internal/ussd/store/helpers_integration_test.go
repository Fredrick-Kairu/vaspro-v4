//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

const migrationsDir = "../../../migrations/ussd"

const systemRole = "ussd_system"

// ussdDB is one migrated Postgres with two pools: super (the
// migration-running superuser and table owner, which bypasses RLS but
// not CHECKs) and app (ussd_app, a login role whose only privileges
// come from ussd_service, as the service will connect). RLS and
// grants apply to app.
type ussdDB struct {
	pg    *testkit.Postgres
	super *vasdb.Pool
	app   *vasdb.Pool
}

func newUSSDDB(t *testing.T) ussdDB {
	t.Helper()
	ctx := context.Background()

	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `
		CREATE ROLE ussd_app LOGIN PASSWORD 'ussd_app';
		GRANT ussd_service TO ussd_app;
	`); err != nil {
		t.Fatalf("failed to set up ussd_app: %v", err)
	}

	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=ussd,public")
	if err != nil {
		t.Fatalf("failed to connect as superuser: %v", err)
	}
	t.Cleanup(super.Close)
	app, err := vasdb.NewPool(ctx, pg.RoleDSN("ussd_app", "ussd_app")+"&search_path=ussd,public")
	if err != nil {
		t.Fatalf("failed to connect as ussd_app: %v", err)
	}
	t.Cleanup(app.Close)
	return ussdDB{pg: pg, super: super, app: app}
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
func tenantCount(t *testing.T, db ussdDB, tenant uuid.UUID, query string, args ...any) int {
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
func roleCount(t *testing.T, db ussdDB, role, query string, args ...any) int {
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

func id(r row) uuid.UUID { return r["id"].(uuid.UUID) }

// menuApp is a no-code menu app.
func menuApp(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "environment": "live", "name": "Balance enquiry", "mode": "menu",
		"default_message": "Sorry, please try again later.", "signing_secret_sealed": []byte("sealed"),
		"created_at": now, "updated_at": now,
	}
}

// externalApp forwards to the client's URL, as v3's did.
func externalApp(tenant uuid.UUID) row {
	return with(menuApp(tenant), row{"id": uuid.New(), "mode": "external", "url": "https://client.example.com/ussd",
		"signing_secret_sealed": drop})
}

func version(app, tenant uuid.UUID, number int) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "app_id": app, "number": number, "status": "draft",
		"nodes": `{"start": "home", "nodes": {}}`, "created_at": now,
	}
}

// channel is a live shared channel *309*<extension>#.
func channel(tenant uuid.UUID, extension int) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "environment": "live", "kind": "ussd_shared_channel", "status": "active",
		"parent": "309", "extension_from": extension, "extension_to": extension, "source": "self_service",
		"allocated_at": now,
	}
}

// dedicated is a live dedicated code from an application.
func dedicated(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "environment": "live", "kind": "ussd_code", "status": "active",
		"code": "*483*" + fmt.Sprint(nextExtension()) + "#", "network": "SAFARICOM", "source": "application_item",
		"source_ref": uuid.NewString(), "allocated_at": now,
	}
}

func dailySessions(tenant uuid.UUID) row {
	return row{
		"tenant_id": tenant, "environment": "live", "day": now, "network": "SAFARICOM", "sessions": 12, "tokens": "12",
	}
}

func lowBalance(tenant uuid.UUID) row {
	return row{"tenant_id": tenant, "day": now, "level_tokens": "36", "kept": false, "set_at": now}
}

var extensions atomic.Int64

// nextExtension is an extension no other test row uses.
func nextExtension() int { return int(extensions.Add(1)) + 100 }

type tableRow struct {
	table string
	row   row
}

// tree is one tenant's app, its published version as current, a channel
// on it, a day's sessions and a low-balance level, in insert order (the
// app's current version is set after, as the service does).
type tree struct {
	app, version, code, daily, notice row
}

func newTree(tenant uuid.UUID) tree {
	a := menuApp(tenant)
	v := with(version(id(a), tenant, 1), row{"status": "published", "published_at": now})
	c := with(channel(tenant, nextExtension()), row{"app_id": id(a)})
	return tree{app: a, version: v, code: c, daily: dailySessions(tenant), notice: lowBalance(tenant)}
}

func (tr tree) rows() []tableRow {
	return []tableRow{
		{"apps", tr.app}, {"menu_versions", tr.version}, {"codes", tr.code},
		{"daily_sessions", tr.daily}, {"low_balance_levels", tr.notice},
	}
}

func seedTree(t *testing.T, db ussdDB, tr tree) {
	t.Helper()
	for _, r := range tr.rows() {
		mustInsert(t, db.super, r.table, r.row)
	}
	if _, err := db.super.Exec(context.Background(), `UPDATE apps SET current_version_id = $1 WHERE id = $2`, id(tr.version), id(tr.app)); err != nil {
		t.Fatalf("set the current version: %v", err)
	}
}
