//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/applicationsdeps"
)

const (
	migrationsDir = "../../../migrations/applications"
	schemaPath    = "../../../packs/schema.json"
	kePackPath    = "../../../packs/ke/pack.yaml"
	eventsDir     = "../../../docs/events"
)

// harness is one migrated database, the service as applications_app
// (applications_service's privileges, as it will connect), the KE pack, a
// fake accounts and a fake clock.
type harness struct {
	super    *vasdb.Pool
	svc      *app.Service
	accounts *applicationsdeps.Accounts
	identity *applicationsdeps.Identity
	billing  *applicationsdeps.Billing
	mailer   *applicationsdeps.Mailer
	clock    *clock.Fake
	logs     *syncBuffer
}

// syncBuffer collects the service's logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// dashboardURL is where the emails link to.
const dashboardURL = "https://dashboard.example.com"

// sandboxDelay is the harness's: each sandbox step waits a minute.
const sandboxDelay = time.Minute

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `
		CREATE ROLE applications_app LOGIN PASSWORD 'applications_app';
		GRANT applications_service TO applications_app;
		GRANT applications_system TO applications_app WITH INHERIT FALSE;
	`); err != nil {
		t.Fatalf("applications_app: %v", err)
	}
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=applications,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	// Pinned, as billing's (PR #12's lesson): concurrency tests mustn't
	// depend on the machine's CPUs.
	appPool, err := vasdb.NewPool(ctx, pg.RoleDSN("applications_app", "applications_app")+"&search_path=applications,public&pool_max_conns=10")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(appPool.Close)
	ke, err := packs.Load(schemaPath, kePackPath)
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC))
	accounts, identity, billing, logs := applicationsdeps.NewAccounts(), applicationsdeps.NewIdentity(), applicationsdeps.NewBilling(), &syncBuffer{}
	mailer := applicationsdeps.NewMailer()
	svc := app.New(app.Deps{Pool: appPool, Clock: clk, Packs: map[string]*packs.Pack{"KE": ke}, Accounts: accounts,
		Identity: identity, Billing: billing, Mailer: mailer, DashboardURL: dashboardURL, SandboxDelay: sandboxDelay,
		Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	return &harness{super: super, svc: svc, accounts: accounts, identity: identity, billing: billing, mailer: mailer, clock: clk, logs: logs}
}

// account is a Kenyan account on tier with an Admin-like member (both
// permissions), a reader, and the documents KE's sender IDs need.
type account struct {
	id, manager, reader uuid.UUID
	cert, letter        uuid.UUID
}

func (h *harness) newAccount(tier string) account {
	a := account{id: uuid.New(), manager: uuid.New(), reader: uuid.New()}
	h.accounts.SetTenant(a.id, adapters.Tenant{CountryCode: "KE", Currency: "KES", Status: "active", Tier: tier})
	h.accounts.AddMember(a.id, a.manager, app.PermRead, app.PermManage)
	h.accounts.AddMember(a.id, a.reader, app.PermRead)
	a.cert = h.accounts.AddDocument(a.id, "incorporation_cert", "accepted")
	a.letter = h.accounts.AddDocument(a.id, "authorisation_letter", "received")
	return a
}

func (a account) asManager() app.Caller { return app.Caller{User: a.manager, Session: uuid.New()} }
func (a account) asReader() app.Caller  { return app.Caller{User: a.reader, Session: uuid.New()} }
func (a account) asClient(env string) app.Caller {
	return app.Caller{Client: uuid.New(), ClientTenant: a.id, Environment: env}
}

func str(s string) *string { return &s }

// senderID is a valid draft for a sender ID on two networks.
func (a account) senderID() app.NewApplication {
	req := app.NewApplication{}
	req.Kind = "sender_id"
	req.Networks = []string{"SAFARICOM", "AIRTEL_KE"}
	req.Name = str("ACME")
	req.Purpose = "Order alerts"
	req.DocumentIDs = []uuid.UUID{a.cert, a.letter}
	return req
}

func wantCode(t *testing.T, err error, code problem.Code) {
	t.Helper()
	var p *problem.Problem
	if !errors.As(err, &p) || p.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func (h *harness) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.super.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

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

// newStaff is a staff member with a fresh step-up.
func (h *harness) newStaff() app.Staff {
	st := app.Staff{User: uuid.New(), Session: uuid.New()}
	h.identity.AddStaff(st.User)
	h.identity.StepUp(st.User, st.Session)
	return st
}

// submitted is a submitted live application for a code on two networks.
func (h *harness) submittedCode(t *testing.T, a account, kind string) app.Application {
	t.Helper()
	req := app.NewApplication{}
	req.Kind = domainKind(kind)
	req.Networks = []string{"SAFARICOM", "AIRTEL_KE"}
	req.Purpose = "Meter readings"
	req.DocumentIDs = []uuid.UUID{a.cert}
	x, err := h.svc.Create(context.Background(), a.asManager(), a.id, req)
	if err != nil {
		t.Fatal(err)
	}
	x, err = h.svc.Submit(context.Background(), a.asManager(), a.id, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func (h *harness) submittedSenderID(t *testing.T, a account) app.Application {
	t.Helper()
	x, err := h.svc.Create(context.Background(), a.asManager(), a.id, a.senderID())
	if err != nil {
		t.Fatal(err)
	}
	x, err = h.svc.Submit(context.Background(), a.asManager(), a.id, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// item finds an application's network item.
func item(t *testing.T, a app.Application, network string) app.Item {
	t.Helper()
	for _, it := range a.Items {
		if it.Network == network {
			return it
		}
	}
	t.Fatalf("no %s item in %+v", network, a)
	return app.Item{}
}

// running is an item's running timers.
func running(tk app.Ticket, network string) []app.Timer {
	var out []app.Timer
	for _, tm := range tk.Timers {
		if tm.Network == network && tm.StoppedAt == nil {
			out = append(out, tm)
		}
	}
	return out
}
