//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/domain"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/ledgerposter"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/paylinks"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/staffdirectory"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/tenantinfo"
)

type harness struct {
	srv     *httptest.Server
	super   *vasdb.Pool
	access  *tenantinfo.Fake
	staff   *staffdirectory.Fake
	billing *paylinks.Fake
	card    *cardprovider.Fake
}

var (
	callbackSecret = bytes.Repeat([]byte{5}, 32)
	checkoutSecret = bytes.Repeat([]byte{6}, 32)
)

func newHarness(t *testing.T) harness {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/payments"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE payments_app LOGIN PASSWORD 'payments_app'; GRANT payments_service TO payments_app;`); err != nil {
		t.Fatal(err)
	}
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=payments,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("payments_app", "payments_app")+"&search_path=payments,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	access, staff, billing := tenantinfo.New(), staffdirectory.New(), paylinks.New()
	card := cardprovider.New("paystack")
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.CardTokensKMSKeyID: bytes.Repeat([]byte{8}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(app.Deps{
		Pool: pool, Accounts: access, Identity: staff, Packs: map[string]*packs.Pack{"KE": ke}, Ledger: ledgerposter.New(),
		CheckoutSecret: checkoutSecret, CheckoutBaseURL: "https://pay.example.test",
		CallbackSecret: callbackSecret, CallbackCIDRs: []netip.Prefix{netip.MustParsePrefix("196.201.214.0/24")},
		Limiter: fullLimiter{}, Billing: billing,
		CardProviders: map[string]adapters.CardProvider{"paystack": card}, LiveCardProvider: "paystack", KMS: kms,
	})
	if err := svc.SyncRails(ctx); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Routes(api.NewHandlers(svc), slog.New(slog.NewTextHandler(io.Discard, nil)), nil, idempotency.NewPostgresStore(pool)))
	t.Cleanup(srv.Close)
	if _, err := super.Exec(ctx, `INSERT INTO rail_accounts (id, rail_code, account_type, number, display_name, uses, status, verified_at)
		VALUES (gen_random_uuid(), 'card_paystack', 'merchant', 'M-1', 'VASPRO', '{vaspro_topups}', 'active', now())`); err != nil {
		t.Fatal(err)
	}
	return harness{srv: srv, super: super, access: access, staff: staff, billing: billing, card: card}
}

func (h harness) seedPaybill(t *testing.T, status string) {
	t.Helper()
	verified := "NULL"
	if status == "active" {
		verified = "now()"
	}
	if _, err := h.super.Exec(context.Background(), `
		INSERT INTO rail_accounts (id, rail_code, account_type, number, display_name, uses, status, verified_at)
		VALUES (gen_random_uuid(), 'mpesa_ke', 'paybill', '600100', 'VASPRO', '{vaspro_topups}', $1, `+verified+`)`, status); err != nil {
		t.Fatal(err)
	}
}

// get calls path as user (uuid.Nil: no user header) and decodes the
// JSON body.
func (h harness) get(t *testing.T, path string, user uuid.UUID) (int, map[string]any) {
	t.Helper()
	return h.do(t, http.MethodGet, path, user, nil, nil)
}

// do sends method path as user with body (JSON) and extra headers; a
// write gets a fresh Idempotency-Key unless headers give one.
func (h harness) do(t *testing.T, method, path string, user uuid.UUID, body any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", uuid.NewString())
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if user != uuid.Nil {
		req.Header.Set(api.HeaderUserID, user.String())
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: the test's own server
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var decoded map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&decoded)
	return resp.StatusCode, decoded
}

func wantProblem(t *testing.T, status int, body map[string]any, wantStatus int, code string) {
	t.Helper()
	if status != wantStatus || body["code"] != code {
		t.Fatalf("got %d %v, want %d %s", status, body, wantStatus, code)
	}
}

// TestTenantOperations_NeedBillingPermissions: every
// /v1/payments/tenants/ operation is 401 without a user, VAL-4003 for
// someone outside the account, and AUTH-4024 for a member without
// billing:read; writes need billing:manage, so a reader gets AUTH-4024
// there too. It fails if an operation has no case.
func TestTenantOperations_NeedBillingPermissions(t *testing.T) {
	h := newHarness(t)
	h.seedPaybill(t, "active")
	spec, err := openapi3.NewLoader().LoadFromFile("../../../docs/api/payments.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tenant, member, reader := uuid.New(), uuid.New(), uuid.New()
	h.access.Grant(member, tenant, "KE", "KES")
	h.access.Grant(reader, tenant, "KE", "KES", app.PermBillingRead)
	topup := h.seedTopup(t, tenant)

	writes := map[string]bool{"createTopup": true, "createCheckoutLink": true, "addPayer": true, "removePayer": true,
		"createCardTopup": true, "removeCard": true}
	bodies := map[string]any{
		"createTopup":        map[string]any{"amount_minor": 150000, "payer_phone": "+254708374149"},
		"createCheckoutLink": map[string]any{"amount_minor": 150000},
		"addPayer":           map[string]any{"phone": "+254700000001"},
		"createCardTopup":    map[string]any{"amount_minor": 150000},
	}
	var ops []string
	for path, item := range spec.Paths.Map() {
		if !strings.HasPrefix(path, "/v1/payments/tenants/") {
			continue
		}
		for method, op := range item.Operations() {
			ops = append(ops, op.OperationID)
			concrete := strings.NewReplacer("{tenantId}", tenant.String(), "{topupId}", topup.String(), "{payerId}", uuid.NewString(), "{cardId}", uuid.NewString()).Replace(path)
			body := bodies[op.OperationID]
			t.Run(op.OperationID, func(t *testing.T) {
				status, got := h.do(t, method, concrete, uuid.Nil, body, nil)
				wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4010")
				status, got = h.do(t, method, concrete, uuid.New(), body, nil)
				wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
				status, got = h.do(t, method, concrete, member, body, nil)
				wantProblem(t, status, got, http.StatusForbidden, "AUTH-4024")
				status, got = h.do(t, method, concrete, reader, body, nil)
				if writes[op.OperationID] {
					wantProblem(t, status, got, http.StatusForbidden, "AUTH-4024")
				} else if status != http.StatusOK {
					t.Fatalf("billing:read: %d %v", status, got)
				}
			})
		}
	}
	sort.Strings(ops)
	if want := "addPayer,createCardTopup,createCheckoutLink,createTopup,getTopup,getTopupDetails,listCards,listPayers,removeCard,removePayer"; strings.Join(ops, ",") != want {
		t.Fatalf("tenant operations in the spec %v, cases written for %s: add the new one's case", ops, want)
	}
}

// seedTopup inserts a pending top-up for tenant as the owner.
func (h harness) seedTopup(t *testing.T, tenant uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := h.super.Exec(context.Background(), `
		INSERT INTO payment_intents (id, tenant_id, purpose, rail_account_id, method, amount_minor, currency, payer_phone_e164,
		  account_reference, status, idempotency_key, expires_at)
		VALUES ($1, $2, 'wallet_topup', (SELECT id FROM rail_accounts WHERE rail_code = 'mpesa_ke' LIMIT 1), 'stk_push', 150000, 'KES', '+254708374149',
		  'ABC23456', 'pending', $3, now() + interval '3 minutes')`, id, tenant, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestReceiveStkCallback: Daraja's callback needs no session and no
// Idempotency-Key, and is refused (AUTH-4013) from outside Safaricom's
// ranges or without the paybill's token; a malformed body is VAL-4000.
func TestReceiveStkCallback(t *testing.T) {
	h := newHarness(t)
	h.seedPaybill(t, "active")
	var paybill uuid.UUID
	if err := h.super.QueryRow(context.Background(), `SELECT id FROM rail_accounts WHERE rail_code = 'mpesa_ke' LIMIT 1`).Scan(&paybill); err != nil {
		t.Fatal(err)
	}
	path := "/v1/payments/callbacks/daraja/" + paybill.String() + "/" + domain.CallbackToken(callbackSecret, paybill) + "/stk"
	safaricom := map[string]string{api.HeaderClientIP: "196.201.214.200", "Idempotency-Key": ""}
	body := map[string]any{"Body": map[string]any{}}

	status, got := h.do(t, http.MethodPost, path, uuid.Nil, body, safaricom)
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")

	bad := "/v1/payments/callbacks/daraja/" + paybill.String() + "/" + strings.Repeat("0", 64) + "/stk"
	status, got = h.do(t, http.MethodPost, bad, uuid.Nil, body, safaricom)
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4013")
	status, got = h.do(t, http.MethodPost, path, uuid.Nil, body, map[string]string{api.HeaderClientIP: "8.8.8.8", "Idempotency-Key": ""})
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4013")
	status, got = h.do(t, http.MethodPost, path, uuid.Nil, body, map[string]string{"Idempotency-Key": ""})
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4013")

	var n int
	if err := h.super.QueryRow(context.Background(), `SELECT count(*) FROM stk_callbacks`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d callbacks recorded, %v", n, err)
	}
}

func TestGetTopupDetails(t *testing.T) {
	h := newHarness(t)
	tenant, reader := uuid.New(), uuid.New()
	h.access.Grant(reader, tenant, "KE", "KES", app.PermBillingRead)
	path := "/v1/payments/tenants/" + tenant.String() + "/topup-details"

	status, body := h.get(t, path, reader)
	wantProblem(t, status, body, http.StatusServiceUnavailable, "PAY-6507")

	h.seedPaybill(t, "active")
	status, body = h.get(t, path, reader)
	if status != http.StatusOK || body["rail"] != "mpesa_ke" || body["paybill_number"] != "600100" || body["paybill_name"] != "VASPRO" ||
		body["currency"] != "KES" || len(body["account_number"].(string)) != 8 {
		t.Fatalf("got %d %v", status, body)
	}
	_, again := h.get(t, path, reader)
	if again["account_number"] != body["account_number"] {
		t.Fatalf("the number changed: %v then %v", body["account_number"], again["account_number"])
	}

	status, body = h.get(t, "/v1/payments/tenants/not-a-uuid/topup-details", reader)
	wantProblem(t, status, body, http.StatusNotFound, "VAL-4003")
}

// TestStaffOperations_NeedStaff: every /v1/payments/staff/ operation is
// 401 without a user and 403 AUTH-4025 for a user who isn't staff, and
// changes nothing. It fails if an operation has no case.
func TestStaffOperations_NeedStaff(t *testing.T) {
	h := newHarness(t)
	spec, err := openapi3.NewLoader().LoadFromFile("../../../docs/api/payments.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string]any{
		"matchCollectionNotice": map[string]any{"account_number": "ABC23456", "reason": "payer called"},
		"createStatementImport": map[string]any{"rail_account_id": uuid.NewString(), "date": "2026-11-11", "csv": "x"},
		"resolveReconException": map[string]any{"status": "resolved", "resolution": "explained"},
	}
	var ops []string
	for path, item := range spec.Paths.Map() {
		if !strings.HasPrefix(path, "/v1/payments/staff/") {
			continue
		}
		for method, op := range item.Operations() {
			ops = append(ops, op.OperationID)
			concrete := strings.NewReplacer("{noticeId}", uuid.NewString(), "{exceptionId}", uuid.NewString()).Replace(path)
			body := bodies[op.OperationID]
			t.Run(op.OperationID, func(t *testing.T) {
				status, got := h.do(t, method, concrete, uuid.Nil, body, nil)
				wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4010")
				status, got = h.do(t, method, concrete, uuid.New(), body, nil)
				wantProblem(t, status, got, http.StatusForbidden, "AUTH-4025")
			})
		}
	}
	sort.Strings(ops)
	if want := "createStatementImport,listReconExceptions,listSuspense,matchCollectionNotice,resolveReconException"; strings.Join(ops, ",") != want {
		t.Fatalf("staff operations in the spec %v, cases written for %s: add the new one's case", ops, want)
	}
}

// TestMatchCollectionNotice_Codes: a match needs a fresh step-up
// (AUTH-4012) and names a payment that exists (VAL-4003); the queue
// pages.
func TestMatchCollectionNotice_Codes(t *testing.T) {
	h := newHarness(t)
	staffID := h.staff.Add("ops@example.com")
	session := uuid.New()
	path := "/v1/payments/staff/collection-notices/" + uuid.NewString() + "/match"
	body := map[string]any{"account_number": "ABC23456", "reason": "payer called"}

	status, got := h.do(t, http.MethodPost, path, staffID, body, map[string]string{api.HeaderSessionID: session.String()})
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4012")
	h.staff.StepUp(staffID, session)
	status, got = h.do(t, http.MethodPost, path, staffID, body, map[string]string{api.HeaderSessionID: session.String()})
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
	status, got = h.do(t, http.MethodPost, path, staffID, map[string]any{"account_number": "ABC23456", "reason": " "}, map[string]string{api.HeaderSessionID: session.String()})
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")

	status, got = h.get(t, "/v1/payments/staff/suspense?limit=10", staffID)
	if status != http.StatusOK || got["notices"] == nil {
		t.Fatalf("the queue: %d %v", status, got)
	}
	status, got = h.get(t, "/v1/payments/staff/suspense?cursor=garbage", staffID)
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")
}

// TestReceiveC2bCallbacks: Daraja's C2B calls need no session or
// Idempotency-Key; a bad token or source is AUTH-4013; a malformed body
// is VAL-4000; nothing is recorded.
func TestReceiveC2bCallbacks(t *testing.T) {
	h := newHarness(t)
	h.seedPaybill(t, "active")
	var paybill uuid.UUID
	if err := h.super.QueryRow(context.Background(), `SELECT id FROM rail_accounts WHERE rail_code = 'mpesa_ke' LIMIT 1`).Scan(&paybill); err != nil {
		t.Fatal(err)
	}
	good := "/v1/payments/callbacks/daraja/" + paybill.String() + "/" + domain.CallbackToken(callbackSecret, paybill) + "/c2b/"
	bad := "/v1/payments/callbacks/daraja/" + paybill.String() + "/" + strings.Repeat("0", 64) + "/c2b/"
	safaricom := map[string]string{api.HeaderClientIP: "196.201.214.200", "Idempotency-Key": ""}
	for _, call := range []string{"validation", "confirmation"} {
		status, got := h.do(t, http.MethodPost, good+call, uuid.Nil, map[string]any{"TransID": ""}, safaricom)
		wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")
		status, got = h.do(t, http.MethodPost, bad+call, uuid.Nil, map[string]any{}, safaricom)
		wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4013")
		status, got = h.do(t, http.MethodPost, good+call, uuid.Nil, map[string]any{}, map[string]string{api.HeaderClientIP: "8.8.8.8", "Idempotency-Key": ""})
		wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4013")
	}
	var n int
	if err := h.super.QueryRow(context.Background(), `SELECT count(*) FROM collection_notices`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d notices recorded, %v", n, err)
	}
}

// TestStatementImport_Codes: an import over HTTP, once per day
// (VAL-4017); a file that isn't the export is VAL-4000; exceptions are
// listed and closed with step-up (task 4.6).
func TestStatementImport_Codes(t *testing.T) {
	h := newHarness(t)
	h.seedPaybill(t, "active")
	var paybill uuid.UUID
	if err := h.super.QueryRow(context.Background(), `SELECT id FROM rail_accounts WHERE rail_code = 'mpesa_ke' LIMIT 1`).Scan(&paybill); err != nil {
		t.Fatal(err)
	}
	staffID := h.staff.Add("ops@example.com")
	session := uuid.New()
	h.staff.StepUp(staffID, session)
	header := strings.Join(domain.StatementHeader, ",") + "\n"
	importDay := func(csv string) (int, map[string]any) {
		return h.do(t, http.MethodPost, "/v1/payments/staff/statement-imports", staffID,
			map[string]any{"rail_account_id": paybill.String(), "date": "2026-11-11", "csv": csv}, nil)
	}
	status, got := importDay("Receipt,Amount\n")
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")
	status, got = importDay(header)
	if status != http.StatusCreated || got["lines"] != float64(0) || got["exceptions_opened"] != float64(0) {
		t.Fatalf("an empty day: %d %v", status, got)
	}
	status, got = importDay(header)
	wantProblem(t, status, got, http.StatusConflict, "VAL-4017")

	status, got = h.get(t, "/v1/payments/staff/recon-exceptions?status=open", staffID)
	if status != http.StatusOK || got["exceptions"] == nil {
		t.Fatalf("the list: %d %v", status, got)
	}
	resolve := "/v1/payments/staff/recon-exceptions/" + uuid.NewString() + "/resolution"
	status, got = h.do(t, http.MethodPost, resolve, staffID, map[string]any{"status": "resolved", "resolution": "x"}, nil)
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4012")
	status, got = h.do(t, http.MethodPost, resolve, staffID, map[string]any{"status": "resolved", "resolution": "x"}, map[string]string{api.HeaderSessionID: session.String()})
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
}

// rawGet fetches path and returns the response and its body.
func (h harness) rawGet(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(h.srv.URL + path) //nolint:gosec,noctx // the test's own server
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// TestCheckout_PublicAPIAndPage (task 4.8): the checkout API needs no
// session; the page is HTML under a strict CSP, escapes what it shows,
// and carries no inline script.
func TestCheckout_PublicAPIAndPage(t *testing.T) {
	h := newHarness(t)
	h.seedPaybill(t, "active")
	user, tenant := uuid.New(), uuid.New()
	h.access.Grant(user, tenant, "KE", "KES", app.PermBillingRead, app.PermBillingManage)
	status, link := h.do(t, http.MethodPost, "/v1/payments/tenants/"+tenant.String()+"/checkout-links", user, map[string]any{"amount_minor": 500000}, nil)
	if status != http.StatusCreated || link["url"] != "https://pay.example.test/pay/"+link["token"].(string) {
		t.Fatalf("create: %d %v", status, link)
	}
	token := link["token"].(string)

	status, got := h.get(t, "/v1/payments/checkout/"+token, uuid.Nil)
	if status != http.StatusOK || got["status"] != "open" || got["amount_minor"] != float64(500000) || got["payee"] != "VASPRO" {
		t.Fatalf("public view: %d %v", status, got)
	}
	status, got = h.get(t, "/v1/payments/checkout/not-a-token", uuid.Nil)
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
	status, got = h.do(t, http.MethodPost, "/v1/payments/checkout/"+token+"/payments", uuid.Nil, map[string]any{"payer_phone": "0708374149"}, nil)
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")
	status, got = h.get(t, "/v1/payments/checkout/"+token+"/payments/"+uuid.NewString(), uuid.Nil)
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")

	t.Run("the page", func(t *testing.T) {
		resp, body := h.rawGet(t, "/pay/"+token)
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			t.Fatalf("page: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("headers: %v", resp.Header)
		}
		if !strings.Contains(body, "Pay 5000.00 KES") || !strings.Contains(body, `data-token="`+token+`"`) || !strings.Contains(body, `<form id="pay">`) {
			t.Fatalf("body: %s", body)
		}
		for _, chunk := range strings.Split(body, "<script")[1:] {
			if !strings.HasPrefix(chunk, ` src="/pay/static/checkout.js"></script>`) {
				t.Fatalf("an inline or foreign script: <script%s", chunk[:min(len(chunk), 80)])
			}
		}
	})
	t.Run("a link that isn't valid", func(t *testing.T) {
		resp, body := h.rawGet(t, "/pay/"+token[:len(token)-2]+"zz")
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "isn&#39;t valid") || strings.Contains(body, `<form`) {
			t.Fatalf("tampered: %d %s", resp.StatusCode, body)
		}
		resp, body = h.rawGet(t, `/pay/%3Cscript%3Ealert(1)%3C%2Fscript%3E`)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(body, "<script>alert") {
			t.Fatalf("markup in the token was rendered: %s", body)
		}
	})
	t.Run("the assets", func(t *testing.T) {
		resp, body := h.rawGet(t, "/pay/static/checkout.js")
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(body, "/v1/payments/checkout/") {
			t.Fatalf("js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		if resp, _ := h.rawGet(t, "/pay/static/checkout.css"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/css") {
			t.Fatalf("css: %d", resp.StatusCode)
		}
	})
}

// TestInvoiceCheckout_PublicAPIAndPage: Pay now's public API and page
// (task 9.7-2), with no session or user: the invoice and its rounded
// prompt, then a paid, void and expired link's own pages, and one that
// isn't valid.
func TestInvoiceCheckout_PublicAPIAndPage(t *testing.T) {
	h := newHarness(t)
	h.seedPaybill(t, "active")
	tenant := uuid.New()
	h.access.Grant(uuid.New(), tenant, "KE", "KES", app.PermBillingRead)
	token := strings.Repeat("Ab", 21) + "c"
	h.billing.Set(token, adapters.PayLink{State: "live", LinkID: uuid.New(), LinkCreatedAt: time.Now(), TenantID: tenant, InvoiceID: uuid.New(),
		Number: "VKE-INV-000042", Kind: "usage", Credits: "receivable", CountryCode: "KE", Currency: "KES", BillToName: "Example <Ltd>",
		SubtotalMinor: 30400, TaxMinor: 4864, TotalMinor: 35264, OutstandingMinor: 35264, IssuedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		Lines: []adapters.PayLinkLine{{Description: "SMS usage, November 2026", Quantity: "380", NetMinor: 30400, TaxMinor: 4864}}})

	status, got := h.get(t, "/v1/payments/invoice-checkout/"+token, uuid.Nil)
	if status != http.StatusOK || got["status"] != "open" || got["number"] != "VKE-INV-000042" || got["outstanding_minor"] != float64(35264) ||
		got["pay_minor"] != float64(35300) || got["payee"] != "VASPRO" || len(got["lines"].([]any)) != 1 {
		t.Fatalf("public view: %d %v", status, got)
	}
	status, got = h.get(t, "/v1/payments/invoice-checkout/"+strings.Repeat("Z", 43), uuid.Nil)
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
	status, got = h.do(t, http.MethodPost, "/v1/payments/invoice-checkout/"+token+"/payments", uuid.Nil, map[string]any{"payer_phone": "0708374149"}, nil)
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")
	status, got = h.get(t, "/v1/payments/invoice-checkout/"+token+"/payments/"+uuid.NewString(), uuid.Nil)
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")

	t.Run("the page", func(t *testing.T) {
		resp, body := h.rawGet(t, "/pay/i/"+token)
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") ||
			resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("page: %d %v", resp.StatusCode, resp.Header)
		}
		for _, want := range []string{"Invoice VKE-INV-000042", "SMS usage, November 2026", "352.64 KES", "Pay <strong>353.00 KES</strong>",
			"rounded up", `data-api="invoice"`, `<form id="pay">`, "Example &lt;Ltd&gt;"} {
			if !strings.Contains(body, want) {
				t.Fatalf("the page lacks %q: %s", want, body)
			}
		}
		for _, chunk := range strings.Split(body, "<script")[1:] {
			if !strings.HasPrefix(chunk, ` src="/pay/static/checkout.js"></script>`) {
				t.Fatalf("an inline or foreign script: <script%s", chunk[:min(len(chunk), 80)])
			}
		}
	})
	t.Run("paid, void and expired links show only that", func(t *testing.T) {
		for state, want := range map[string]string{"paid": "This invoice is paid.", "void": "This invoice was cancelled.", "expired": "This link has expired."} {
			h.billing.SetState(token, state)
			resp, body := h.rawGet(t, "/pay/i/"+token)
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, want) || strings.Contains(body, "VKE-INV-000042") || strings.Contains(body, "<form") {
				t.Fatalf("%s: %d %s", state, resp.StatusCode, body)
			}
		}
		h.billing.SetState(token, "paid")
		status, got := h.do(t, http.MethodPost, "/v1/payments/invoice-checkout/"+token+"/payments", uuid.Nil, map[string]any{"payer_phone": "+254708374149"}, nil)
		wantProblem(t, status, got, http.StatusConflict, "VAL-4014")
	})
	t.Run("a link that isn't valid", func(t *testing.T) {
		resp, body := h.rawGet(t, "/pay/i/"+strings.Repeat("Z", 43))
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "isn&#39;t valid") || strings.Contains(body, "<form") {
			t.Fatalf("unknown: %d %s", resp.StatusCode, body)
		}
		resp, body = h.rawGet(t, `/pay/i/%3Cscript%3Ealert(1)%3C%2Fscript%3E`)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(body, "<script>alert") {
			t.Fatalf("markup in the token was rendered: %s", body)
		}
	})
}

// fullLimiter has no room: every live API top-up is past the hour's
// limit, with 90 seconds to wait.
type fullLimiter struct{}

func (fullLimiter) Take(context.Context, uuid.UUID, int, time.Duration, time.Time) (string, time.Duration, error) {
	return "", 90 * time.Second, nil
}
func (fullLimiter) Give(context.Context, uuid.UUID, string) error { return nil }

// TestClientCallers: an API client's identity as the gateway forwards it
// (tasks 8.2c and 8.2c-2). A live client's top-up to a number not on the
// allowlist is VAL-4030, and past the hour's limit RATE-4290 with
// Retry-After; another account's client finds nothing (VAL-4003);
// headers missing the client's account or environment are AUTH-4010.
func TestClientCallers(t *testing.T) {
	h := newHarness(t)
	tenant := uuid.New()
	h.access.SetAccount(tenant, "KE", "KES")
	path := "/v1/payments/tenants/" + tenant.String() + "/topups"
	body := map[string]any{"amount_minor": 10000, "payer_phone": "+254700000001"}
	headers := func(tenant uuid.UUID, env string) map[string]string {
		return map[string]string{
			api.HeaderClientID: uuid.NewString(), api.HeaderTenantID: tenant.String(), api.HeaderEnvironment: env,
			"Idempotency-Key": uuid.NewString(),
		}
	}
	status, got := h.do(t, http.MethodPost, path, uuid.Nil, body, headers(tenant, "live"))
	wantProblem(t, status, got, http.StatusUnprocessableEntity, "VAL-4030")
	if _, err := h.super.Exec(context.Background(), `INSERT INTO payer_allowlist (id, tenant_id, phone_e164, created_by, created_at) VALUES ($1, $2, '+254700000001', $3, now())`,
		uuid.New(), tenant, uuid.New()); err != nil {
		t.Fatal(err)
	}
	status, got, hdr := h.doWithHeaders(t, http.MethodPost, path, body, headers(tenant, "live"))
	wantProblem(t, status, got, http.StatusTooManyRequests, "RATE-4290")
	if hdr.Get("Retry-After") != "90" {
		t.Fatalf("Retry-After %q, want 90", hdr.Get("Retry-After"))
	}
	status, got = h.do(t, http.MethodPost, path, uuid.Nil, body, headers(uuid.New(), "sandbox"))
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
	incomplete := headers(tenant, "sandbox")
	delete(incomplete, api.HeaderEnvironment)
	status, got = h.do(t, http.MethodPost, path, uuid.Nil, body, incomplete)
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4010")
	// A client on a dashboard-only operation finds nothing: it has no user.
	status, got = h.do(t, http.MethodGet, "/v1/payments/tenants/"+tenant.String()+"/topup-details", uuid.Nil, nil, headers(tenant, "sandbox"))
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
}

// TestPayerAllowlistAPI (task 8.2c-2): the allowlist over HTTP, with
// step-up, and its codes.
func TestPayerAllowlistAPI(t *testing.T) {
	h := newHarness(t)
	tenant, admin, session := uuid.New(), uuid.New(), uuid.New()
	h.access.Grant(admin, tenant, "KE", "KES", app.PermBillingRead, app.PermBillingManage)
	base := "/v1/payments/tenants/" + tenant.String() + "/payers"
	withSession := map[string]string{api.HeaderSessionID: session.String()}

	status, got := h.do(t, http.MethodPost, base, admin, map[string]any{"phone": "+254700000001"}, withSession)
	wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4012")
	h.staff.StepUp(admin, session)
	status, got = h.do(t, http.MethodPost, base, admin, map[string]any{"phone": "+254700000001"}, withSession)
	if status != http.StatusCreated || got["phone"] != "+254700000001" {
		t.Fatalf("add: %d %v", status, got)
	}
	id := got["id"].(string)
	if status, again := h.do(t, http.MethodPost, base, admin, map[string]any{"phone": "+254700000001"}, withSession); status != http.StatusOK || again["id"] != id {
		t.Fatalf("again: %d %v", status, again)
	}
	status, got = h.do(t, http.MethodPost, base, admin, map[string]any{"phone": "0700000002"}, withSession)
	wantProblem(t, status, got, http.StatusBadRequest, "VAL-4000")
	status, list := h.do(t, http.MethodGet, base, admin, nil, nil)
	if payers, _ := list["payers"].([]any); status != http.StatusOK || len(payers) != 1 {
		t.Fatalf("list: %d %v", status, list)
	}
	if status, _ := h.do(t, http.MethodDelete, base+"/"+id, admin, nil, withSession); status != http.StatusNoContent {
		t.Fatalf("remove: %d", status)
	}
	status, got = h.do(t, http.MethodDelete, base+"/"+id, admin, nil, withSession)
	wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
}

// doWithHeaders is do for a request with no user, also answering the
// response's headers.
func (h harness) doWithHeaders(t *testing.T, method, path string, body any, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: the test's own server
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	return resp.StatusCode, got, resp.Header
}

// TestCardsAPI: card payments over HTTP (task 9.7b-1): a top-up's
// redirect, the provider's notification through its route (bad path
// token and bad signature AUTH-4013), the return page, the saved card
// listed and removed with step-up, and Pay now by card.
func TestCardsAPI(t *testing.T) {
	h := newHarness(t)
	user, tenant := uuid.New(), uuid.New()
	h.access.Grant(user, tenant, "KE", "KES", app.PermBillingRead, app.PermBillingManage)
	base := "/v1/payments/tenants/" + tenant.String()

	session := uuid.New()
	withSession := map[string]string{api.HeaderSessionID: session.String()}
	status, body := h.do(t, http.MethodPost, base+"/card-topups", user, map[string]any{"amount_minor": 500000, "save_card": true}, withSession)
	wantProblem(t, status, body, http.StatusUnauthorized, "AUTH-4012")
	h.staff.StepUp(user, session)
	status, top := h.do(t, http.MethodPost, base+"/card-topups", user, map[string]any{"amount_minor": 500000, "save_card": true}, withSession)
	if status != http.StatusCreated || top["status"] != "pending" || top["fee_minor"] != float64(0) || top["provider"] != "paystack" ||
		!strings.HasPrefix(top["redirect_url"].(string), "https://") {
		t.Fatalf("card top-up: %d %v", status, top)
	}
	var providerRef string
	if err := h.super.QueryRow(context.Background(), `SELECT provider_reference FROM payment_intents WHERE id = $1`, top["payment_id"]).Scan(&providerRef); err != nil {
		t.Fatal(err)
	}
	h.card.Pay(providerRef)
	note := h.card.Webhook(providerRef)
	hdr, payload := note.Header, note.Body
	path := "/v1/payments/callbacks/cards/paystack/" + app.CardCallbackToken(callbackSecret, "paystack")
	send := func(path string, hdr http.Header, payload []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, bytes.NewReader(payload))
		for k, v := range hdr {
			req.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := send("/v1/payments/callbacks/cards/paystack/"+strings.Repeat("0", 64), hdr, payload); got != http.StatusUnauthorized {
		t.Fatalf("a wrong path token: %d", got)
	}
	bad := append([]byte(nil), payload...)
	bad[3] ^= 1
	if got := send(path, hdr, bad); got != http.StatusUnauthorized {
		t.Fatalf("a bad signature: %d", got)
	}
	if got := send(path, hdr, payload); got != http.StatusOK {
		t.Fatalf("the notification: %d", got)
	}
	// A provider that expects its own answer gets it (task 9.7b-2).
	h.card.WithAck(adapters.CardAck{ContentType: "application/xml", Body: []byte("<API3G><Response>OK</Response></API3G>")})
	defer h.card.WithAck(adapters.CardAck{})
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, bytes.NewReader(payload))
	for k, v := range hdr {
		req.Header[k] = v
	}
	ackResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	ackBody, _ := io.ReadAll(ackResp.Body)
	_ = ackResp.Body.Close()
	if ackResp.StatusCode != http.StatusOK || ackResp.Header.Get("Content-Type") != "application/xml" || string(ackBody) != "<API3G><Response>OK</Response></API3G>" {
		t.Fatalf("the provider's answer: %d %q %s", ackResp.StatusCode, ackResp.Header.Get("Content-Type"), ackBody)
	}
	resp, page := h.rawGet(t, "/pay/card/return/"+top["payment_id"].(string))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "Paid. Thank you.") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("the return page: %d %s", resp.StatusCode, page)
	}
	if resp, page := h.rawGet(t, "/pay/card/return/"+uuid.NewString()); resp.StatusCode != http.StatusNotFound || !strings.Contains(page, "isn't a payment we know") {
		t.Fatalf("an unknown payment's page: %d %s", resp.StatusCode, page)
	}

	status, cards := h.get(t, base+"/cards", user)
	items, _ := cards["items"].([]any)
	if status != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["last4"] != "4242" || items[0].(map[string]any)["token"] != nil {
		t.Fatalf("cards: %d %v", status, cards)
	}
	cardID := items[0].(map[string]any)["id"].(string)
	if status, _ := h.do(t, http.MethodDelete, base+"/cards/"+cardID, user, nil, withSession); status != http.StatusNoContent {
		t.Fatalf("remove: %d", status)
	}
	status, body = h.do(t, http.MethodDelete, base+"/cards/"+cardID, user, nil, withSession)
	wantProblem(t, status, body, http.StatusNotFound, "VAL-4003")

	token := strings.Repeat("Cd", 21) + "e"
	h.billing.Set(token, adapters.PayLink{State: "live", LinkID: uuid.New(), LinkCreatedAt: time.Now(), TenantID: tenant, InvoiceID: uuid.New(),
		Number: "VKE-INV-000042", Kind: "recurring", Credits: "receivable", CountryCode: "KE", Currency: "KES", BillToName: "Example Ltd",
		TotalMinor: 116000, OutstandingMinor: 116000, IssuedAt: time.Now()})
	status, pay := h.do(t, http.MethodPost, "/v1/payments/invoice-checkout/"+token+"/card-payments", uuid.Nil, nil, nil)
	if status != http.StatusCreated || pay["status"] != "pending" || pay["redirect_url"] == nil {
		t.Fatalf("Pay now by card: %d %v", status, pay)
	}
}
