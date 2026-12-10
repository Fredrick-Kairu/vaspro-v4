//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/applicationsdeps"
)

const specPath = "../../../docs/api/applications.yaml"

type env struct {
	h        http.Handler
	tenant   uuid.UUID
	noPerms  uuid.UUID // a member with no applications permission
	accounts *applicationsdeps.Accounts
	identity *applicationsdeps.Identity
}

func newEnv(t *testing.T) env {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/applications"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE applications_app LOGIN PASSWORD 'applications_app'; GRANT applications_service TO applications_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("applications_app", "applications_app")+"&search_path=applications,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	e := env{tenant: uuid.New(), noPerms: uuid.New(), accounts: applicationsdeps.NewAccounts(), identity: applicationsdeps.NewIdentity()}
	e.accounts.SetTenant(e.tenant, adapters.Tenant{CountryCode: "KE", Currency: "KES", Status: "active", Tier: "business"})
	e.accounts.AddMember(e.tenant, e.noPerms)
	a := app.New(app.Deps{Pool: pool, Clock: clock.NewFake(time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)),
		Packs: map[string]*packs.Pack{"KE": ke}, Accounts: e.accounts, Identity: e.identity})
	e.h = api.Routes(api.NewHandlers(a), nil, nil, idempotency.NewPostgresStore(pool))
	return e
}

type who map[string]string

func user(id uuid.UUID) who {
	return who{api.HeaderUserID: id.String(), api.HeaderSessionID: uuid.NewString()}
}

func client(id, tenant uuid.UUID, env string) who {
	return who{api.HeaderClientID: id.String(), api.HeaderTenantID: tenant.String(), api.HeaderEnvironment: env}
}

func (e env) do(t *testing.T, method, path string, w who, key string, body any) (int, map[string]any) {
	t.Helper()
	var b []byte
	contentType := "application/json"
	if s, ok := body.(string); ok { // a CSV, sent as is
		b, contentType = []byte(s), "text/csv"
	} else if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", contentType)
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
	"createApplication":        map[string]any{"kind": "sender_id", "networks": []string{"SAFARICOM"}, "name": "ACME", "purpose": "Alerts"},
	"updateApplication":        map[string]any{"purpose": "Alerts and receipts"},
	"withdrawApplication":      map[string]any{},
	"chooseApplicationOption":  map[string]any{"option_id": uuid.NewString()},
	"assignApplicationTicket":  map[string]any{"assignee_id": nil},
	"addApplicationTicketNote": map[string]any{"body": "x"},
	"offerApplicationOptions": map[string]any{"options": []any{map[string]any{"code": "29001", "setup_fee_minor": 500000,
		"recurring_fee_minor": 0, "interval": "month", "prices_include_tax": true}}},
	"startApplicationApplying": map[string]any{"code": "ACME", "setup_fee_minor": 0, "recurring_fee_minor": 0,
		"interval": "month", "prices_include_tax": true},
	"setApplicationMnoReference": map[string]any{"mno_reference": "SAF-1"},
	"rejectApplicationNetwork":   map[string]any{"reason": "x"},
	// task 10.7a
	"suspendApplicationNetwork":    map[string]any{"reason": "x"},
	"expireApplicationNetwork":     map[string]any{"reason": "x"},
	"setApplicationOperatorExpiry": map[string]any{"expires_on": "2027-12-11"},
	"bulkUpdateApplicationNetworks": map[string]any{"action": "approve", "items": []any{map[string]any{
		"application_id": "app_" + uuid.NewString(), "network": "SAFARICOM"}}},
	// task 10.7b
	"setApplicationChecklistLine": map[string]any{"verified": true},
	"createOperatorBatch":         map[string]any{"network": "SAFARICOM", "kind": "sender_id"},
	"applyOperatorBatchResults":   "reference,network,result,operator_reference,reason\nAPP-000001,SAFARICOM,approved,,\n",
}

var reads = map[string]bool{"getApplicationForm": true, "listApplications": true, "getApplication": true}

// TestOperations_WhoMayCall: every operation in the spec, called by
// nobody, a stranger, another account's client, the account's client of
// no known environment and a read-only member. It fails if an operation
// has no case.
func TestOperations_WhoMayCall(t *testing.T) {
	e := newEnv(t)
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	reader := uuid.New()
	e.accounts.AddMember(e.tenant, reader, app.PermRead)
	known := map[string]bool{"getApplicationForm": true, "createApplication": true, "listApplications": true,
		"getApplication": true, "updateApplication": true, "submitApplication": true, "withdrawApplication": true,
		"chooseApplicationOption": true, "requestMoreApplicationOptions": true}
	for path, item := range spec.Paths.Map() {
		if strings.HasPrefix(path, "/v1/applications/staff/") {
			continue // TestStaffOperations_RefuseEveryoneElse
		}
		for method, op := range item.Operations() {
			p := strings.NewReplacer("{tenantId}", e.tenant.String(), "{applicationId}", "app_"+uuid.NewString(),
				"{kind}", "sender_id", "{network}", "SAFARICOM", "{notificationId}", uuid.NewString()).Replace(path)
			key := ""
			if method != http.MethodGet {
				key = op.OperationID + "-"
			}
			if dashboardOnly[op.OperationID] {
				t.Run(op.OperationID, func(t *testing.T) { dashboardOnlyCases(t, e, method, p, key, reader) })
				continue
			}
			if !known[op.OperationID] {
				t.Errorf("%s has no case here", op.OperationID)
				continue
			}
			t.Run(op.OperationID, func(t *testing.T) {
				cases := []struct {
					name   string
					w      who
					status int
					code   string
				}{
					{"nobody", who{}, 401, "AUTH-4010"},
					{"a stranger", user(uuid.New()), 404, "VAL-4003"},
					{"another account's client", client(uuid.New(), uuid.New(), "live"), 404, "VAL-4003"},
					{"the account's client of no known environment", client(uuid.New(), e.tenant, "staging"), 404, "VAL-4003"},
				}
				if !reads[op.OperationID] {
					cases = append(cases, struct {
						name   string
						w      who
						status int
						code   string
					}{"a reader", user(reader), 403, "AUTH-4024"})
				}
				for i, c := range cases {
					status, body := e.do(t, method, p, c.w, key+string(rune('a'+i)), bodies[op.OperationID])
					if status != c.status || body["code"] != c.code {
						t.Errorf("%s: %d %v, want %d %s", c.name, status, body["code"], c.status, c.code)
					}
				}
				if reads[op.OperationID] {
					if status, body := e.do(t, method, p, user(reader), "", nil); status == 403 || status == 401 {
						t.Errorf("a reader: %d %v", status, body)
					}
				}
			})
		}
	}
}

// dashboardOnly are the dashboard's own operations (task 10.6): a
// dashboard session only, never an API client (it has webhooks).
var dashboardOnly = map[string]bool{"listApplicationNotifications": true, "markApplicationNotificationRead": true}

// dashboardOnlyCases: nobody, a stranger and another account's client are
// refused as before; the account's own API client is AUTH-4024; a reader
// may call it.
func dashboardOnlyCases(t *testing.T, e env, method, path, key string, reader uuid.UUID) {
	for i, c := range []struct {
		name   string
		w      who
		status int
		code   string
	}{
		{"nobody", who{}, 401, "AUTH-4010"},
		{"a stranger", user(uuid.New()), 404, "VAL-4003"},
		{"another account's client", client(uuid.New(), uuid.New(), "live"), 404, "VAL-4003"},
		{"the account's own client", client(uuid.New(), e.tenant, "live"), 403, "AUTH-4024"},
		{"a member without applications:read", user(e.noPerms), 403, "AUTH-4024"},
	} {
		status, body := e.do(t, method, path, c.w, key+string(rune('a'+i)), nil)
		if status != c.status || body["code"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", c.name, status, body["code"], c.status, c.code)
		}
	}
	if status, body := e.do(t, method, path, user(reader), key+"reader", nil); status == 401 || status == 403 {
		t.Errorf("a reader: %d %v", status, body)
	}
}

// TestStaffOperations_RefuseEveryoneElse: every staff operation in the
// spec refuses nobody (401), an API client and a member who isn't staff
// (AUTH-4025). It fails if a staff operation has no case.
func TestStaffOperations_RefuseEveryoneElse(t *testing.T) {
	e := newEnv(t)
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	member := uuid.New()
	e.accounts.AddMember(e.tenant, member, app.PermRead, app.PermManage)
	n := 0
	for path, item := range spec.Paths.Map() {
		if !strings.HasPrefix(path, "/v1/applications/staff/") {
			continue
		}
		for method, op := range item.Operations() {
			n++
			p := strings.NewReplacer("{applicationId}", "app_"+uuid.NewString(), "{network}", "SAFARICOM",
				"{documentType}", "incorporation_cert", "{batchId}", uuid.NewString()).Replace(path)
			t.Run(op.OperationID, func(t *testing.T) {
				for i, c := range []struct {
					name   string
					w      who
					status int
					code   string
				}{
					{"nobody", who{}, 401, "AUTH-4010"},
					{"an API client", client(uuid.New(), e.tenant, "live"), 403, "AUTH-4025"},
					{"a member who isn't staff", user(member), 403, "AUTH-4025"},
				} {
					key := ""
					if method != http.MethodGet {
						key = op.OperationID + string(rune('a'+i))
					}
					status, body := e.do(t, method, p, c.w, key, bodies[op.OperationID])
					if status != c.status || body["code"] != c.code {
						t.Errorf("%s: %d %v, want %d %s", c.name, status, body["code"], c.status, c.code)
					}
				}
			})
		}
	}
	if n != 21 {
		t.Fatalf("%d staff operations; this test was written for 21", n)
	}
}

// TestStaffFlow_OverHTTP: a code from submission to approval with staff
// and the client each over HTTP; rejection needs a fresh step-up.
func TestStaffFlow_OverHTTP(t *testing.T) {
	e := newEnv(t)
	cert := e.accounts.AddDocument(e.tenant, "incorporation_cert", "accepted")
	manager, staff, session := uuid.New(), uuid.New(), uuid.New()
	e.accounts.AddMember(e.tenant, manager, app.PermRead, app.PermManage)
	e.identity.AddStaff(staff)
	me, ops := user(manager), who{api.HeaderUserID: staff.String(), api.HeaderSessionID: session.String()}
	k := 0
	key := func() string { k++; return "flow-" + string(rune('a'+k)) }
	call := func(w who, method, path string, body any, want int) map[string]any {
		t.Helper()
		status, out := e.do(t, method, path, w, key(), body)
		if status != want {
			t.Fatalf("%s %s: %d %v, want %d", method, path, status, out, want)
		}
		return out
	}
	base := "/v1/applications/tenants/" + e.tenant.String() + "/applications"
	draft := call(me, http.MethodPost, base, map[string]any{"kind": "shortcode", "networks": []string{"SAFARICOM", "AIRTEL_KE"}, "purpose": "Meters",
		"document_ids": []string{cert.String()}}, 201)
	id := draft["id"].(string)
	call(me, http.MethodPost, base+"/"+id+"/submission", nil, 200)
	staffBase := "/v1/applications/staff/applications/" + id
	queue := call(ops, http.MethodGet, "/v1/applications/staff/queue", nil, 200)
	if len(queue["tickets"].([]any)) != 1 {
		t.Fatalf("the queue %v", queue)
	}
	call(ops, http.MethodPut, staffBase+"/assignee", map[string]any{"assignee_id": staff.String()}, 200)
	call(ops, http.MethodPost, staffBase+"/networks/SAFARICOM/sourcing", nil, 200)
	offered := call(ops, http.MethodPost, staffBase+"/networks/SAFARICOM/options", bodies["offerApplicationOptions"], 200)
	if offered["assignee_id"] != staff.String() {
		t.Fatalf("the ticket %v", offered)
	}
	read := call(me, http.MethodGet, base+"/"+id, nil, 200)
	opt := read["items"].([]any)[1].(map[string]any)["options"].([]any)[0].(map[string]any)
	chosen := call(me, http.MethodPost, base+"/"+id+"/networks/SAFARICOM/choice", map[string]any{"option_id": opt["id"]}, 200)
	if chosen["items"].([]any)[1].(map[string]any)["label"] != "29001" {
		t.Fatalf("chosen %v", chosen)
	}
	if again := call(me, http.MethodPost, base+"/"+id+"/networks/SAFARICOM/more-options", nil, 409); again["code"] != "VAL-4035" {
		t.Fatalf("more options once chosen: %v", again)
	}
	call(ops, http.MethodPut, staffBase+"/networks/SAFARICOM/mno-reference", map[string]any{"mno_reference": "SAF-1"}, 200)
	if open := call(ops, http.MethodPost, staffBase+"/networks/SAFARICOM/approval", nil, 409); open["code"] != "VAL-4035" {
		t.Fatalf("approved with the checklist open: %v", open)
	}
	checked := call(ops, http.MethodPut, staffBase+"/checklist/incorporation_cert", map[string]any{"verified": true}, 200)
	if line := checked["checklist"].([]any)[0].(map[string]any); line["verified"] != true || line["checked_by"] != staff.String() {
		t.Fatalf("checklist %v", checked["checklist"])
	}
	approved := call(ops, http.MethodPost, staffBase+"/networks/SAFARICOM/approval", nil, 200)
	if approved["application"].(map[string]any)["items"].([]any)[1].(map[string]any)["state"] != "approved_awaiting_payment" {
		t.Fatalf("approved %v", approved)
	}
	if stale := call(ops, http.MethodPost, staffBase+"/networks/AIRTEL_KE/rejection", map[string]any{"reason": "None free"}, 401); stale["code"] != "AUTH-4012" {
		t.Fatalf("a rejection without step-up: %v", stale)
	}
	e.identity.StepUp(staff, session)
	call(ops, http.MethodPost, staffBase+"/networks/AIRTEL_KE/rejection", map[string]any{"reason": "None free"}, 200)
	ticket := call(ops, http.MethodGet, staffBase, nil, 200)
	if len(ticket["history"].([]any)) < 5 || len(ticket["timers"].([]any)) < 2 {
		t.Fatalf("the ticket %v", ticket)
	}
	if bad := call(ops, http.MethodPost, staffBase+"/networks/TELKOM_KE/sourcing", nil, 400); bad["code"] != "VAL-4000" {
		t.Fatalf("a network it isn't for: %v", bad)
	}
}

// TestWizard_ThroughTheAPIAlone: the ROADMAP's parity test. Every step a
// dashboard wizard takes (the form, a draft, a change, submission, the
// read and a withdrawal) is the API's, here by an API client with only
// its scopes' headers, each answer checked against the spec.
func TestWizard_ThroughTheAPIAlone(t *testing.T) {
	e := newEnv(t)
	cert := e.accounts.AddDocument(e.tenant, "incorporation_cert", "accepted")
	letter := e.accounts.AddDocument(e.tenant, "authorisation_letter", "received")
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		t.Fatal(err)
	}
	me := client(uuid.New(), e.tenant, "live")
	n := 0
	// call makes a request, checks the answer against the spec, and
	// returns it.
	call := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if method != http.MethodGet {
			n++
			req.Header.Set("Idempotency-Key", "wizard-"+string(rune('a'+n)))
		}
		for k, v := range me {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		route, params, err := router.FindRoute(req)
		if err != nil {
			t.Fatal(err)
		}
		in := &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route,
			Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc}}
		if err := openapi3filter.ValidateResponse(context.Background(), &openapi3filter.ResponseValidationInput{
			RequestValidationInput: in, Status: rec.Code, Header: rec.Header(), Body: ioNopCloser(rec.Body.Bytes()),
		}); err != nil {
			t.Fatalf("%s %s: the answer doesn't match the spec: %v\n%s", method, path, err, rec.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	base := "/v1/applications/tenants/" + e.tenant.String()

	form := call(http.MethodGet, base+"/forms/sender_id", nil, 200)
	if docs := form["required_documents"].([]any); len(docs) != 2 {
		t.Fatalf("the form %v", form)
	}
	draft := call(http.MethodPost, base+"/applications", map[string]any{
		"kind": "sender_id", "networks": []string{"SAFARICOM", "AIRTEL_KE"}, "name": "ACME", "purpose": "Order alerts",
		"document_ids": []string{cert.String()},
	}, 201)
	id := draft["id"].(string)
	if !strings.HasPrefix(id, "app_") || draft["reference"] != nil || draft["status"].(map[string]any)["state"] != "draft" {
		t.Fatalf("the draft %v", draft)
	}
	// Submitting before the letter is there names what's missing.
	refused := call(http.MethodPost, base+"/applications/"+id+"/submission", nil, 400)
	if refused["code"] != "VAL-4000" || !strings.Contains(refused["detail"].(string), "authorisation_letter") {
		t.Fatalf("submitted without the letter: %v", refused)
	}
	changed := call(http.MethodPatch, base+"/applications/"+id, map[string]any{"document_ids": []string{cert.String(), letter.String()}}, 200)
	if len(changed["document_ids"].([]any)) != 2 {
		t.Fatalf("changed %v", changed)
	}
	submitted := call(http.MethodPost, base+"/applications/"+id+"/submission", nil, 200)
	ref, _ := submitted["reference"].(string)
	if !strings.HasPrefix(ref, "APP-") || submitted["status"].(map[string]any)["state"] != "submitted" {
		t.Fatalf("submitted %v", submitted)
	}
	if again := call(http.MethodPost, base+"/applications/"+id+"/submission", nil, 409); again["code"] != "VAL-4035" {
		t.Fatalf("submitted again: %v", again)
	}
	read := call(http.MethodGet, base+"/applications/"+id, nil, 200)
	if read["reference"] != ref || len(read["items"].([]any)) != 2 {
		t.Fatalf("read %v", read)
	}
	listed := call(http.MethodGet, base+"/applications?kind=sender_id&limit=10", nil, 200)
	if apps := listed["applications"].([]any); len(apps) != 1 || listed["next_cursor"] != nil {
		t.Fatalf("listed %v", listed)
	}
	withdrawn := call(http.MethodPost, base+"/applications/"+id+"/withdrawal", map[string]any{"networks": []string{"AIRTEL_KE"}, "reason": "Safaricom first"}, 200)
	if s := withdrawn["status"].(map[string]any); s["state"] != "submitted" || s["partly"] != true {
		t.Fatalf("withdrawn %v", withdrawn)
	}
	// Refusals the spec documents.
	if bad := call(http.MethodPost, base+"/applications", map[string]any{"kind": "sender_id", "networks": []string{"VODACOM"}, "name": "ACME", "purpose": "x"}, 400); bad["code"] != "VAL-4000" {
		t.Fatalf("a network the form doesn't offer: %v", bad)
	}
	if bad := call(http.MethodGet, base+"/applications/nope", nil, 404); bad["code"] != "VAL-4003" {
		t.Fatalf("a malformed ID: %v", bad)
	}
	if bad := call(http.MethodGet, base+"/applications?cursor=nope", nil, 400); bad["code"] != "VAL-4000" {
		t.Fatalf("a bad cursor: %v", bad)
	}
}

func ioNopCloser(b []byte) *nopCloser { return &nopCloser{bytes.NewReader(b)} }

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }
