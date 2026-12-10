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

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
)

// TestConsole_OverHTTP: a code live with no setup fee; staff record its
// operator expiry, suspend it (step-up), reactivate it, list renewals,
// bulk-approve two codes in one call (and are refused whole), then expire
// it. Every answer is checked against the spec (task 10.7a).
func TestConsole_OverHTTP(t *testing.T) {
	e := newEnv(t)
	cert := e.accounts.AddDocument(e.tenant, "incorporation_cert", "accepted")
	manager, staff, session := uuid.New(), uuid.New(), uuid.New()
	e.accounts.AddMember(e.tenant, manager, app.PermRead, app.PermManage)
	e.identity.AddStaff(staff)
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		t.Fatal(err)
	}
	me, ops := user(manager), who{api.HeaderUserID: staff.String(), api.HeaderSessionID: session.String()}
	k := 0
	call := func(w who, method, path string, body any, want int) map[string]any {
		t.Helper()
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if method != http.MethodGet {
			k++
			req.Header.Set("Idempotency-Key", "console-"+string(rune('a'+k)))
		}
		for h, v := range w {
			req.Header.Set(h, v)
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
	base := "/v1/applications/tenants/" + e.tenant.String() + "/applications"
	// applying is a code chosen on Safaricom, in applying.
	applying := func() string {
		draft := call(me, http.MethodPost, base, map[string]any{"kind": "shortcode", "networks": []string{"SAFARICOM"}, "purpose": "Meters",
			"document_ids": []string{cert.String()}}, 201)
		id := draft["id"].(string)
		call(me, http.MethodPost, base+"/"+id+"/submission", nil, 200)
		staffBase := "/v1/applications/staff/applications/" + id + "/networks/SAFARICOM"
		call(ops, http.MethodPost, staffBase+"/sourcing", nil, 200)
		call(ops, http.MethodPost, staffBase+"/options", map[string]any{"options": []any{map[string]any{"code": "29" + id[len(id)-3:],
			"setup_fee_minor": 0, "recurring_fee_minor": 100000, "interval": "month", "prices_include_tax": true}}}, 200)
		read := call(me, http.MethodGet, base+"/"+id, nil, 200)
		opt := read["items"].([]any)[0].(map[string]any)["options"].([]any)[0].(map[string]any)
		call(me, http.MethodPost, base+"/"+id+"/networks/SAFARICOM/choice", map[string]any{"option_id": opt["id"]}, 200)
		call(ops, http.MethodPut, "/v1/applications/staff/applications/"+id+"/checklist/incorporation_cert", map[string]any{"verified": true}, 200)
		return id
	}
	one, two := applying(), applying()
	bulk := func(action string, ids ...string) map[string]any {
		var items []any
		for _, id := range ids {
			items = append(items, map[string]any{"application_id": id, "network": "SAFARICOM"})
		}
		return map[string]any{"action": action, "items": items}
	}
	// A network not yet applying refuses the whole call.
	draft := call(me, http.MethodPost, base, map[string]any{"kind": "shortcode", "networks": []string{"SAFARICOM"}, "purpose": "Meters",
		"document_ids": []string{cert.String()}}, 201)
	call(me, http.MethodPost, base+"/"+draft["id"].(string)+"/submission", nil, 200)
	refused := call(ops, http.MethodPost, "/v1/applications/staff/bulk-updates", bulk("approve", one, draft["id"].(string)), 409)
	if refused["code"] != "VAL-4035" || !strings.Contains(refused["detail"].(string), "SAFARICOM") {
		t.Fatalf("refused %v", refused)
	}
	done := call(ops, http.MethodPost, "/v1/applications/staff/bulk-updates", bulk("approve", one, two), 200)
	if items := done["items"].([]any); len(items) != 2 || items[0].(map[string]any)["state"] != "active" {
		t.Fatalf("bulk %v", done)
	}

	net := "/v1/applications/staff/applications/" + one + "/networks/SAFARICOM"
	tk := call(ops, http.MethodPut, net+"/operator-expiry", map[string]any{"expires_on": "2027-12-11"}, 200)
	if ex := tk["expiries"].([]any); len(ex) != 1 || ex[0].(map[string]any)["operator_expires_on"] != "2027-12-11" {
		t.Fatalf("expiries %v", tk["expiries"])
	}
	if stale := call(ops, http.MethodPost, net+"/suspension", map[string]any{"reason": "Spam"}, 401); stale["code"] != "AUTH-4012" {
		t.Fatalf("no step-up: %v", stale)
	}
	e.identity.StepUp(staff, session)
	call(ops, http.MethodPost, net+"/suspension", map[string]any{"reason": "Spam"}, 200)
	call(ops, http.MethodPost, net+"/reactivation", nil, 200)
	if again := call(ops, http.MethodPost, net+"/reactivation", nil, 409); again["code"] != "VAL-4035" {
		t.Fatalf("reactivated twice: %v", again)
	}
	if list := call(ops, http.MethodGet, "/v1/applications/staff/renewals", nil, 200); len(list["renewals"].([]any)) != 0 {
		t.Fatalf("renewals %v", list)
	}
	expired := call(ops, http.MethodPost, net+"/expiration", map[string]any{"reason": "Not renewing"}, 200)
	if expired["application"].(map[string]any)["items"].([]any)[0].(map[string]any)["state"] != "expired" {
		t.Fatalf("expired %v", expired)
	}
	if bad := call(ops, http.MethodPut, "/v1/applications/staff/applications/"+two+"/networks/SAFARICOM/operator-expiry",
		map[string]any{"expires_on": "2020-01-01"}, 400); bad["code"] != "VAL-4000" {
		t.Fatalf("a past date: %v", bad)
	}
}

// TestBatches_OverHTTP: two sender IDs batched, the filing CSV, the
// operator's results applied, and the queue found by reference; every
// answer checked against the spec (task 10.7b).
func TestBatches_OverHTTP(t *testing.T) {
	e := newEnv(t)
	cert := e.accounts.AddDocument(e.tenant, "incorporation_cert", "accepted")
	letter := e.accounts.AddDocument(e.tenant, "authorisation_letter", "accepted")
	manager, staff, session := uuid.New(), uuid.New(), uuid.New()
	e.accounts.AddMember(e.tenant, manager, app.PermRead, app.PermManage)
	e.identity.AddStaff(staff)
	e.identity.StepUp(staff, session)
	spec, err := openapi3.NewLoader().LoadFromFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		t.Fatal(err)
	}
	me, ops := user(manager), who{api.HeaderUserID: staff.String(), api.HeaderSessionID: session.String()}
	k := 0
	call := func(w who, method, path string, body any, want int) (map[string]any, string) {
		t.Helper()
		var b []byte
		contentType := "application/json"
		if s, ok := body.(string); ok {
			b, contentType = []byte(s), "text/csv"
		} else if body != nil {
			b, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", contentType)
		if method != http.MethodGet {
			k++
			req.Header.Set("Idempotency-Key", "batches-"+string(rune('a'+k)))
		}
		for h, v := range w {
			req.Header.Set(h, v)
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
		return out, rec.Body.String()
	}
	base := "/v1/applications/tenants/" + e.tenant.String() + "/applications"
	var refs []string
	for _, name := range []string{"ACME", "ZETU"} {
		draft, _ := call(me, http.MethodPost, base, map[string]any{"kind": "sender_id", "networks": []string{"SAFARICOM"}, "name": name,
			"purpose": "Alerts", "document_ids": []string{cert.String(), letter.String()}}, 201)
		id := draft["id"].(string)
		sub, _ := call(me, http.MethodPost, base+"/"+id+"/submission", nil, 200)
		refs = append(refs, sub["reference"].(string))
		staffApp := "/v1/applications/staff/applications/" + id
		call(ops, http.MethodPost, staffApp+"/networks/SAFARICOM/applying", map[string]any{"code": name, "setup_fee_minor": 0,
			"recurring_fee_minor": 0, "interval": "month", "prices_include_tax": true}, 200)
		for _, doc := range []string{"incorporation_cert", "authorisation_letter"} {
			call(ops, http.MethodPut, staffApp+"/checklist/"+doc, map[string]any{"verified": true}, 200)
		}
	}
	b, _ := call(ops, http.MethodPost, "/v1/applications/staff/batches", map[string]any{"network": "SAFARICOM", "kind": "sender_id"}, 201)
	if b["items"] != float64(2) {
		t.Fatalf("batch %v", b)
	}
	if again, _ := call(ops, http.MethodPost, "/v1/applications/staff/batches", map[string]any{"network": "SAFARICOM", "kind": "sender_id"}, 409); again["code"] != "VAL-4035" {
		t.Fatalf("again: %v", again)
	}
	batch := "/v1/applications/staff/batches/" + b["id"].(string)
	if list, _ := call(ops, http.MethodGet, "/v1/applications/staff/batches", nil, 200); len(list["batches"].([]any)) != 1 {
		t.Fatalf("batches %v", list)
	}
	_, filing := call(ops, http.MethodGet, batch+"/filing", nil, 200)
	if !strings.HasPrefix(filing, "reference,network,kind,name_or_code,purpose,account_id,operator_reference\n") ||
		!strings.Contains(filing, refs[0]+",SAFARICOM,sender_id,ACME,Alerts,"+e.tenant.String()+",") {
		t.Fatalf("filing:\n%s", filing)
	}
	bad, _ := call(ops, http.MethodPost, batch+"/results", "reference,network\n", 400)
	if bad["code"] != "VAL-4000" {
		t.Fatalf("a bad file: %v", bad)
	}
	res, _ := call(ops, http.MethodPost, batch+"/results", "reference,network,result,operator_reference,reason\n"+
		refs[0]+",SAFARICOM,approved,SAF-9,\n"+refs[1]+",SAFARICOM,rejected,,Taken\n", 200)
	if items := res["items"].([]any); len(items) != 2 {
		t.Fatalf("results %v", res)
	}
	q, _ := call(ops, http.MethodGet, "/v1/applications/staff/queue?reference="+refs[1], nil, 200)
	tickets := q["tickets"].([]any)
	if len(tickets) != 1 || tickets[0].(map[string]any)["reference"] != refs[1] || tickets[0].(map[string]any)["closed_at"] == nil {
		t.Fatalf("by reference, closed: %v", q)
	}
}
