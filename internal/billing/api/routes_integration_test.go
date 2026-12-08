//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/billingdeps"
	fakestore "github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/objectstore"
)

const specPath = "../../../docs/api/billing.yaml"

type harness struct {
	router   http.Handler
	super    *vasdb.Pool
	accounts *billingdeps.Accounts
	identity *billingdeps.Identity
	ledger   *billingdeps.Ledger
	docs     adapters.Documents
}

func newHarness(t *testing.T) harness {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/billing"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE billing_app LOGIN PASSWORD 'billing_app'; GRANT billing_service TO billing_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("billing_app", "billing_app")+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	accounts, identity, ledger := billingdeps.NewAccounts(), billingdeps.NewIdentity(), billingdeps.NewLedger()
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.DocumentsKMSKeyID: bytes.Repeat([]byte{5}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	docs := adapters.Documents{Store: fakestore.New(), Seal: vascrypto.NewEnvelope(kms), KeyID: app.DocumentsKMSKeyID}
	svc := app.New(app.Deps{Pool: pool, Clock: clock.NewFake(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)),
		Packs: map[string]*packs.Pack{"KE": ke}, Accounts: accounts, Identity: identity, Ledger: ledger,
		PayBaseURL: "https://pay.example.test", Documents: docs})
	return harness{router: api.Routes(api.NewHandlers(svc), slog.Default(), nil, idempotency.NewPostgresStore(pool)),
		super: super, accounts: accounts, identity: identity, ledger: ledger, docs: docs}
}

// account is a client with a billing profile.
func (h harness) account(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := h.super.Exec(context.Background(), `INSERT INTO billing_profiles (tenant_id, currency, country_code, timezone,
		billing_email, billing_name) VALUES ($1, 'KES', 'KE', 'Africa/Nairobi', 'billing@acme.example', 'Acme Ltd')`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// plan is an active plan version in force.
func (h harness) plan(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := h.super.Exec(context.Background(), `INSERT INTO plans (id, code, name, country_code, currency, interval, price_minor,
		prices_include_tax, effective_from, status, created_by, decided_by, decided_at)
		VALUES ($1, $2, 'Gold support', 'KE', 'KES', 'month', 500000, true, '2026-01-01', 'active', gen_random_uuid(), gen_random_uuid(), now())`,
		id, "gold-"+id.String()[:6]); err != nil {
		t.Fatal(err)
	}
	return id
}

type caller struct{ user, session uuid.UUID }

func newCaller() caller { return caller{uuid.New(), uuid.New()} }

func (h harness) staffMember() caller {
	c := newCaller()
	h.identity.AddStaff(c.user)
	h.identity.StepUp(c.user, c.session)
	return c
}

func (h harness) do(t *testing.T, method, path string, who *caller, body any, key string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != nil {
		req.Header.Set(api.HeaderUserID, who.user.String())
		req.Header.Set(api.HeaderSessionID, who.session.String())
	}
	if method != http.MethodGet {
		if key == "" {
			key = uuid.NewString()
		}
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func wantProblem(t *testing.T, status int, body map[string]any, wantStatus int, code string) {
	t.Helper()
	if status != wantStatus || body["code"] != code {
		t.Fatalf("got %d %v (%v), want %d %s", status, body["code"], body["detail"], wantStatus, code)
	}
}

var tenantBodies = map[string]any{
	"updateBillingProfile": map[string]any{"billing_day": 15},
	"createSubscription":   map[string]any{"kind": "recurring_topup", "amount_minor": 100000},
}

// TestTenantOperations_NeedBillingPermissions: every client operation in
// the spec refuses no user, a stranger and a member without billing; a
// reader reads and can't write. It fails if an operation has no case.
func TestTenantOperations_NeedBillingPermissions(t *testing.T) {
	h := newHarness(t)
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	tenant := h.account(t)
	stranger, member, reader := newCaller(), newCaller(), newCaller()
	h.accounts.AddMember(tenant, member.user, "account:read")
	h.accounts.AddMember(tenant, reader.user, app.PermBillingRead)
	writes := map[string]bool{"updateBillingProfile": true, "createSubscription": true, "cancelSubscription": true,
		"pauseSubscription": true, "resumeSubscription": true, "payInvoiceFromWallet": true, "createInvoicePayLink": true}
	// A read of one thing the account doesn't have passes the permission
	// check and finds nothing.
	readsOfOne := map[string]bool{"getInvoice": true, "getInvoicePdf": true, "getCreditNotePdf": true}
	var ops []string
	for path, item := range spec.Paths.Map() {
		if !strings.HasPrefix(path, "/v1/billing/tenants/") {
			continue
		}
		for method, op := range item.Operations() {
			ops = append(ops, op.OperationID)
			concrete := strings.NewReplacer("{tenantId}", tenant.String(), "{subscriptionId}", uuid.NewString(),
				"{invoiceId}", uuid.NewString(), "{creditNoteId}", uuid.NewString()).Replace(path)
			body := tenantBodies[op.OperationID]
			t.Run(op.OperationID, func(t *testing.T) {
				status, got := h.do(t, method, concrete, nil, body, "")
				wantProblem(t, status, got, http.StatusUnauthorized, "AUTH-4010")
				status, got = h.do(t, method, concrete, &stranger, body, "")
				wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
				status, got = h.do(t, method, concrete, &member, body, "")
				wantProblem(t, status, got, http.StatusForbidden, "AUTH-4024")
				status, got = h.do(t, method, concrete, &reader, body, "")
				if writes[op.OperationID] {
					wantProblem(t, status, got, http.StatusForbidden, "AUTH-4024")
				} else if readsOfOne[op.OperationID] {
					wantProblem(t, status, got, http.StatusNotFound, "VAL-4003")
				} else if status != http.StatusOK {
					t.Fatalf("billing:read on a read: %d %v", status, got)
				}
			})
		}
	}
	sort.Strings(ops)
	want := []string{"cancelSubscription", "createInvoicePayLink", "createSubscription", "getBillingProfile", "getCreditNotePdf", "getInvoice",
		"getInvoicePdf", "listAssets",
		"listCreditNotes", "listInvoices", "listPlans", "listSubscriptions", "pauseSubscription", "payInvoiceFromWallet", "resumeSubscription",
		"updateBillingProfile"}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Fatalf("tenant operations in the spec %v, cases written for %v: add the new one's case", ops, want)
	}
}

// TestStaffOperations_RefuseEveryoneElse: every staff operation is 401
// with no user and AUTH-4025 for a stepped-up non-staff user.
func TestStaffOperations_RefuseEveryoneElse(t *testing.T) {
	h := newHarness(t)
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string]any{
		"createPlan": map[string]any{"code": "gold", "name": "Gold", "country_code": "KE", "interval": "month", "price_minor": 1,
			"prices_include_tax": true, "effective_from": "2027-01-01T00:00:00Z"},
		"endPlan": map[string]any{"effective_to": "2027-06-01T00:00:00Z"},
		"createStaffAsset": map[string]any{"tenant_id": uuid.NewString(), "kind": "sender_id", "label": "ACME", "revenue_code": "sender_id",
			"fee_minor": 50000, "prices_include_tax": true, "interval": "month", "billing_starts_on": "2026-12-01"},
		"releaseStaffAsset": map[string]any{"released_on": "2026-12-20"},
		"voidInvoice":       map[string]any{"reason": "Raised in error"},
		"confirmSuspension": map[string]any{"reason": "Unpaid"},
		"createCreditNote": map[string]any{"invoice_id": uuid.NewString(), "reason": "Billed twice",
			"lines": []map[string]any{{"line_no": 1, "net_minor": 100}}},
		"rejectCreditNote":  map[string]any{"reason": "No evidence"},
		"dismissSuspension": map[string]any{"reason": "Paying this week"},
	}
	var ops []string
	for path, item := range spec.Paths.Map() {
		if !strings.HasPrefix(path, "/v1/billing/staff/") {
			continue
		}
		for method, op := range item.Operations() {
			ops = append(ops, op.OperationID)
			concrete := strings.NewReplacer("{planId}", uuid.NewString(), "{assetId}", uuid.NewString(), "{invoiceId}", uuid.NewString(),
				"{creditNoteId}", uuid.NewString(), "{documentType}", "invoice", "{documentId}", uuid.NewString()).Replace(path)
			if op.OperationID == "listStaffCreditNotes" {
				concrete += "?status=pending_approval"
			}
			t.Run(op.OperationID, func(t *testing.T) {
				status, body := h.do(t, method, concrete, nil, bodies[op.OperationID], "")
				wantProblem(t, status, body, http.StatusUnauthorized, "AUTH-4010")
				outsider := newCaller()
				h.identity.StepUp(outsider.user, outsider.session)
				status, body = h.do(t, method, concrete, &outsider, bodies[op.OperationID], "")
				wantProblem(t, status, body, http.StatusForbidden, "AUTH-4025")
			})
		}
	}
	sort.Strings(ops)
	want := []string{"approveCreditNote", "approvePlan", "confirmSuspension", "createCreditNote", "createPlan", "createStaffAsset",
		"dismissSuspension", "endPlan", "listEtimsFailures", "listStaffCreditNotes", "listStaffPlans", "listSuspensionQueue", "rejectCreditNote",
		"rejectPlan", "releaseStaffAsset", "resubmitEtims", "voidInvoice"}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Fatalf("staff operations in the spec %v, cases written for %v: add the new one's case", ops, want)
	}
}

// TestBillingAPI: the flows over HTTP with their codes.
func TestBillingAPI(t *testing.T) {
	h := newHarness(t)
	tenant := h.account(t)
	finance := newCaller()
	h.accounts.AddMember(tenant, finance.user, app.PermBillingRead, app.PermBillingManage)
	base := "/v1/billing/tenants/" + tenant.String()

	status, p := h.do(t, http.MethodGet, base+"/profile", &finance, nil, "")
	if status != http.StatusOK || p["billing_email"] != "billing@acme.example" || p["tax_pin"] != nil || p["billing_day"] != float64(1) {
		t.Fatalf("the profile: %d %v", status, p)
	}
	status, p = h.do(t, http.MethodPatch, base+"/profile", &finance, map[string]any{"billing_day": 15, "tax_pin": "P051234567X"}, "")
	if status != http.StatusOK || p["billing_day"] != float64(15) || p["tax_pin"] != "P051234567X" {
		t.Fatalf("changed: %d %v", status, p)
	}
	status, p = h.do(t, http.MethodPatch, base+"/profile", &finance, map[string]any{"billing_email": "finance@acme.example"}, "")
	wantProblem(t, status, p, http.StatusUnauthorized, "AUTH-4012")
	h.identity.StepUp(finance.user, finance.session)
	status, p = h.do(t, http.MethodPatch, base+"/profile", &finance, map[string]any{"billing_email": "finance@acme.example", "auto_pay": true}, "")
	if status != http.StatusOK || p["billing_email"] != "finance@acme.example" || p["auto_pay"] != true {
		t.Fatalf("with step-up: %d %v", status, p)
	}
	status, p = h.do(t, http.MethodPatch, base+"/profile", &finance, map[string]any{"auto_pay_sources": []string{"main_wallet", "card"}}, "")
	wantProblem(t, status, p, http.StatusBadRequest, "VAL-4000")

	plan := h.plan(t)
	status, plans := h.do(t, http.MethodGet, base+"/plans", &finance, nil, "")
	if status != http.StatusOK || len(plans["items"].([]any)) != 1 {
		t.Fatalf("plans: %d %v", status, plans)
	}
	key := uuid.NewString()
	status, sub := h.do(t, http.MethodPost, base+"/subscriptions", &finance, map[string]any{"kind": "plan", "plan_id": plan.String()}, key)
	if status != http.StatusCreated || sub["plan_name"] != "Gold support" || sub["next_bill_on"] != "2026-12-10" || sub["amount_minor"] != nil {
		t.Fatalf("subscribed: %d %v", status, sub)
	}
	status, again := h.do(t, http.MethodPost, base+"/subscriptions", &finance, map[string]any{"kind": "plan", "plan_id": plan.String()}, key)
	if status != http.StatusCreated || again["id"] != sub["id"] {
		t.Fatalf("the same key again: %d %v", status, again)
	}
	status, top := h.do(t, http.MethodPost, base+"/subscriptions", &finance, map[string]any{"kind": "recurring_topup", "amount_minor": 15000001}, "")
	wantProblem(t, status, top, http.StatusUnprocessableEntity, "PAY-6509")
	status, top = h.do(t, http.MethodPost, base+"/subscriptions", &finance, map[string]any{"kind": "recurring_topup", "amount_minor": 100000}, "")
	if status != http.StatusCreated || top["amount_minor"] != float64(100000) || top["next_bill_on"] != "2026-12-15" {
		t.Fatalf("a top-up (billing day 15 now): %d %v", status, top)
	}
	subPath := base + "/subscriptions/" + sub["id"].(string)
	status, body := h.do(t, http.MethodPost, subPath+"/pause", &finance, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4032")
	status, body = h.do(t, http.MethodPost, subPath+"/cancellation", &finance, nil, "")
	if status != http.StatusOK || body["status"] != "cancelled" {
		t.Fatalf("cancelled: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, subPath+"/cancellation", &finance, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4032")
	status, body = h.do(t, http.MethodPost, base+"/subscriptions/nope/cancellation", &finance, nil, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	status, list := h.do(t, http.MethodGet, base+"/subscriptions", &finance, nil, "")
	if status != http.StatusOK || len(list["items"].([]any)) != 2 {
		t.Fatalf("listed: %d %v", status, list)
	}

	// Plans: maker-checker over HTTP.
	maker, checker := h.staffMember(), h.staffMember()
	newPlan := map[string]any{"code": "silver", "name": "Silver", "country_code": "KE", "interval": "month", "price_minor": 100000,
		"prices_include_tax": true, "effective_from": "2026-01-01T00:00:00Z"}
	status, created := h.do(t, http.MethodPost, "/v1/billing/staff/plans", &maker, newPlan, "")
	if status != http.StatusCreated || created["status"] != "pending" {
		t.Fatalf("created: %d %v", status, created)
	}
	planPath := "/v1/billing/staff/plans/" + created["id"].(string)
	status, body = h.do(t, http.MethodPost, planPath+"/approval", &maker, nil, "")
	wantProblem(t, status, body, http.StatusForbidden, "VAL-4013")
	status, body = h.do(t, http.MethodPost, planPath+"/approval", &checker, nil, "")
	if status != http.StatusOK || body["status"] != "active" || body["decided_by"] != checker.user.String() {
		t.Fatalf("approved: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, planPath+"/rejection", &checker, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4014")
	overlap := map[string]any{"code": "silver", "name": "Silver", "country_code": "KE", "interval": "month", "price_minor": 200000,
		"prices_include_tax": true, "effective_from": "2027-01-01T00:00:00Z"}
	_, second := h.do(t, http.MethodPost, "/v1/billing/staff/plans", &maker, overlap, "")
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/plans/"+second["id"].(string)+"/approval", &checker, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4012")
	tokens := map[string]any{"code": "bundle", "name": "Bundle", "country_code": "KE", "interval": "month", "price_minor": 1,
		"prices_include_tax": true, "effective_from": "2027-01-01T00:00:00Z", "includes": map[string]any{"sms_tokens": 5000}}
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/plans", &maker, tokens, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	status, list = h.do(t, http.MethodGet, "/v1/billing/staff/plans?status=pending", &checker, nil, "")
	if status != http.StatusOK || len(list["items"].([]any)) != 1 {
		t.Fatalf("pending versions: %d %v", status, list)
	}

	// Assets by hand, then the client's register.
	asset := map[string]any{"tenant_id": tenant.String(), "kind": "sender_id", "label": "ACME", "revenue_code": "sender_id",
		"fee_minor": 50000, "prices_include_tax": true, "interval": "month", "billing_starts_on": "2026-12-01"}
	status, added := h.do(t, http.MethodPost, "/v1/billing/staff/assets", &maker, asset, "")
	if status != http.StatusCreated || added["source_type"] != "staff" || added["currency"] != "KES" || added["next_bill_on"] != "2026-12-01" {
		t.Fatalf("added: %d %v", status, added)
	}
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/assets", &maker, func() map[string]any {
		a := map[string]any{}
		for k, v := range asset {
			a[k] = v
		}
		a["revenue_code"] = "ussd"
		return a
	}(), "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	assetPath := "/v1/billing/staff/assets/" + added["id"].(string) + "/release"
	status, body = h.do(t, http.MethodPost, assetPath, &maker, map[string]any{"released_on": "2026-11-30"}, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	status, body = h.do(t, http.MethodPost, assetPath, &maker, map[string]any{"released_on": "2026-12-20"}, "")
	if status != http.StatusOK || body["status"] != "released" || body["released_on"] != "2026-12-20" {
		t.Fatalf("released: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/assets/"+uuid.NewString()+"/release", &maker, map[string]any{"released_on": "2026-12-20"}, "")
	wantProblem(t, status, body, http.StatusNotFound, "VAL-4003")
	status, list = h.do(t, http.MethodGet, base+"/assets", &finance, nil, "")
	if status != http.StatusOK || len(list["items"].([]any)) != 1 {
		t.Fatalf("assets: %d %v", status, list)
	}
	// Voiding an invoice (task 9.6): a reason, then VAL-4014 once void
	// and for one partly paid; an unknown invoice VAL-4003.
	voidable, paid := uuid.New(), uuid.New()
	for i, inv := range []struct {
		id     uuid.UUID
		status string
		paid   int64
	}{{voidable, "issued", 0}, {paid, "partially_paid", 50}} {
		if _, err := h.super.Exec(context.Background(), `INSERT INTO invoices (id, tenant_id, number, kind, status, source_key,
			country_code, currency, bill_to, issued_at, etims_status, subtotal_minor, total_minor, paid_minor)
			VALUES ($1, $2, $3, 'recurring', $4, $5, 'KE', 'KES', '{}', now(), 'pending', 100, 100, $6)`,
			inv.id, tenant, "VKE-INV-00009"+string(rune('0'+i)), inv.status, "recurring:x"+string(rune('0'+i)), inv.paid); err != nil {
			t.Fatal(err)
		}
	}
	voidPath := func(id uuid.UUID) string { return "/v1/billing/staff/invoices/" + id.String() + "/void" }
	status, body = h.do(t, http.MethodPost, voidPath(voidable), &maker, map[string]any{"reason": ""}, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	status, body = h.do(t, http.MethodPost, voidPath(voidable), &maker, map[string]any{"reason": "Raised in error"}, "")
	if status != http.StatusOK || body["status"] != "void" || body["number"] != "VKE-INV-000090" || body["voided_by"] != maker.user.String() {
		t.Fatalf("voided: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, voidPath(voidable), &maker, map[string]any{"reason": "Again"}, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4014")
	status, body = h.do(t, http.MethodPost, voidPath(paid), &maker, map[string]any{"reason": "Raised in error"}, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4014")
	status, body = h.do(t, http.MethodPost, voidPath(uuid.New()), &maker, map[string]any{"reason": "Raised in error"}, "")
	wantProblem(t, status, body, http.StatusNotFound, "VAL-4003")

	// Dunning's queue (task 9.8): an asset queued for the partly paid
	// invoice, listed, suspended, then VAL-4033 for either decision.
	asset["label"] = "ACME2"
	_, queued := h.do(t, http.MethodPost, "/v1/billing/staff/assets", &maker, asset, "")
	if _, err := h.super.Exec(context.Background(), `UPDATE billable_assets SET suspension_due_at = now(), suspension_invoice_id = $2 WHERE id = $1`,
		queued["id"], paid); err != nil {
		t.Fatal(err)
	}
	status, list = h.do(t, http.MethodGet, "/v1/billing/staff/suspension-queue?limit=10", &maker, nil, "")
	items, _ := list["items"].([]any)
	if status != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["invoice_number"] != "VKE-INV-000091" ||
		items[0].(map[string]any)["owed_minor"] != float64(50) {
		t.Fatalf("queue: %d %v", status, list)
	}
	suspendPath := "/v1/billing/staff/assets/" + queued["id"].(string) + "/suspension"
	status, body = h.do(t, http.MethodPost, suspendPath, &maker, map[string]any{"reason": " "}, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	status, body = h.do(t, http.MethodPost, suspendPath, &maker, map[string]any{"reason": "Unpaid"}, "")
	if status != http.StatusOK || body["status"] != "suspended" {
		t.Fatalf("suspended: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, suspendPath, &maker, map[string]any{"reason": "Again"}, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4033")
	status, body = h.do(t, http.MethodPost, suspendPath+"-dismissal", &maker, map[string]any{"reason": "Paying"}, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4033")
	status, body = h.do(t, http.MethodGet, "/v1/billing/staff/suspension-queue?cursor=nonsense", &maker, nil, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
}

// TestInvoicesAPI: the client's invoices over HTTP (task 9.7): a page and
// its cursor, one invoice in full, paying from the wallet with its codes.
func TestInvoicesAPI(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := h.account(t)
	finance := newCaller()
	h.accounts.AddMember(tenant, finance.user, app.PermBillingRead, app.PermBillingManage)
	base := "/v1/billing/tenants/" + tenant.String() + "/invoices"
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	for i, id := range ids {
		if _, err := h.super.Exec(ctx, `INSERT INTO invoices (id, tenant_id, number, kind, status, source_key, country_code, currency,
			bill_to, issued_at, etims_status, subtotal_minor, tax_minor, total_minor, ledger_transaction_id)
			VALUES ($1, $2, $3, 'recurring', 'issued', $4, 'KE', 'KES', '{}', now() - make_interval(days => $5), 'pending', 100000, 16000, 116000,
			gen_random_uuid())`, id, tenant, fmt.Sprintf("VKE-INV-00007%d", i), fmt.Sprintf("recurring:x%d", i), 2-i); err != nil {
			t.Fatal(err)
		}
	}
	status, page := h.do(t, http.MethodGet, base+"?limit=1", &finance, nil, "")
	items, _ := page["items"].([]any)
	if status != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["number"] != "VKE-INV-000071" || page["next_cursor"] == nil {
		t.Fatalf("first page: %d %v", status, page)
	}
	status, page = h.do(t, http.MethodGet, base+"?limit=1&cursor="+page["next_cursor"].(string), &finance, nil, "")
	items, _ = page["items"].([]any)
	if status != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["number"] != "VKE-INV-000070" {
		t.Fatalf("second page: %d %v", status, page)
	}
	status, body := h.do(t, http.MethodGet, base+"?cursor=nonsense", &finance, nil, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
	status, body = h.do(t, http.MethodGet, base+"/"+ids[0].String(), &finance, nil, "")
	if status != http.StatusOK || body["outstanding_minor"] != float64(116000) || body["lines"] == nil || body["payments"] == nil {
		t.Fatalf("one invoice: %d %v", status, body)
	}
	// A Pay now link, shown once: a replay with the same key answers it null.
	links := base + "/" + ids[1].String() + "/pay-links"
	status, body = h.do(t, http.MethodPost, links, &finance, nil, "link-key")
	url, _ := body["url"].(string)
	if status != http.StatusCreated || !strings.HasPrefix(url, "https://pay.example.test/pay/i/") || body["expires_at"] == nil {
		t.Fatalf("link: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, links, &finance, nil, "link-key")
	if status != http.StatusCreated || body["url"] != nil {
		t.Fatalf("replayed link: %d %v", status, body)
	}
	var stored int
	if err := h.super.QueryRow(ctx, `SELECT count(*) FROM idempotency_keys WHERE position($1 IN response::text) > 0`,
		url[strings.LastIndex(url, "/")+1:]).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("a stored response holds the token (%d, %v)", stored, err)
	}
	pay := base + "/" + ids[0].String() + "/wallet-payment"
	status, body = h.do(t, http.MethodPost, pay, &finance, nil, "")
	wantProblem(t, status, body, http.StatusPaymentRequired, "BAL-4001")
	h.ledger.SetMainWallet(tenant, 200000)
	status, body = h.do(t, http.MethodPost, pay, &finance, nil, "")
	payments, _ := body["payments"].([]any)
	if status != http.StatusOK || body["status"] != "paid" || body["outstanding_minor"] != float64(0) || len(payments) != 1 {
		t.Fatalf("paid: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, pay, &finance, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4014")
}

// TestCreditNotesAPI: credit notes over HTTP (task 9.9): raised by line,
// approved by another staff member, then on the client's invoice and
// list; the codes.
func TestCreditNotesAPI(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := h.account(t)
	reader := newCaller()
	h.accounts.AddMember(tenant, reader.user, app.PermBillingRead)
	inv := uuid.New()
	for _, sql := range []string{
		`INSERT INTO number_series (country_code, doc_type, prefix, next_value) VALUES ('KE', 'credit_note', 'VKE-CN-', 1) ON CONFLICT DO NOTHING`,
		`INSERT INTO invoices (id, tenant_id, kind, status, source_key, country_code, currency, bill_to, subtotal_minor, tax_minor, total_minor)
			VALUES ('` + inv.String() + `', '` + tenant.String() + `', 'one_off', 'draft', 'one_off:x', 'KE', 'KES', '{}', 300000, 48000, 348000)`,
		`INSERT INTO invoice_lines (id, invoice_id, tenant_id, line_no, item_type, description, unit_price_minor, net_minor, tax_code, tax_rate,
			tax_minor, revenue_code) VALUES (gen_random_uuid(), '` + inv.String() + `', '` + tenant.String() + `', 1, 'one_off', 'Setup', 300000,
			300000, 'VAT', 0.16, 48000, 'ussd')`,
		`UPDATE invoices SET status = 'issued', number = 'VKE-INV-000555', issued_at = now(), etims_status = 'pending' WHERE id = '` + inv.String() + `'`,
	} {
		if _, err := h.super.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	maker, checker := h.staffMember(), h.staffMember()
	raise := func(net int64) (int, map[string]any) {
		return h.do(t, http.MethodPost, "/v1/billing/staff/credit-notes", &maker, map[string]any{"invoice_id": inv.String(), "reason": "Billed twice",
			"lines": []map[string]any{{"line_no": 1, "net_minor": net}}}, "")
	}
	status, body := raise(300001)
	wantProblem(t, status, body, http.StatusConflict, "VAL-4034")
	status, note := raise(10000)
	if status != http.StatusCreated || note["status"] != "pending_approval" || note["tax_minor"] != float64(1600) || note["number"] != nil {
		t.Fatalf("raised: %d %v", status, note)
	}
	approval := "/v1/billing/staff/credit-notes/" + note["id"].(string) + "/approval"
	status, body = h.do(t, http.MethodPost, approval, &maker, nil, "")
	wantProblem(t, status, body, http.StatusForbidden, "VAL-4013")
	status, body = h.do(t, http.MethodPost, approval, &checker, nil, "")
	if status != http.StatusOK || body["number"] != "VKE-CN-000001" || body["receivable_minor"] != float64(11600) {
		t.Fatalf("approved: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, approval, &checker, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4014")
	status, big := raise(290000)
	if status != http.StatusCreated {
		t.Fatalf("the rest: %d %v", status, big)
	}
	// 336,400 ≥ KES 2,000: a plain checker is AUTH-4026.
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/credit-notes/"+big["id"].(string)+"/approval", &checker, nil, "")
	wantProblem(t, status, body, http.StatusForbidden, "AUTH-4026")
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/credit-notes/"+big["id"].(string)+"/rejection", &checker, map[string]any{"reason": "Too much"}, "")
	if status != http.StatusOK || body["status"] != "rejected" || body["rejection_reason"] != "Too much" {
		t.Fatalf("rejected: %d %v", status, body)
	}
	status, page := h.do(t, http.MethodGet, "/v1/billing/staff/credit-notes?status=issued", &checker, nil, "")
	if items, _ := page["items"].([]any); status != http.StatusOK || len(items) != 1 {
		t.Fatalf("staff's issued: %d %v", status, page)
	}
	// A pending note isn't the client's to see.
	if status, pending := raise(1000); status != http.StatusCreated {
		t.Fatalf("pending: %d %v", status, pending)
	}
	status, page = h.do(t, http.MethodGet, "/v1/billing/tenants/"+tenant.String()+"/credit-notes", &reader, nil, "")
	if items, _ := page["items"].([]any); status != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["invoice_number"] != "VKE-INV-000555" {
		t.Fatalf("the client's: %d %v", status, page)
	}
	status, body = h.do(t, http.MethodGet, "/v1/billing/tenants/"+tenant.String()+"/invoices/"+inv.String(), &reader, nil, "")
	notes, _ := body["credit_notes"].([]any)
	lines, _ := body["lines"].([]any)
	if status != http.StatusOK || len(notes) != 1 || body["credited_minor"] != float64(11600) || lines[0].(map[string]any)["line_no"] != float64(1) {
		t.Fatalf("the invoice: %d %v", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/credit-notes/"+uuid.NewString()+"/approval", &checker, nil, "")
	wantProblem(t, status, body, http.StatusNotFound, "VAL-4003")
}

// TestEtimsAPI: staff's eTIMS failures and a resubmission over HTTP
// (task 9.10a): the list, 204, VAL-4014 again, VAL-4003, VAL-4000.
func TestEtimsAPI(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := h.account(t)
	inv := uuid.New()
	if _, err := h.super.Exec(ctx, `INSERT INTO invoices (id, tenant_id, number, kind, status, source_key, country_code, currency, bill_to,
		issued_at, etims_status, subtotal_minor, total_minor) VALUES ($1, $2, 'VKE-INV-000777', 'one_off', 'issued', 'one_off:e', 'KE', 'KES', '{}',
		now(), 'failed', 100, 100)`, inv, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := h.super.Exec(ctx, `INSERT INTO etims_submissions (id, tenant_id, document_type, document_id, attempt, request, response, outcome)
		VALUES (gen_random_uuid(), $1, 'invoice', $2, 1, '{}', '{"resultCd":"910","resultMsg":"Request parameter error"}', 'rejected')`, tenant, inv); err != nil {
		t.Fatal(err)
	}
	staff := h.staffMember()
	status, list := h.do(t, http.MethodGet, "/v1/billing/staff/etims-failures", &staff, nil, "")
	items, _ := list["items"].([]any)
	if status != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["number"] != "VKE-INV-000777" ||
		items[0].(map[string]any)["last_response"].(map[string]any)["resultCd"] != "910" {
		t.Fatalf("failures: %d %v", status, list)
	}
	path := "/v1/billing/staff/etims/invoice/" + inv.String() + "/resubmission"
	if status, body := h.do(t, http.MethodPost, path, &staff, nil, ""); status != http.StatusNoContent {
		t.Fatalf("resubmitted: %d %v", status, body)
	}
	status, body := h.do(t, http.MethodPost, path, &staff, nil, "")
	wantProblem(t, status, body, http.StatusConflict, "VAL-4014")
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/etims/credit_note/"+uuid.NewString()+"/resubmission", &staff, nil, "")
	wantProblem(t, status, body, http.StatusNotFound, "VAL-4003")
	status, body = h.do(t, http.MethodPost, "/v1/billing/staff/etims/invoice/nope/resubmission", &staff, nil, "")
	wantProblem(t, status, body, http.StatusBadRequest, "VAL-4000")
}

// TestDocumentPDFsAPI: a delivered invoice's PDF comes back as it was
// emailed (task 9.10b); one not yet delivered, another account's and a
// credit note that doesn't exist are not found.
func TestDocumentPDFsAPI(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, other := h.account(t), h.account(t)
	reader := newCaller()
	h.accounts.AddMember(tenant, reader.user, app.PermBillingRead)
	delivered, pending := uuid.New(), uuid.New()
	key := "invoices/" + tenant.String() + "/" + delivered.String() + ".pdf"
	pdf := []byte("%PDF-1.7 the invoice")
	if err := h.docs.Put(ctx, key, pdf); err != nil {
		t.Fatal(err)
	}
	for i, id := range []uuid.UUID{delivered, pending} {
		if _, err := h.super.Exec(ctx, `INSERT INTO invoices (id, tenant_id, number, kind, status, source_key, country_code, currency,
			bill_to, issued_at, etims_status, subtotal_minor, tax_minor, total_minor, ledger_transaction_id)
			VALUES ($1, $2, $3, 'recurring', 'issued', $4, 'KE', 'KES', '{}', now(), 'not_required', 100000, 16000, 116000, gen_random_uuid())`,
			id, tenant, fmt.Sprintf("VKE-INV-00008%d", i), fmt.Sprintf("recurring:p%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.super.Exec(ctx, `UPDATE invoices SET delivered_at = now(), due_at = now() + interval '7 days', pdf_object_key = $2
		WHERE id = $1`, delivered, key); err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(api.HeaderUserID, reader.user.String())
		req.Header.Set(api.HeaderSessionID, reader.session.String())
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}
	rec := get("/v1/billing/tenants/" + tenant.String() + "/invoices/" + delivered.String() + "/pdf")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/pdf" || !bytes.Equal(rec.Body.Bytes(), pdf) {
		t.Fatalf("the PDF: %d %s %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	for name, path := range map[string]string{
		"not delivered":   "/v1/billing/tenants/" + tenant.String() + "/invoices/" + pending.String() + "/pdf",
		"another account": "/v1/billing/tenants/" + other.String() + "/invoices/" + delivered.String() + "/pdf",
		"no credit note":  "/v1/billing/tenants/" + tenant.String() + "/credit-notes/" + uuid.NewString() + "/pdf",
	} {
		rec := get(path)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusNotFound || body["code"] != "VAL-4003" {
			t.Errorf("%s: %d %v", name, rec.Code, body)
		}
	}
}
