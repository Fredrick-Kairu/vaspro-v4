//go:build integration

package app_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/ussddeps"
)

const migrationsDir = "../../../migrations/ussd"

var (
	t0        = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	numberKey = []byte("test-number-hash-key-0000000000000")
	kmsKey    = []byte("0123456789abcdef0123456789abcdef") // a made-up 32-byte test key
)

// deadlineCut bounds a step whose URLs miss their shares: far more than
// the 600ms budget, far less than a URL that's never cut off (it holds
// until the test ends). It shows a deadline cut the call without timing
// the budget on a busy machine; TestStepLatency_WithinTheBudget times it
// (make test-perf, alone, as CLAUDE.md asks of timing tests).
const deadlineCut = 5 * time.Second

// fakeMetrics records what the service counts.
type fakeMetrics struct {
	mu       sync.Mutex
	ended    map[string]int // environment/reason
	unknown  []string       // gateway/code
	long     []string       // encoding/units/limit
	blocked  int            // steps that couldn't read the blocked set
	charging []string       // networks the ledger couldn't hold a session on
}

func (f *fakeMetrics) ChargingFailed(network string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.charging = append(f.charging, network)
}

func (f *fakeMetrics) SessionEnded(env string, r domain.Reason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended == nil {
		f.ended = map[string]int{}
	}
	f.ended[env+"/"+string(r)]++
}

func (f *fakeMetrics) UnknownNetwork(gateway, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unknown = append(f.unknown, gateway+"/"+code)
}

func (f *fakeMetrics) BlockedSetUnavailable() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocked++
}

func (f *fakeMetrics) LongScreen(encoding string, units, limit int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.long = append(f.long, encoding+"/"+strconv.Itoa(units)+"/"+strconv.Itoa(limit))
}

type harness struct {
	t        *testing.T
	super    *vasdb.Pool
	svc      *app.Service
	gw       adapters.Gateway
	clk      *clock.Fake
	charger  *app.LedgerCharger
	ledger   *ussddeps.Ledger
	metrics  *fakeMetrics
	sessions *adapters.RedisSessions
	env      *vascrypto.Envelope
	tenant   uuid.UUID
	// apps is the apps API's use cases; user may manage tenant's apps.
	apps     *app.Apps
	accounts *ussddeps.Accounts
	user     uuid.UUID
	billing  *ussddeps.Billing
	blocked  *adapters.RedisBlockedCodes
	redis    *cache.Cache
}

// testPack is KE's with VASPRO's live parent code 309, live self-service
// open with fees set, and a short budget
// for SAFARICOM: 600ms, of which 500ms is the app's (250ms each with a
// failover).
func testPack(t *testing.T) *packs.Pack {
	t.Helper()
	p, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	u := *p.USSD
	u.LiveParentCodes = []string{"309"}
	// Live self-service open, with fees (KE's are pending finance).
	channelFee, rangeFee := int64(150000), int64(1200000)
	u.SelfServiceOpen, u.SharedChannelFeeMinor, u.ExtensionRangeFeeMinor = true, &channelFee, &rangeFee
	u.BudgetMargin = 100 * time.Millisecond
	u.Networks = map[string]packs.USSDNetwork{}
	for k, n := range p.USSD.Networks {
		n.ResponseBudget = 600 * time.Millisecond
		u.Networks[k] = n
	}
	p.USSD = &u
	return p
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE ussd_app LOGIN PASSWORD 'ussd_app'; GRANT ussd_service TO ussd_app;`); err != nil {
		t.Fatal(err)
	}
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=ussd,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("ussd_app", "ussd_app")+"&search_path=ussd,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.SecretKeyID: kmsKey})
	if err != nil {
		t.Fatal(err)
	}
	pack := testPack(t)
	gw, err := adapters.NewGateway("vaspro", pack.USSD)
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(t0)
	redis := testkit.StartRedis(t)
	h := &harness{t: t, super: super, gw: gw, clk: clk, metrics: &fakeMetrics{}, ledger: ussddeps.NewLedger(),
		sessions: adapters.NewRedisSessions(redis), env: vascrypto.NewEnvelope(kms), tenant: uuid.New(),
		blocked: adapters.NewRedisBlockedCodes(redis), billing: ussddeps.NewBilling(), redis: redis}
	h.charger = &app.LedgerCharger{Ledger: h.ledger, Pack: pack, Clock: clk, Share: deadlineCut, Metrics: h.metrics}
	h.svc = &app.Service{
		Pool: pool, Sessions: h.sessions, Apps: adapters.NewClientURLs(egress.Config{AllowInsecure: true}, clk),
		Charger: h.charger, Secrets: h.env, Clock: clk, Pack: pack, Metrics: h.metrics, NumberKey: numberKey,
		Grace: 10 * time.Minute, Blocked: h.blocked,
	}
	h.accounts, h.user = ussddeps.NewAccounts(), uuid.New()
	h.accounts.AddMember(h.tenant, h.user, app.PermRead, app.PermManage)
	h.apps = &app.Apps{Pool: pool, Accounts: h.accounts, Secrets: h.env, Clock: clk, Pack: pack, AllowInsecureURLs: true,
		Billing: h.billing, Blocked: h.blocked, Grace: 10 * time.Minute}
	return h
}

// manager is the harness's user, who may manage the tenant's apps.
func (h *harness) manager() app.Caller { return app.Caller{User: h.user, Session: uuid.New()} }

type appSpec struct {
	mode          store.UssdAppMode
	url, failover string
	unavailable   string
	secret        []byte
	environment   string // live unless given
}

// seed makes a live app and a code for it (the shared channel *309*<ext>#
// with ext in 10..19, or a dedicated code), as tenant h.tenant.
func (h *harness) seed(a appSpec, code store.CreateCodeParams) (store.UssdApp, store.UssdCode) {
	h.t.Helper()
	ap, c, err := h.trySeed(a, code, false)
	if err != nil {
		h.t.Fatalf("seeding: %v", err)
	}
	return ap, c
}

// trySeed is seed answering its error; corrupt skips the foreign keys
// for its own transaction (session_replication_role), as a corrupt or
// hand-edited row would, so a guard behind them can be tested.
func (h *harness) trySeed(a appSpec, code store.CreateCodeParams, corrupt bool) (store.UssdApp, store.UssdCode, error) {
	h.t.Helper()
	ctx := context.Background()
	var ap store.UssdApp
	var c store.UssdCode
	err := h.super.WithTenantTx(ctx, h.tenant, func(ctx context.Context, tx pgx.Tx) error {
		if corrupt {
			if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
				return err
			}
		}
		q := store.New(tx)
		p := store.CreateAppParams{ID: uuid.New(), TenantID: h.tenant, Environment: "live", Name: "App", Mode: a.mode,
			DefaultMessage: "Try again later", At: t0}
		if a.environment != "" {
			p.Environment = a.environment
		}
		if a.url != "" {
			p.Url = pgtype.Text{String: a.url, Valid: true}
		}
		if a.failover != "" {
			p.FailoverUrl = pgtype.Text{String: a.failover, Valid: true}
		}
		if a.unavailable != "" {
			p.UnavailableMessage = pgtype.Text{String: a.unavailable, Valid: true}
		}
		if a.secret != nil {
			sealed, err := h.env.Seal(ctx, app.SecretKeyID, a.secret)
			if err != nil {
				return err
			}
			p.SigningSecretSealed = sealed
		}
		var err error
		if ap, err = q.CreateApp(ctx, p); err != nil {
			return err
		}
		code.ID, code.TenantID, code.AppID, code.At = uuid.New(), h.tenant, pgtype.UUID{Bytes: ap.ID, Valid: true}, t0
		if code.Environment == "" {
			code.Environment = "live"
		}
		c, err = q.CreateCode(ctx, code)
		return err
	})
	return ap, c, err
}

func channel(ext int32) store.CreateCodeParams {
	return store.CreateCodeParams{Kind: store.UssdCodeKindUssdSharedChannel, Status: store.UssdCodeStatusActive,
		Parent: pgtype.Text{String: "309", Valid: true}, ExtensionFrom: pgtype.Int4{Int32: ext, Valid: true},
		ExtensionTo: pgtype.Int4{Int32: ext, Valid: true}, Source: "self_service"}
}

// form is a gateway step (the VASPRO gateway's provisional shape).
func form(session, code, text string) url.Values {
	return url.Values{"sessionId": {session}, "serviceCode": {code}, "phoneNumber": {"+254700000001"},
		"networkCode": {"63902"}, "text": {text}}
}

// step sends a form through the adapter and the service.
func (h *harness) step(f url.Values) app.Result {
	h.t.Helper()
	body := f.Encode()
	r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req, err := h.gw.Parse(r)
	if err != nil {
		h.t.Fatalf("parse: %v", err)
	}
	res, err := h.svc.Handle(context.Background(), app.Step{Gateway: h.gw, Request: req, Body: []byte(body),
		ContentType: "application/x-www-form-urlencoded"})
	if err != nil {
		h.t.Fatalf("handle: %v", err)
	}
	return res
}

// ended are the ussd_session.ended events written, oldest first.
func (h *harness) ended() []map[string]any {
	h.t.Helper()
	rows, err := h.super.Query(context.Background(),
		`SELECT payload FROM ussd.outbox_events WHERE event_type = 'ussd_session.ended' ORDER BY occurred_at, id`)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			h.t.Fatal(err)
		}
		if strings.Contains(string(raw), "254700000001") {
			h.t.Fatalf("an event carries the number: %s", raw)
		}
		var env struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, env.Data)
	}
	return out
}

func (h *harness) dailySessions() int64 {
	h.t.Helper()
	var n int64
	if err := h.super.QueryRow(context.Background(), `SELECT coalesce(sum(sessions), 0) FROM ussd.daily_sessions`).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func numberHash() string {
	m := hmac.New(sha256.New, numberKey)
	m.Write([]byte("254700000001"))
	return hex.EncodeToString(m.Sum(nil))
}

// clientApp is a client's URL answering from a script; it records what
// it received.
type clientApp struct {
	*httptest.Server
	mu       sync.Mutex
	got      []received
	answer   func(n int, r received) (status int, body string, wait bool)
	released chan struct{}
}

type received struct {
	header http.Header
	body   []byte
	form   url.Values
}

func newClientApp(t *testing.T, answer func(n int, r received) (int, string, bool)) *clientApp {
	c := &clientApp{answer: answer, released: make(chan struct{})}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(b))
		rec := received{header: r.Header.Clone(), body: b, form: f}
		c.mu.Lock()
		c.got = append(c.got, rec)
		n := len(c.got)
		c.mu.Unlock()
		status, body, wait := c.answer(n, rec)
		if wait { // miss the budget
			select {
			case <-r.Context().Done():
			case <-c.released:
			}
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(func() { close(c.released); c.Close() })
	return c
}

func (c *clientApp) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.got)
}

func (c *clientApp) call(i int) received {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got[i]
}

func script(bodies ...string) func(int, received) (int, string, bool) {
	return func(n int, _ received) (int, string, bool) {
		if n > len(bodies) {
			return 200, "END out of script", false
		}
		if bodies[n-1] == "MISS" {
			return 0, "", true
		}
		return 200, bodies[n-1], false
	}
}
