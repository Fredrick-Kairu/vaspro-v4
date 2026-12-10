//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
)

// TestNotifications_OverHTTP: a draft submitted over the API is two
// notifications on the dashboard's list; one marked read leaves one
// unread; every answer is checked against the spec (task 10.6).
func TestNotifications_OverHTTP(t *testing.T) {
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
	manager := uuid.New()
	e.accounts.AddMember(e.tenant, manager, app.PermRead, app.PermManage)
	me := user(manager)
	n := 0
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
			req.Header.Set("Idempotency-Key", "notifications-"+string(rune('a'+n)))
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
	draft := call(http.MethodPost, base+"/applications", map[string]any{"kind": "sender_id", "networks": []string{"AIRTEL_KE", "SAFARICOM"},
		"name": "ACME", "purpose": "Order alerts", "document_ids": []string{cert.String(), letter.String()}}, 201)
	id := draft["id"].(string)
	call(http.MethodPost, base+"/applications/"+id+"/submission", nil, 200)

	list := call(http.MethodGet, base+"/notifications", nil, 200)["notifications"].([]any)
	if len(list) != 2 {
		t.Fatalf("%d notifications for two networks submitted", len(list))
	}
	first := list[0].(map[string]any)
	if first["application_id"] != id || first["to_state"] != "submitted" || first["event"] != "submit" || first["read_at"] != nil {
		t.Fatalf("notification %v", first)
	}
	call(http.MethodPost, base+"/notifications/"+first["id"].(string)+"/read", nil, 204)
	unread := call(http.MethodGet, base+"/notifications?unread=true", nil, 200)["notifications"].([]any)
	if len(unread) != 1 || unread[0].(map[string]any)["id"] == first["id"] {
		t.Fatalf("unread %v", unread)
	}
	if got := call(http.MethodGet, base+"/notifications?limit=1", nil, 200); got["next_cursor"] == nil {
		t.Fatal("no next page")
	}
	if got := call(http.MethodPost, base+"/notifications/"+uuid.NewString()+"/read", nil, 404); got["code"] != "VAL-4003" {
		t.Fatalf("an unknown one: %v", got)
	}
	if got := call(http.MethodGet, base+"/notifications?cursor=nope", nil, 400); got["code"] != "VAL-4000" {
		t.Fatalf("a bad cursor: %v", got)
	}
}
