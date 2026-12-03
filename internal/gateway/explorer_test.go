package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/routers"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/config"
)

// The explorer's tokens at the gateway (task 8.3, OQ-40): an API
// client's token minted for a dashboard session. On every call the
// session must still hold (identity's CheckExplorerSession), the token
// must be a sandbox one, and the call is forwarded and logged as the
// client's, marked with the explorer's user.

// explorerSessions is mapSessions that also answers the explorer check.
type explorerSessions struct {
	mapSessions
	valid map[string]bool // session|user|tenant → valid
	err   error
	asked int
}

func (e *explorerSessions) CheckExplorerSession(_ context.Context, session, user, tenant string) (bool, error) {
	e.asked++
	return e.valid[session+"|"+user+"|"+tenant], e.err
}

func TestExplorerTokens(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwksSrv := newTestJWKSServer(t, "kid-1", pub)
	_, routes, err := loadSpecAndRoutes(messagingSpecPath(t))
	if err != nil {
		t.Fatal(err)
	}
	const tenant = "0193a5f2-0000-7000-8000-000000000001"
	sessions := &explorerSessions{mapSessions: mapSessions{}, valid: map[string]bool{"session-1|user-1|" + tenant: true}}
	var logs bytes.Buffer
	var got *http.Request
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(http.StatusAccepted)
	})
	h := stripForwardedIdentity(audit(slog.New(slog.NewJSONHandler(&logs, nil)), []routers.Router{routes})(
		requireSessionOrClient(sessions, routes, newJWKSCache(jwksSrv.URL, clock.Real{}), clock.Real{}, testIssuer, testAudience, newFakeRateLimiter())(backend)))
	token := func(env, session, user string) string {
		o := defaultTokenOpts("kid-1")
		o.clientID, o.tenantID, o.scope, o.environment, o.ipAllowlist = "client-7", tenant, "sms:send", env, ""
		o.extra = map[string]string{"sid": session, "uid": user, "via": "explorer"}
		return signTestToken(t, priv, o)
	}
	do := func(auth string, extra map[string]string) *httptest.ResponseRecorder {
		got = nil
		logs.Reset()
		req := httptest.NewRequest(http.MethodPost, "/v1/messaging/tenants/"+tenant+"/messages", strings.NewReader(`{}`))
		req.RemoteAddr = "203.0.113.9:4000"
		req.Header.Set("Authorization", "Bearer "+auth)
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("a live session's token runs as its sandbox client, marked with the user", func(t *testing.T) {
		rec := do(token("sandbox", "session-1", "user-1"), map[string]string{headerExplorerUserID: "spoofed"})
		if rec.Code != http.StatusAccepted || got == nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		if got.Header.Get(headerClientID) != "client-7" || got.Header.Get(headerEnvironment) != "sandbox" ||
			got.Header.Get(headerExplorerUserID) != "user-1" || got.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %v", got.Header)
		}
		line := logs.String()
		if !strings.Contains(line, `"client_id":"client-7"`) || !strings.Contains(line, `"via":"explorer"`) || !strings.Contains(line, `"explorer_user_id":"user-1"`) {
			t.Fatalf("audit line %s", line)
		}
	})
	t.Run("an ordinary client's call says nothing of the explorer, and spoofed marks are dropped", func(t *testing.T) {
		o := defaultTokenOpts("kid-1")
		o.clientID, o.tenantID, o.scope, o.ipAllowlist = "client-8", tenant, "sms:send", ""
		rec := do(signTestToken(t, priv, o), map[string]string{headerExplorerUserID: "spoofed"})
		if rec.Code != http.StatusAccepted || got.Header.Get(headerExplorerUserID) != "" {
			t.Fatalf("status %d, explorer user %q", rec.Code, got.Header.Get(headerExplorerUserID))
		}
		if !strings.Contains(logs.String(), `"client_id":"client-8"`) || strings.Contains(logs.String(), "explorer") {
			t.Fatalf("audit line %s", logs.String())
		}
	})
	for name, c := range map[string]struct {
		tok  string
		code string
	}{
		"a signed-out session":   {token("sandbox", "session-2", "user-1"), "AUTH-4010"},
		"another user's session": {token("sandbox", "session-1", "user-2"), "AUTH-4010"},
		"no session at all":      {token("sandbox", "", ""), "AUTH-4010"},
		"a live client":          {token("live", "session-1", "user-1"), "AUTH-4016"},
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			rec := do(c.tok, nil)
			if rec.Code/100 != 4 || !strings.Contains(rec.Body.String(), c.code) || got != nil {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
		})
	}
	t.Run("identity unreachable fails closed", func(t *testing.T) {
		sessions.err = errors.New("identity down")
		defer func() { sessions.err = nil }()
		if rec := do(token("sandbox", "session-1", "user-1"), nil); rec.Code != http.StatusUnauthorized || got != nil {
			t.Fatalf("status %d", rec.Code)
		}
	})
	t.Run("a resolver that can't check sessions refuses explorer tokens", func(t *testing.T) {
		plain := stripForwardedIdentity(requireSessionOrClient(mapSessions{}, routes, newJWKSCache(jwksSrv.URL, clock.Real{}), clock.Real{}, testIssuer, testAudience, newFakeRateLimiter())(backend))
		got = nil
		req := httptest.NewRequest(http.MethodPost, "/v1/messaging/tenants/"+tenant+"/messages", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token("sandbox", "session-1", "user-1"))
		rec := httptest.NewRecorder()
		plain.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || got != nil {
			t.Fatalf("status %d", rec.Code)
		}
	})
}

// TestConfig_CORSOriginsFromTheEnvironment: GATEWAY_CORS_ORIGINS is a
// comma-separated list.
func TestConfig_CORSOriginsFromTheEnvironment(t *testing.T) {
	for k, v := range map[string]string{
		"GATEWAY_IDENTITY_BASE_URL": "http://i", "GATEWAY_ACCOUNTS_BASE_URL": "http://a", "GATEWAY_LEDGER_BASE_URL": "http://l",
		"GATEWAY_PAYMENTS_BASE_URL": "http://p", "GATEWAY_WEBHOOKS_BASE_URL": "http://w", "GATEWAY_CONTACTS_BASE_URL": "http://c",
		"GATEWAY_MESSAGING_BASE_URL": "http://m", "GATEWAY_REDIS_URL": "redis://r", "GATEWAY_IDENTITY_GRPC_ADDR": "i:1",
		"GATEWAY_CORS_ORIGINS": "https://portal.example.test,http://localhost:5173",
	} {
		t.Setenv(k, v)
	}
	cfg, err := config.Load[Config]()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.CORSOrigins) != 2 || cfg.CORSOrigins[0] != "https://portal.example.test" || cfg.CORSOrigins[1] != "http://localhost:5173" {
		t.Fatalf("origins %q", cfg.CORSOrigins)
	}
}
