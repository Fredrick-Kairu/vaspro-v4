//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/billingdeps"
)

const (
	migrationsDir = "../../../migrations/billing"
	schemaPath    = "../../../packs/schema.json"
	kePackPath    = "../../../packs/ke/pack.yaml"
	eventsDir     = "../../../docs/events"
)

type harness struct {
	svc      *app.Service
	super    *vasdb.Pool
	app      *vasdb.Pool
	clk      *testkit.Clock
	logs     *syncBuffer
	packs    map[string]*packs.Pack // the service's own map: a test may add a country
	accounts *billingdeps.Accounts
	identity *billingdeps.Identity
	ledger   *billingdeps.Ledger
	mailer   *billingdeps.Mailer
}

func newHarness(t *testing.T, opts ...func(*app.Deps)) *harness {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `
		CREATE ROLE billing_app LOGIN PASSWORD 'billing_app';
		GRANT billing_service TO billing_app;
		GRANT billing_system TO billing_app WITH INHERIT FALSE;
	`); err != nil {
		t.Fatalf("billing_app: %v", err)
	}
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	// The pool's size is pinned: pgx's default is the larger of 4 and the
	// machine's CPUs, so concurrency tests written on 10 cores waited
	// forever on CI's 4 (PR #12's first run).
	appPool, err := vasdb.NewPool(ctx, pg.RoleDSN("billing_app", "billing_app")+"&search_path=billing,public&pool_max_conns=10")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(appPool.Close)

	ke, err := packs.Load(schemaPath, kePackPath)
	if err != nil {
		t.Fatal(err)
	}
	// 1 Dec 2026, 00:30 in Nairobi: the default run time.
	clk := clock.NewFake(time.Date(2026, 11, 30, 21, 30, 0, 0, time.UTC))
	logs := &syncBuffer{}
	loaded := map[string]*packs.Pack{"KE": ke}
	accounts, identity, ledger, mailer := billingdeps.NewAccounts(), billingdeps.NewIdentity(), billingdeps.NewLedger(), billingdeps.NewMailer()
	deps := app.Deps{
		Pool:       appPool,
		Clock:      clk,
		Packs:      loaded,
		Accounts:   accounts,
		Identity:   identity,
		Ledger:     ledger,
		Mailer:     mailer,
		PayBaseURL: "https://pay.example.test/",
		Logger:     slog.New(slog.NewJSONHandler(logs, nil)),
	}
	for _, o := range opts {
		o(&deps)
	}
	svc := app.New(deps)
	if err := svc.SyncNumberSeries(ctx); err != nil {
		t.Fatalf("seeding the number series: %v", err)
	}
	return &harness{svc: svc, super: super, app: appPool, clk: clk, logs: logs, packs: loaded, accounts: accounts, identity: identity, ledger: ledger, mailer: mailer}
}

// warmPool opens every pooled connection first, so concurrent work
// really overlaps (4.5's lesson).
func warmPool(t *testing.T, p *vasdb.Pool, n int) {
	t.Helper()
	if max := int(p.Stat().MaxConns()); n > max {
		t.Fatalf("warmPool: %d connections asked of a pool of %d would wait forever", n, max)
	}
	ctx := context.Background()
	conns := make([]*pgxpool.Conn, 0, n)
	for range n {
		c, err := p.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Release()
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Fixtures, written as the owner.

type client struct {
	id  uuid.UUID
	day int
}

func (h *harness) client(t *testing.T, country string, billingDay int) client {
	t.Helper()
	c := client{id: uuid.New(), day: billingDay}
	h.exec(t, `INSERT INTO billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name,
		tax_pin, billing_day) VALUES ($1, 'KES', $2, 'Africa/Nairobi', 'billing@example.com', 'Example Ltd', 'P051234567X', $3)`,
		c.id, country, billingDay)
	return c
}

func (h *harness) asset(t *testing.T, c client, label string, feeMinor int64, inclusive bool, nextBill string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	h.exec(t, `INSERT INTO billable_assets (id, tenant_id, kind, label, country_code, source_type, source_id, revenue_code,
		fee_minor, currency, prices_include_tax, status, billing_starts_on, next_bill_on)
		VALUES ($1, $2, 'ussd_code', $3, 'KE', 'ussd_code', gen_random_uuid(), 'ussd', $4, 'KES', $5, 'active', $6, $6)`,
		id, c.id, label, feeMinor, inclusive, nextBill)
	return id
}

func (h *harness) plan(t *testing.T, name, interval string, priceMinor int64) uuid.UUID {
	t.Helper()
	id := uuid.New()
	h.exec(t, `INSERT INTO plans (id, code, name, country_code, currency, interval, price_minor, prices_include_tax, effective_from,
		status, created_by, decided_by, decided_at)
		VALUES ($1, $2, $3, 'KE', 'KES', $4, $5, true, '2026-01-01', 'active', gen_random_uuid(), gen_random_uuid(), now())`,
		id, "p-"+id.String()[:8], name, interval, priceMinor)
	return id
}

func (h *harness) subscribe(t *testing.T, c client, plan uuid.UUID, nextBill string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	h.exec(t, `INSERT INTO subscriptions (id, tenant_id, kind, plan_id, status, started_on, next_bill_on, created_by)
		VALUES ($1, $2, 'plan', $3, 'active', $4, $4, gen_random_uuid())`, id, c.id, plan, nextBill)
	return id
}

func (h *harness) recurringTopup(t *testing.T, c client, amountMinor int64, nextBill string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	h.exec(t, `INSERT INTO subscriptions (id, tenant_id, kind, topup_minor, status, started_on, next_bill_on, created_by)
		VALUES ($1, $2, 'recurring_topup', $3, 'active', $4, $4, gen_random_uuid())`, id, c.id, amountMinor, nextBill)
	return id
}

func (h *harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.super.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (h *harness) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := h.super.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// invoice is what a test checks of one invoice.
type invoice struct {
	Number                  string
	ID                      uuid.UUID
	Kind, Status, SourceKey string
	Subtotal, Tax, Total    int64
	PeriodStart, PeriodEnd  string
	Lines                   []string // "item_type [start,end) net+tax"
}

func (h *harness) invoices(t *testing.T, c client) []invoice {
	t.Helper()
	ctx := context.Background()
	rows, err := h.super.Query(ctx, `SELECT id, coalesce(number, ''), kind::text, status::text, source_key, subtotal_minor, tax_minor, total_minor,
		coalesce(period_start::text, ''), coalesce(period_end::text, '') FROM invoices WHERE tenant_id = $1 ORDER BY source_key`, c.id)
	if err != nil {
		t.Fatal(err)
	}
	var out []invoice
	for rows.Next() {
		var i invoice
		if err := rows.Scan(&i.ID, &i.Number, &i.Kind, &i.Status, &i.SourceKey, &i.Subtotal, &i.Tax, &i.Total, &i.PeriodStart, &i.PeriodEnd); err != nil {
			t.Fatal(err)
		}
		out = append(out, i)
	}
	rows.Close()
	for k := range out {
		lr, err := h.super.Query(ctx, `SELECT item_type || ' ' || service_period::text || ' ' || net_minor || '+' || tax_minor
			FROM invoice_lines WHERE invoice_id = $1 ORDER BY line_no`, out[k].ID)
		if err != nil {
			t.Fatal(err)
		}
		for lr.Next() {
			var s string
			if err := lr.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out[k].Lines = append(out[k].Lines, s)
		}
		lr.Close()
	}
	return out
}

// events reads the outbox's envelopes of one type, oldest first.
func (h *harness) events(t *testing.T, eventType string) []events.Envelope {
	t.Helper()
	rows, err := h.super.Query(context.Background(), `SELECT payload FROM outbox_events WHERE event_type = $1 ORDER BY occurred_at, id`, eventType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []events.Envelope
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		var e events.Envelope
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func assertEventValid(t *testing.T, e events.Envelope) {
	t.Helper()
	c := jsonschema.NewCompiler()
	sch, err := c.Compile(eventsDir + "/" + e.Type + ".schema.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := jsonschema.UnmarshalJSON(bytes.NewReader(e.Data))
	if err != nil {
		t.Fatal(err)
	}
	if err := sch.Validate(data); err != nil {
		t.Fatalf("%s doesn't match its schema: %v\n%s", e.Type, err, e.Data)
	}
}
