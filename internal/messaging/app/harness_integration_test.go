//go:build integration

package app_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/staffcheck"
)

// 09:00 on Tuesday 24 Nov in Nairobi: inside KE's promotional window.
var morning = time.Date(2026, 11, 24, 6, 0, 0, 0, time.UTC)

type harness struct {
	svc      *app.Service
	super    *vasdb.Pool
	clk      *testkit.Clock
	access   *messagingdeps.Access
	accounts *messagingdeps.Accounts
	contacts *messagingdeps.Contacts
	ledger   *messagingdeps.Ledger
	identity *staffcheck.Fake
	tenant   uuid.UUID
	sender   app.Caller // a user with messaging:send and :read
	logs     *syncBuffer
}

// syncBuffer collects the service's logs from several goroutines.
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

func newHarness(t *testing.T, opts ...func(*app.Deps)) harness {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/messaging"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE messaging_app LOGIN PASSWORD 'messaging_app'; GRANT messaging_service TO messaging_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("messaging_app", "messaging_app")+"&search_path=messaging,public&pool_max_conns=40")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=messaging,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	keSandbox, err := packs.LoadSandbox("../../../packs/sandbox.schema.json", "../../../packs/ke/sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	h := harness{
		super: super, clk: testkit.NewClock(morning),
		access: messagingdeps.NewAccess(), accounts: messagingdeps.NewAccounts(), contacts: messagingdeps.NewContacts(),
		ledger: messagingdeps.NewLedger(), identity: staffcheck.New(), tenant: uuid.New(), logs: &syncBuffer{},
	}
	deps := app.Deps{
		Pool: pool, Clock: h.clk, Access: h.access, Accounts: h.accounts, Contacts: h.contacts, Ledger: h.ledger,
		Identity: h.identity, Limits: adapters.NewLimitStore(testkit.StartRedis(t)),
		Packs: map[string]*packs.Pack{"KE": ke}, Routes: routes, HashKey: make([]byte, 32),
		Logger:    slog.New(slog.NewTextHandler(h.logs, nil)),
		Reports:   app.ReportConfig{Rules: reportRules(ke), TokenKey: reportKey, SourceCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}},
		Sandboxes: map[string]*packs.Sandbox{"KE": keSandbox},
	}
	for _, o := range opts {
		o(&deps)
	}
	h.svc, err = app.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	h.accounts.Set(h.tenant, messagingdeps.Starter())
	h.ledger.SetRate("KE", decimal.NewFromInt(1))
	h.ledger.Fund(h.tenant, decimal.NewFromInt(100))
	h.sender = app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(h.sender.User, h.tenant, app.PermSend, app.PermRead)
	return h
}

// client is a live API client of the harness's account.
func (h harness) client() app.Caller {
	return app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "live"}
}

func (h harness) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.super.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sms(to string) app.SendRequest {
	return app.SendRequest{To: to, SenderID: "vaspro", Text: "Your order 4471 is on its way.", Purpose: "transactional", ClientRef: "order-4471"}
}

// reportKey signs the DLR path in tests; engineIP is inside the configured
// source range (TEST-NET-1).
var (
	reportKey = []byte("0123456789abcdef0123456789abcdef")
	engineIP  = "192.0.2.10"
)

// reportRules is the KE pack's delivery-report rules.
func reportRules(ke *packs.Pack) domain.DLRRules {
	r := domain.DLRRules{BillUnknownFailure: ke.SMS.BillUnknownFailure, Backoff: ke.SMS.ResubmitBackoff, MaxAttempts: ke.SMS.HandoffAttempts, ExpiredBillable: ke.SMS.ExpiredBillable}
	for _, x := range ke.SMS.DLRReasons {
		r.Reasons = append(r.Reasons, domain.ReasonRule{Network: x.Network, Stat: x.Stat, Err: x.Err, Code: x.Code})
	}
	for _, x := range ke.SMS.PermanentErrors {
		r.Permanent = append(r.Permanent, domain.PermanentRule{Network: x.Network, Err: x.Err})
	}
	return r
}
