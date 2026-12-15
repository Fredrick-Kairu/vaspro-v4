package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// memIdem is an in-memory idempotency.Store.
type memIdem struct {
	mu   sync.Mutex
	recs map[string]*idempotency.Record
}

func newMemIdem() *memIdem { return &memIdem{recs: map[string]*idempotency.Record{}} }

func (m *memIdem) Claim(_ context.Context, tenant uuid.UUID, key string, hash []byte, _ time.Time) (*idempotency.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.recs[tenant.String()+key]; ok {
		c := *r
		return &c, nil
	}
	m.recs[tenant.String()+key] = &idempotency.Record{RequestHash: hash}
	return nil, nil
}

func (m *memIdem) Complete(_ context.Context, tenant uuid.UUID, key string, code int, resp []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[tenant.String()+key]
	r.Complete, r.StatusCode, r.Response = true, code, resp
	return nil
}

// fakeApps records the last call and answers from err, app and version.
type fakeApps struct {
	mu      sync.Mutex
	caller  app.Caller
	tenant  uuid.UUID
	id      uuid.UUID
	call    string
	newApp  app.NewApp
	changes app.AppChanges
	nodes   []byte
	current bool
	number  int
	env     string
	err     error
	newCode app.NewCode
	parent  string
	kind    domain.Kind
	after   int
	limit   int
	appID   *uuid.UUID
}

var (
	at      = time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	tenant  = uuid.MustParse("0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001")
	appUUID = uuid.MustParse("0193b1d2-4e5f-7a60-8b71-c2d3e4f5a801")
	user    = uuid.MustParse("0193b1d2-4e5f-7a60-8b71-c2d3e4f5a002")
	sample  = app.App{ID: appUUID, TenantID: tenant, Environment: "sandbox", Name: "Balance", Mode: "menu",
		DefaultMessage: "Sorry", CurrentVersion: 2, CreatedAt: at, UpdatedAt: at}
	graph   = `{"nodes":{"bye":{"kind":"end","text":"Bye"}},"start":"bye"}`
	version = app.Version{Number: 2, Status: "published", Nodes: json.RawMessage(graph), Current: true, CreatedAt: at, PublishedAt: &at}
)

func (f *fakeApps) rec(call string, c app.Caller, t, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call, f.caller, f.tenant, f.id = call, c, t, id
	return f.err
}

func (f *fakeApps) Create(_ context.Context, c app.Caller, t uuid.UUID, n app.NewApp) (app.App, []byte, error) {
	f.newApp = n
	return sample, []byte("0123456789abcdef0123456789abcdef"), f.rec("create", c, t, uuid.Nil)
}
func (f *fakeApps) Get(_ context.Context, c app.Caller, t, id uuid.UUID) (app.App, error) {
	return sample, f.rec("get", c, t, id)
}
func (f *fakeApps) List(_ context.Context, c app.Caller, t uuid.UUID, env string) ([]app.App, error) {
	f.env = env
	return []app.App{sample}, f.rec("list", c, t, uuid.Nil)
}
func (f *fakeApps) Update(_ context.Context, c app.Caller, t, id uuid.UUID, ch app.AppChanges) (app.App, error) {
	f.changes = ch
	return sample, f.rec("update", c, t, id)
}
func (f *fakeApps) RotateSecret(_ context.Context, c app.Caller, t, id uuid.UUID) ([]byte, error) {
	return []byte("fedcba9876543210fedcba9876543210"), f.rec("rotate", c, t, id)
}
func (f *fakeApps) Versions(_ context.Context, c app.Caller, t, id uuid.UUID) ([]app.Version, error) {
	return []app.Version{version}, f.rec("versions", c, t, id)
}
func (f *fakeApps) Version(_ context.Context, c app.Caller, t, id uuid.UUID, n int) (app.Version, error) {
	f.number = n
	return version, f.rec("version", c, t, id)
}
func (f *fakeApps) SaveDraft(_ context.Context, c app.Caller, t, id uuid.UUID, nodes []byte, fromCurrent bool) (app.Version, error) {
	f.nodes, f.current = nodes, fromCurrent
	return version, f.rec("draft", c, t, id)
}
func (f *fakeApps) Publish(_ context.Context, c app.Caller, t, id uuid.UUID) (app.Version, error) {
	return version, f.rec("publish", c, t, id)
}
func (f *fakeApps) Rollback(_ context.Context, c app.Caller, t, id uuid.UUID) (app.App, error) {
	return sample, f.rec("rollback", c, t, id)
}

func appsRouter(f *fakeApps) http.Handler {
	return api.Routes(api.Server{GatewayHandler: &api.GatewayHandler{}, AppsHandler: &api.AppsHandler{Apps: f}}, slog.Default(), newMemIdem())
}

type call struct {
	method, path, body string
	headers            map[string]string
}

func asUser() map[string]string {
	return map[string]string{api.HeaderUserID: user.String(), api.HeaderSessionID: uuid.NewString(), "Idempotency-Key": uuid.NewString()}
}

func send(h http.Handler, c call) (*httptest.ResponseRecorder, map[string]any) {
	r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range c.headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

const base = "/v1/ussd/tenants/0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001/apps"
const one = base + "/uap_0193b1d2-4e5f-7a60-8b71-c2d3e4f5a801"

// TestAppsAPI_Routes: each operation reaches its use case with the
// caller, the account, the app and the body, and answers its shape.
func TestAppsAPI_Routes(t *testing.T) {
	appJSON := map[string]any{"id": "uap_" + appUUID.String(), "environment": "sandbox", "name": "Balance", "mode": "menu",
		"url": nil, "failover_url": nil, "default_message": "Sorry", "unavailable_message": nil, "current_version": float64(2),
		"created_at": "2026-12-14T08:00:00Z", "updated_at": "2026-12-14T08:00:00Z"}
	for _, c := range []struct {
		name, method, path, body, call string
		status                         int
		check                          func(t *testing.T, f *fakeApps, out map[string]any)
	}{
		{"create", http.MethodPost, base, `{"name":"Balance","mode":"callback","url":"https://client.example.com/u","environment":"sandbox","default_message":"Sorry","unavailable_message":"Closed"}`, "create", 201,
			func(t *testing.T, f *fakeApps, out map[string]any) {
				if f.newApp != (app.NewApp{Environment: "sandbox", Name: "Balance", Mode: "callback", URL: "https://client.example.com/u", DefaultMessage: "Sorry", UnavailableMessage: "Closed"}) {
					t.Errorf("new app %+v", f.newApp)
				}
				if out["secret"] != base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")) || !sameJSON(out["app"], appJSON) {
					t.Errorf("answer %v", out)
				}
			}},
		{"list", http.MethodGet, base + "?environment=live", "", "list", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
			if f.env != "live" || !sameJSON(out["apps"], []any{appJSON}) {
				t.Errorf("env %q, answer %v", f.env, out)
			}
		}},
		{"get", http.MethodGet, one, "", "get", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
			if f.id != appUUID || !sameJSON(out, appJSON) {
				t.Errorf("id %v, answer %v", f.id, out)
			}
		}},
		{"update", http.MethodPatch, one, `{"name":"New","failover_url":""}`, "update", 200, func(t *testing.T, f *fakeApps, _ map[string]any) {
			if f.changes.Name == nil || *f.changes.Name != "New" || f.changes.FailoverURL == nil || *f.changes.FailoverURL != "" || f.changes.URL != nil {
				t.Errorf("changes %+v", f.changes)
			}
		}},
		{"rotate", http.MethodPost, one + "/secret", "", "rotate", 200, func(t *testing.T, _ *fakeApps, out map[string]any) {
			if out["secret"] != base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210")) {
				t.Errorf("answer %v", out)
			}
		}},
		{"versions", http.MethodGet, one + "/versions", "", "versions", 200, func(t *testing.T, _ *fakeApps, out map[string]any) {
			vs, _ := out["versions"].([]any)
			if len(vs) != 1 {
				t.Errorf("answer %v", out)
			}
		}},
		{"a version", http.MethodGet, one + "/versions/2", "", "version", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
			want := map[string]any{"number": float64(2), "status": "published", "current": true, "created_at": "2026-12-14T08:00:00Z",
				"published_at": "2026-12-14T08:00:00Z", "menu": map[string]any{"start": "bye", "nodes": map[string]any{"bye": map[string]any{"kind": "end", "text": "Bye"}}}}
			if f.number != 2 || !sameJSON(out, want) {
				t.Errorf("number %d, answer %v", f.number, out)
			}
		}},
		{"a draft", http.MethodPut, one + "/draft", `{"menu": {"start":"bye","nodes":{"bye":{"kind":"end","colour":"red"}}}}`, "draft", 200, func(t *testing.T, f *fakeApps, _ map[string]any) {
			if string(f.nodes) != `{"start":"bye","nodes":{"bye":{"kind":"end","colour":"red"}}}` || f.current {
				t.Errorf("the menu isn't passed as sent: %s", f.nodes)
			}
		}},
		{"a draft from current", http.MethodPut, one + "/draft", `{"from_current":true}`, "draft", 200, func(t *testing.T, f *fakeApps, _ map[string]any) {
			if f.nodes != nil || !f.current {
				t.Errorf("nodes %s, from current %v", f.nodes, f.current)
			}
		}},
		{"publish", http.MethodPost, one + "/draft/publication", "", "publish", 200, nil},
		{"rollback", http.MethodPost, one + "/rollback", "", "rollback", 200, func(t *testing.T, _ *fakeApps, out map[string]any) {
			if !sameJSON(out, appJSON) {
				t.Errorf("answer %v", out)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeApps{}
			w, out := send(appsRouter(f), call{c.method, c.path, c.body, asUser()})
			if w.Code != c.status || f.call != c.call || f.tenant != tenant || f.caller.User != user || f.caller.IsClient() {
				t.Fatalf("%d %s; call %q tenant %v caller %+v", w.Code, w.Body, f.call, f.tenant, f.caller)
			}
			if c.check != nil {
				c.check(t, f, out)
			}
		})
	}
}

// TestAppsAPI_Callers: the gateway's forwarded caller, required; an API
// client's account and environment passed on.
func TestAppsAPI_Callers(t *testing.T) {
	f := &fakeApps{}
	h := appsRouter(f)
	client := uuid.New()
	w, _ := send(h, call{http.MethodGet, one, "", map[string]string{api.HeaderClientID: client.String(),
		api.HeaderTenantID: tenant.String(), api.HeaderEnvironment: "sandbox"}})
	if w.Code != 200 || f.caller != (app.Caller{Client: client, ClientTenant: tenant, Environment: "sandbox"}) {
		t.Fatalf("%d, caller %+v", w.Code, f.caller)
	}
	for name, headers := range map[string]map[string]string{
		"nobody":                   {},
		"a client with no account": {api.HeaderClientID: client.String()},
		"a user ID that isn't one": {api.HeaderUserID: "x"},
		"the nil user":             {api.HeaderUserID: uuid.Nil.String()},
	} {
		f.call = ""
		w, out := send(h, call{http.MethodGet, one, "", headers})
		if w.Code != 401 || out["code"] != "AUTH-4010" || f.call != "" {
			t.Errorf("%s: %d %v, reached %q", name, w.Code, out, f.call)
		}
	}
	// The gateway's route needs no caller (it authenticates the gateway).
	w, _ = send(h, call{http.MethodPost, "/v1/ussd/gateway/nowhere", "", nil})
	if w.Code != 404 {
		t.Fatalf("the gateway's route: %d %s", w.Code, w.Body)
	}
}

// TestAppsAPI_Idempotency: a write needs a key; a repeat replays the
// answer without the secret shown once.
func TestAppsAPI_Idempotency(t *testing.T) {
	f := &fakeApps{}
	h := appsRouter(f)
	noKey := asUser()
	delete(noKey, "Idempotency-Key")
	if w, out := send(h, call{http.MethodPost, one + "/rollback", "", noKey}); w.Code != 400 || out["code"] != "VAL-4000" || f.call != "" {
		t.Fatalf("no key: %d %v", w.Code, out)
	}
	hdr := asUser()
	body := `{"name":"Balance","mode":"menu","default_message":"Sorry"}`
	w, first := send(h, call{http.MethodPost, base, body, hdr})
	if w.Code != 201 || first["secret"] == nil {
		t.Fatalf("first: %d %v", w.Code, first)
	}
	f.call = ""
	w, again := send(h, call{http.MethodPost, base, body, hdr})
	if w.Code != 201 || f.call != "" || again["secret"] != nil || !sameJSON(again["app"], first["app"]) {
		t.Fatalf("replay: %d %v, reached %q", w.Code, again, f.call)
	}
	w, rot := send(h, call{http.MethodPost, one + "/secret", "", hdr2(hdr)})
	if w.Code != 200 || rot["secret"] == nil {
		t.Fatalf("rotate: %d %v", w.Code, rot)
	}
}

func hdr2(h map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		out[k] = v
	}
	out["Idempotency-Key"] = uuid.NewString()
	return out
}

// TestAppsAPI_Errors: the use cases' errors as the catalogue's codes; a
// request that can't be read never reaches them.
func TestAppsAPI_Errors(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{app.ErrNotFound, 404, "VAL-4003"},
		{app.ErrPermissionDenied, 403, "AUTH-4024"},
		{problem.New(problem.VAL4037, "there's no draft to publish"), 409, "VAL-4037"},
		{errors.New("the database is down"), 500, "SYS-9000"},
	} {
		w, out := send(appsRouter(&fakeApps{err: c.err}), call{http.MethodPost, one + "/draft/publication", "", asUser()})
		if w.Code != c.status || out["code"] != c.code {
			t.Errorf("%v: %d %v", c.err, w.Code, out)
		}
		if c.status == 500 && strings.Contains(w.Body.String(), "database") {
			t.Errorf("v4's own error leaked: %s", w.Body)
		}
	}
	for name, c := range map[string]call{
		"an app ID without its prefix": {http.MethodGet, base + "/" + appUUID.String(), "", asUser()},
		"another prefix's ID":          {http.MethodGet, base + "/app_" + appUUID.String(), "", asUser()},
		"an account that isn't a UUID": {http.MethodGet, "/v1/ussd/tenants/acme/apps", "", asUser()},
	} {
		f := &fakeApps{}
		if w, out := send(appsRouter(f), c); w.Code != 404 || out["code"] != "VAL-4003" || f.call != "" {
			t.Errorf("%s: %d %v, reached %q", name, w.Code, out, f.call)
		}
	}
	for name, body := range map[string]string{
		"an unknown field": `{"name":"a","mode":"menu","default_message":"x","colour":"red"}`,
		"not JSON":         `{`,
		"two objects":      `{"name":"a","mode":"menu","default_message":"x"}{}`,
	} {
		f := &fakeApps{}
		if w, out := send(appsRouter(f), call{http.MethodPost, base, body, asUser()}); w.Code != 400 || out["code"] != "VAL-4000" || f.call != "" {
			t.Errorf("%s: %d %v, reached %q", name, w.Code, out, f.call)
		}
	}
}

func sameJSON(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
