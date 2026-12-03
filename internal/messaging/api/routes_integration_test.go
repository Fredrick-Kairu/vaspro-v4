//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/staffcheck"
)

type env struct {
	h        http.Handler
	pool     *vasdb.Pool
	tenant   uuid.UUID
	access   *messagingdeps.Access
	identity *staffcheck.Fake
}

func newEnv(t *testing.T) env {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/messaging"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE messaging_app LOGIN PASSWORD 'messaging_app'; GRANT messaging_service TO messaging_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("messaging_app", "messaging_app")+"&search_path=messaging,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sandboxes, err := packs.LoadSandboxes("../../../packs")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	e := env{pool: pool, tenant: uuid.New(), access: messagingdeps.NewAccess(), identity: staffcheck.New()}
	accounts, ledger := messagingdeps.NewAccounts(), messagingdeps.NewLedger()
	accounts.Set(e.tenant, messagingdeps.Starter())
	ledger.SetRate("KE", decimal.NewFromInt(1))
	ledger.Fund(e.tenant, decimal.NewFromInt(100))
	clk := clock.NewFake(time.Date(2026, 11, 24, 6, 0, 0, 0, time.UTC))
	a, err := app.New(app.Deps{
		Pool: pool, Clock: clk, Access: e.access, Accounts: accounts, Contacts: messagingdeps.NewContacts(), Ledger: ledger,
		Identity: e.identity, Limits: adapters.NewLimitStore(testkit.StartRedis(t)),
		Packs: map[string]*packs.Pack{"KE": ke}, Routes: routes, HashKey: make([]byte, 32), Sandboxes: sandboxes,
		Reports: app.ReportConfig{
			Rules:    domain.DLRRules{BillUnknownFailure: true, Backoff: ke.SMS.ResubmitBackoff, MaxAttempts: ke.SMS.HandoffAttempts},
			TokenKey: reportKey, SourceCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = api.Routes(api.NewHandlers(a), nil, nil, idempotency.NewPostgresStore(pool))
	return e
}

type who map[string]string

func user(id, session uuid.UUID) who {
	return who{api.HeaderUserID: id.String(), api.HeaderSessionID: session.String()}
}

func client(id, tenant uuid.UUID, env string) who {
	return who{api.HeaderClientID: id.String(), api.HeaderTenantID: tenant.String(), api.HeaderEnvironment: env}
}

func (e env) do(t *testing.T, method, path string, w who, key string, body any) (int, map[string]any) {
	t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	for k, v := range w {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// bodies are a valid request body per operation.
var bodies = map[string]any{
	"sendMessage":      map[string]any{"to": "0700000001", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional"},
	"sendMessageBatch": map[string]any{"sender_id": "VASPRO", "purpose": "transactional", "messages": []any{map[string]any{"to": "0700000001", "text": "Karibu"}}},
	"setLimit":         map[string]any{"scope": "account", "metric": "messages", "period": "day", "value": "100"},
	"createCampaign": map[string]any{"name": "November", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional",
		"audience": map[string]any{"type": "group", "id": "0193b1e0-1a2b-7c3d-8e4f-506172839405"}},
	"createRecipientUpload": map[string]any{"file_name": "recipients.csv", "content_type": "text/csv"},
}

var reads = map[string]bool{"getMessageTimeline": true, "listMessages": true, "getMessage": true, "listLimits": true, "listCampaigns": true, "getCampaign": true, "getRecipientUpload": true}

// TestOperations_WhoMayCall: every operation in the spec, called by
// nobody, a stranger, another account's client, a client of no known
// environment and a
// read-only member. It fails if an operation has no case.
func TestOperations_WhoMayCall(t *testing.T) {
	e := newEnv(t)
	spec, err := openapi3.NewLoader().LoadFromFile("../../../docs/api/messaging.yaml")
	if err != nil {
		t.Fatal(err)
	}
	reader, readerSession := uuid.New(), uuid.New()
	e.access.Grant(reader, e.tenant, app.PermRead)
	e.identity.StepUp(reader, readerSession)
	// The engine's delivery-report routes have no caller; TestDeliveryReportsHTTP covers them.
	public := map[string]bool{"receiveDeliveryReport": true, "receiveDeliveryReportForm": true}
	known := map[string]bool{"sendMessage": true, "sendMessageBatch": true, "setLimit": true, "deleteLimit": true, "listMessages": true, "getMessage": true, "listLimits": true,
		"createCampaign": true, "listCampaigns": true, "getCampaign": true, "cancelCampaign": true,
		"createRecipientUpload": true, "getRecipientUpload": true, "confirmRecipientUpload": true, "getMessageTimeline": true}
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			if public[op.OperationID] {
				continue
			}
			if !known[op.OperationID] {
				t.Errorf("%s has no case here", op.OperationID)
				continue
			}
			p := strings.NewReplacer("{tenantId}", e.tenant.String(), "{messageId}", "msg_"+uuid.NewString(), "{limitId}", uuid.NewString(),
				"{campaignId}", uuid.NewString(), "{uploadId}", uuid.NewString()).Replace(path)
			key := ""
			if method != http.MethodGet {
				key = op.OperationID + "-"
			}
			t.Run(op.OperationID, func(t *testing.T) {
				cases := []struct {
					name   string
					w      who
					status int
					code   string
				}{
					{"nobody", who{}, 401, "AUTH-4010"},
					{"a stranger", user(uuid.New(), uuid.New()), 404, "VAL-4003"},
					{"another account's client", client(uuid.New(), uuid.New(), "live"), 404, "VAL-4003"},
				}
				if op.OperationID == "listLimits" || op.OperationID == "setLimit" || op.OperationID == "deleteLimit" {
					cases = append(cases, struct {
						name   string
						w      who
						status int
						code   string
					}{"the account's own client", client(uuid.New(), e.tenant, "live"), 403, "AUTH-4024"})
				} else {
					cases = append(cases, struct {
						name   string
						w      who
						status int
						code   string
					}{"the account's client of no known environment", client(uuid.New(), e.tenant, "staging"), 404, "VAL-4003"})
				}
				if !reads[op.OperationID] {
					cases = append(cases, struct {
						name   string
						w      who
						status int
						code   string
					}{"a reader", user(reader, readerSession), 403, "AUTH-4024"})
				}
				for i, c := range cases {
					status, body := e.do(t, method, p, c.w, key+string(rune('a'+i)), bodies[op.OperationID])
					if status != c.status || body["code"] != c.code {
						t.Errorf("%s: %d %v, want %d %s", c.name, status, body["code"], c.status, c.code)
					}
				}
				if reads[op.OperationID] {
					if status, body := e.do(t, method, p, user(reader, readerSession), "", nil); status == 403 || status == 401 {
						t.Errorf("a reader: %d %v", status, body)
					}
				}
			})
		}
	}
}

// TestFlow sends, reads, lists and manages limits over HTTP.
func TestFlow(t *testing.T) {
	e := newEnv(t)
	sender, session := uuid.New(), uuid.New()
	e.access.Grant(sender, e.tenant, app.PermSend, app.PermRead, app.PermManage)
	e.identity.StepUp(sender, session)
	me := user(sender, session)
	base := "/v1/messaging/tenants/" + e.tenant.String()

	status, m := e.do(t, http.MethodPost, base+"/messages", me, "k1", map[string]any{
		"to": "0700000001", "sender_id": "vaspro", "text": "Your order 4471 is on its way.", "purpose": "transactional", "client_ref": "order-4471",
	})
	if status != http.StatusAccepted || m["status"] != "accepted" || m["to"] != "+254700000001" || m["tokens"] != "1" || !strings.HasPrefix(m["id"].(string), "msg_") {
		t.Fatalf("send: %d %v", status, m)
	}
	t.Run("a repeated key returns the first answer, one message", func(t *testing.T) {
		status, again := e.do(t, http.MethodPost, base+"/messages", me, "k1", map[string]any{
			"to": "0700000001", "sender_id": "vaspro", "text": "Your order 4471 is on its way.", "purpose": "transactional", "client_ref": "order-4471",
		})
		var n int
		if err := e.pool.WithTenantTx(context.Background(), e.tenant, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM messages`).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		if status != http.StatusAccepted || again["id"] != m["id"] || n != 1 {
			t.Fatalf("%d %v, %d messages", status, again["id"], n)
		}
	})
	t.Run("a refusal has its code", func(t *testing.T) {
		status, body := e.do(t, http.MethodPost, base+"/messages", me, "k2", map[string]any{"to": "07120", "sender_id": "VASPRO", "text": "x", "purpose": "transactional"})
		if status != http.StatusUnprocessableEntity || body["code"] != "VAL-4020" {
			t.Fatalf("%d %v", status, body)
		}
	})
	t.Run("a batch", func(t *testing.T) {
		status, body := e.do(t, http.MethodPost, base+"/message-batches", me, "k3", map[string]any{
			"sender_id": "VASPRO", "purpose": "transactional",
			"messages": []any{map[string]any{"to": "0700000002", "text": "a"}, map[string]any{"to": "07120", "text": "b"}},
		})
		if status != http.StatusAccepted || body["accepted"] != float64(1) || body["rejected"] != float64(1) {
			t.Fatalf("%d %v", status, body)
		}
	})
	t.Run("read and list", func(t *testing.T) {
		status, got := e.do(t, http.MethodGet, base+"/messages/"+m["id"].(string), me, "", nil)
		if status != http.StatusOK || got["client_ref"] != "order-4471" {
			t.Fatalf("get: %d %v", status, got)
		}
		status, list := e.do(t, http.MethodGet, base+"/messages?limit=2", me, "", nil)
		if status != http.StatusOK || len(list["messages"].([]any)) != 2 || list["next_cursor"] == nil {
			t.Fatalf("list: %d %v", status, list)
		}
		if status, body := e.do(t, http.MethodGet, base+"/messages/not-an-id", me, "", nil); status != http.StatusNotFound || body["code"] != "VAL-4003" {
			t.Fatalf("a malformed ID: %d %v", status, body)
		}
	})
	t.Run("limits", func(t *testing.T) {
		status, l := e.do(t, http.MethodPost, base+"/limits", me, "k4", map[string]any{"scope": "account", "metric": "messages", "period": "day", "value": "100"})
		if status != http.StatusCreated || l["hard"] != true || l["warn_percent"] != float64(80) {
			t.Fatalf("set: %d %v", status, l)
		}
		if status, again := e.do(t, http.MethodPost, base+"/limits", me, "k5", map[string]any{"scope": "account", "metric": "messages", "period": "day", "value": "200", "hard": false}); status != http.StatusOK || again["id"] != l["id"] || again["hard"] != false {
			t.Fatalf("replace: %d %v", status, again)
		}
		status, list := e.do(t, http.MethodGet, base+"/limits", me, "", nil)
		if status != http.StatusOK || len(list["limits"].([]any)) != 1 || len(list["tier_caps"].([]any)) != 2 {
			t.Fatalf("list: %d %v", status, list)
		}
		if status, body := e.do(t, http.MethodPost, base+"/limits", user(sender, uuid.New()), "k6", map[string]any{"scope": "account", "metric": "messages", "period": "day", "value": "1"}); status != http.StatusUnauthorized || body["code"] != "AUTH-4012" {
			t.Fatalf("without step-up: %d %v", status, body)
		}
		if status, body := e.do(t, http.MethodPost, base+"/limits", me, "k7", map[string]any{"scope": "account", "metric": "messages", "period": "day", "value": "0.5"}); status != http.StatusBadRequest || body["code"] != "VAL-4000" {
			t.Fatalf("half a message: %d %v", status, body)
		}
		if status, _ := e.do(t, http.MethodDelete, base+"/limits/"+l["id"].(string), me, "k8", nil); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
	})
}

var reportKey = []byte("0123456789abcdef0123456789abcdef")

// TestDeliveryReportsHTTP: the engine's DLR route (task 7.9) needs no
// session or Idempotency-Key; the token and the engine's address are
// checked; anything else it sends is answered 200.
func TestDeliveryReportsHTTP(t *testing.T) {
	e := newEnv(t)
	sender, session := uuid.New(), uuid.New()
	e.access.Grant(sender, e.tenant, app.PermSend, app.PermRead)
	base := "/v1/messaging/tenants/" + e.tenant.String()
	send := func(key, to string) string {
		status, m := e.do(t, http.MethodPost, base+"/messages", user(sender, session), key, map[string]any{"to": to, "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional"})
		if status != http.StatusAccepted {
			t.Fatalf("send: %d %v", status, m)
		}
		return m["id"].(string)
	}
	statusOf := func(id string) string {
		_, m := e.do(t, http.MethodGet, base+"/messages/"+id, user(sender, session), "", nil)
		return fmt.Sprint(m["status"])
	}
	corrOf := func(id string) string {
		var c string
		_ = e.pool.WithTenantTx(context.Background(), e.tenant, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT correlator::text FROM messages WHERE id = $1`, strings.TrimPrefix(id, "msg_")).Scan(&c)
		})
		return c
	}
	token := domain.DLRToken(reportKey, "kannel_v3")
	call := func(method, path, ip, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if ip != "" {
			req.Header.Set(api.HeaderClientIP, ip)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	q := func(corr string, typ int) string {
		return url.Values{"type": {fmt.Sprint(typ)}, "message_id": {corr}, "MSISDN": {"254700000003"}, "dlrvalue": {"stat:DELIVRD err:000"}}.Encode()
	}

	first := send("r1", "0700000003")
	if code, body := call(http.MethodGet, "/v1/messaging/dlr/kannel_v3/"+token+"?"+q(corrOf(first), 1), "192.0.2.10", ""); code != http.StatusOK || body != "OK" {
		t.Fatalf("GET: %d %q", code, body)
	}
	if s := statusOf(first); s != "delivered" {
		t.Fatalf("after GET: %s", s)
	}
	second := send("r2", "0700000004")
	if code, body := call(http.MethodPost, "/v1/messaging/dlr/kannel_v3/"+token, "192.0.2.10", q(corrOf(second), 2)); code != http.StatusOK {
		t.Fatalf("POST: %d %q", code, body)
	}
	if s := statusOf(second); s != "failed" {
		t.Fatalf("after POST: %s", s)
	}
	if code, _ := call(http.MethodGet, "/v1/messaging/dlr/kannel_v3/"+token+"?"+q("5000000013", 1), "192.0.2.10", ""); code != http.StatusOK {
		t.Fatalf("a v3 correlator: %d", code)
	}
	for name, c := range map[string]struct {
		path, ip string
		code     int
		problem  string
	}{
		"a wrong token":            {"/v1/messaging/dlr/kannel_v3/" + strings.Repeat("0", 64), "192.0.2.10", 401, "AUTH-4013"},
		"an address outside range": {"/v1/messaging/dlr/kannel_v3/" + token, "198.51.100.7", 401, "AUTH-4013"},
		"no address":               {"/v1/messaging/dlr/kannel_v3/" + token, "", 401, "AUTH-4013"},
		"an unknown source":        {"/v1/messaging/dlr/safaricom_6d/" + domain.DLRToken(reportKey, "safaricom_6d"), "192.0.2.10", 404, "VAL-4003"},
	} {
		code, body := call(http.MethodGet, c.path+"?"+q(corrOf(first), 2), c.ip, "")
		if code != c.code || !strings.Contains(body, c.problem) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if s := statusOf(first); s != "delivered" {
		t.Fatalf("a refused report changed it: %s", s)
	}
}

// TestCampaignsHTTP schedules, reads, lists and cancels a campaign over
// HTTP (task 7.11).
func TestCampaignsHTTP(t *testing.T) {
	e := newEnv(t)
	u, session := uuid.New(), uuid.New()
	e.access.Grant(u, e.tenant, app.PermSend, app.PermRead, app.PermManage)
	me := user(u, session)
	base := "/v1/messaging/tenants/" + e.tenant.String() + "/campaigns"

	status, body := e.do(t, http.MethodPost, base, me, "c1", bodies["createCampaign"])
	if status != 201 || body["status"] != "scheduled" || body["encoding"] != "gsm7" || body["sender_id"] != "VASPRO" || body["pace"] != float64(60) {
		t.Fatalf("%d %v", status, body)
	}
	id := body["id"].(string)
	if again, b := e.do(t, http.MethodPost, base, me, "c1", bodies["createCampaign"]); again != 201 || b["id"] != id {
		t.Fatalf("the same key: %d %v", again, b)
	}
	if status, body := e.do(t, http.MethodGet, base+"/"+id, me, "", nil); status != 200 || body["id"] != id {
		t.Fatalf("read %d %v", status, body)
	}
	if status, body := e.do(t, http.MethodGet, base+"?status=scheduled&limit=10", me, "", nil); status != 200 || len(body["campaigns"].([]any)) != 1 {
		t.Fatalf("list %d %v", status, body)
	}
	if status, body := e.do(t, http.MethodPost, base+"/"+id+"/cancellation", me, "x1", nil); status != 200 || body["status"] != "cancelled" {
		t.Fatalf("cancel %d %v", status, body)
	}
	if status, body := e.do(t, http.MethodPost, base+"/"+id+"/cancellation", me, "x2", nil); status != 409 || body["code"] != "VAL-4028" {
		t.Fatalf("cancel again %d %v", status, body)
	}
	for name, c := range map[string]struct {
		change map[string]any
		status int
		code   string
	}{
		"another sender": {map[string]any{"sender_id": "OTHER"}, 422, "RTE-6020"},
		"a pace of 0":    {map[string]any{"pace": 0}, 400, "VAL-4000"},
	} {
		b := map[string]any{}
		for k, v := range bodies["createCampaign"].(map[string]any) {
			b[k] = v
		}
		for k, v := range c.change {
			b[k] = v
		}
		if status, body := e.do(t, http.MethodPost, base, me, "bad-"+name, b); status != c.status || body["code"] != c.code {
			t.Errorf("%s: %d %v", name, status, body)
		}
	}
	if status, body := e.do(t, http.MethodGet, base+"/not-an-id", me, "", nil); status != 404 || body["code"] != "VAL-4003" {
		t.Fatalf("a malformed ID: %d %v", status, body)
	}
	up := "/v1/messaging/tenants/" + e.tenant.String() + "/recipient-uploads"
	if status, body := e.do(t, http.MethodPost, up, me, "u1", bodies["createRecipientUpload"]); status != 400 || body["code"] != "VAL-4000" {
		t.Fatalf("uploads with no storage: %d %v", status, body)
	}
}

// TestSendShowsItsAutoBuyAndLinks: every message links to itself and its
// timeline; a sandbox send whose hold bought the wallet's starting
// tokens says so, with a link to the balances where the purchase shows
// (task 8.2b, OQ-36).
func TestSendShowsItsAutoBuyAndLinks(t *testing.T) {
	e := newEnv(t)
	base := "/v1/messaging/tenants/" + e.tenant.String()
	sandbox := client(uuid.New(), e.tenant, "sandbox")

	status, m := e.do(t, http.MethodPost, base+"/messages", sandbox, "s1", map[string]any{
		"to": "0700000001", "sender_id": "VASPRO", "text": "Test message", "purpose": "transactional",
	})
	if status != http.StatusAccepted {
		t.Fatalf("send: %d %v", status, m)
	}
	ab, _ := m["auto_buy"].(map[string]any)
	if ab["tokens"] != "1000" || ab["currency"] != "XTS" || ab["cost_minor"] != float64(80000) || ab["transaction_id"] == "" {
		t.Fatalf("auto_buy %v", m["auto_buy"])
	}
	links, _ := m["links"].(map[string]any)
	self := base + "/messages/" + m["id"].(string)
	if links["self"] != self || links["timeline"] != self+"/timeline" || links["balances"] != "/v1/ledger/tenants/"+e.tenant.String()+"/balances" {
		t.Fatalf("links %v", links)
	}
	status, tl := e.do(t, http.MethodGet, self+"/timeline", sandbox, "", nil)
	entries, _ := tl["entries"].([]any)
	if status != http.StatusOK || len(entries) < 2 {
		t.Fatalf("timeline %d %v", status, tl)
	}
	if first := entries[0].(map[string]any); first["kind"] != "auto_buy" || first["tokens"] != "1000" || first["currency"] != "XTS" {
		t.Fatalf("the timeline starts %v", first)
	}

	status, again := e.do(t, http.MethodPost, base+"/messages", sandbox, "s2", map[string]any{
		"to": "0700000002", "sender_id": "VASPRO", "text": "Test message", "purpose": "transactional",
	})
	links, _ = again["links"].(map[string]any)
	if status != http.StatusAccepted || again["auto_buy"] != nil || links["balances"] != nil || links["self"] == nil {
		t.Fatalf("a send that bought nothing: %d %v", status, again)
	}
}
