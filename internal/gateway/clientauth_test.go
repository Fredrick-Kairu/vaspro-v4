package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
)

// mapSessions resolves the sessions it lists.
type mapSessions map[string][2]string // token → session, user

func (m mapSessions) ResolveSession(_ context.Context, token string) (string, string, error) {
	if s, ok := m[token]; ok {
		return s[0], s[1], nil
	}
	return "", "", errInvalidSession
}

func messagingSpecPath(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "../../docs/api/messaging.yaml")
}

// TestSessionOrClient: messaging's operations take a dashboard session or
// an API client's token (task 7.2, docs/api/messaging.yaml). A token is
// checked like a protected route's (signature, scope from the spec, IP
// allowlist) and its client, account and environment are forwarded; a
// session's user is forwarded as before. Neither credential reaches the
// backend.
func TestSessionOrClient(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwksSrv := newTestJWKSServer(t, "kid-1", pub)
	_, routes, err := loadSpecAndRoutes(messagingSpecPath(t))
	if err != nil {
		t.Fatal(err)
	}
	sessions := mapSessions{"sess_dashboard": {"session-1", "user-1"}}

	var got *http.Request
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(http.StatusAccepted)
	})
	h := stripForwardedIdentity(requireSessionOrClient(sessions, routes, newJWKSCache(jwksSrv.URL, clock.Real{}), clock.Real{}, testIssuer, testAudience, newFakeRateLimiter())(backend))

	token := func(scope, env, allow string) string {
		o := defaultTokenOpts("kid-1")
		o.clientID, o.tenantID, o.scope, o.environment, o.ipAllowlist = "client-7", "0193a5f2-0000-7000-8000-000000000001", scope, env, allow
		return signTestToken(t, priv, o)
	}
	send := token("sms:send", "live", "203.0.113.0/24")
	do := func(method, path, auth string, extra map[string]string) *httptest.ResponseRecorder {
		got = nil
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.RemoteAddr = "203.0.113.9:4000"
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const msgs = "/v1/messaging/tenants/0193a5f2-0000-7000-8000-000000000001/messages"
	const limits = "/v1/messaging/tenants/0193a5f2-0000-7000-8000-000000000001/limits"

	t.Run("an API client with sms:send sends; its identity is forwarded", func(t *testing.T) {
		rec := do(http.MethodPost, msgs, send, map[string]string{
			headerClientID: "spoofed", headerTenantID: "spoofed", headerEnvironment: "spoofed", headerUserID: "spoofed",
		})
		if rec.Code != http.StatusAccepted || got == nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		if got.Header.Get(headerClientID) != "client-7" || got.Header.Get(headerTenantID) != "0193a5f2-0000-7000-8000-000000000001" ||
			got.Header.Get(headerEnvironment) != "live" || got.Header.Get(headerUserID) != "" || got.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %v", got.Header)
		}
	})
	t.Run("a sandbox client's environment is forwarded as sandbox", func(t *testing.T) {
		if rec := do(http.MethodPost, msgs, token("sms:send", "sandbox", "203.0.113.0/24"), nil); rec.Code != http.StatusAccepted || got.Header.Get(headerEnvironment) != "sandbox" {
			t.Fatalf("status %d, env %q", rec.Code, got.Header.Get(headerEnvironment))
		}
	})
	t.Run("sms:read can't send", func(t *testing.T) {
		rec := do(http.MethodPost, msgs, token("sms:read", "live", "203.0.113.0/24"), nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "AUTH-4014") || got != nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
	})
	t.Run("sms:read reads", func(t *testing.T) {
		if rec := do(http.MethodGet, msgs, token("sms:read", "live", "203.0.113.0/24"), nil); rec.Code != http.StatusAccepted {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
	})
	t.Run("an address outside the allowlist", func(t *testing.T) {
		rec := do(http.MethodPost, msgs, token("sms:send", "live", "198.51.100.0/24"), nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "AUTH-4015") || got != nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
	})
	t.Run("a forged token", func(t *testing.T) {
		_, other, _ := ed25519.GenerateKey(rand.Reader)
		o := defaultTokenOpts("kid-1")
		o.scope = "sms:send"
		if rec := do(http.MethodPost, msgs, signTestToken(t, other, o), nil); rec.Code != http.StatusUnauthorized || got != nil {
			t.Fatalf("status %d", rec.Code)
		}
	})
	t.Run("an API client can't reach a dashboard-only operation", func(t *testing.T) {
		rec := do(http.MethodGet, limits, token("sms:send sms:read", "live", "203.0.113.0/24"), nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "AUTH-4014") || got != nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
	})
	t.Run("a dashboard session goes as before", func(t *testing.T) {
		rec := do(http.MethodGet, limits, "sess_dashboard", map[string]string{headerClientID: "spoofed", headerTenantID: "spoofed"})
		if rec.Code != http.StatusAccepted || got.Header.Get(headerUserID) != "user-1" || got.Header.Get(headerSessionID) != "session-1" ||
			got.Header.Get(headerClientID) != "" || got.Header.Get(headerTenantID) != "" || got.Header.Get("Authorization") != "" {
			t.Fatalf("status %d, forwarded %v", rec.Code, got.Header)
		}
	})
	t.Run("an unknown session", func(t *testing.T) {
		if rec := do(http.MethodPost, msgs, "sess_unknown", nil); rec.Code != http.StatusUnauthorized || got != nil {
			t.Fatalf("status %d", rec.Code)
		}
	})
	t.Run("no credential", func(t *testing.T) {
		if rec := do(http.MethodPost, msgs, "", nil); rec.Code != http.StatusUnauthorized || got != nil {
			t.Fatalf("status %d", rec.Code)
		}
	})
}

func TestClientScopes(t *testing.T) {
	_, routes, err := loadSpecAndRoutes(messagingSpecPath(t))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		method, path string
		scopes       []string
		ok           bool
	}{
		"send":      {http.MethodPost, "/v1/messaging/tenants/t/messages", []string{"sms:send"}, true},
		"batch":     {http.MethodPost, "/v1/messaging/tenants/t/message-batches", []string{"sms:send"}, true},
		"read":      {http.MethodGet, "/v1/messaging/tenants/t/messages/msg_1", []string{"sms:read"}, true},
		"limits":    {http.MethodGet, "/v1/messaging/tenants/t/limits", nil, false},
		"set limit": {http.MethodPost, "/v1/messaging/tenants/t/limits", nil, false},
	}
	for name, tc := range cases {
		route, _, err := routes.FindRoute(httptest.NewRequest(tc.method, tc.path, nil))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		scopes, ok := clientScopes(route.Operation)
		if ok != tc.ok || strings.Join(scopes, " ") != strings.Join(tc.scopes, " ") {
			t.Errorf("%s: %v, %v; want %v, %v", name, scopes, ok, tc.scopes, tc.ok)
		}
	}
}
