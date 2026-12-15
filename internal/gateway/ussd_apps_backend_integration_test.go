//go:build integration

package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// TestGatewayBackends_USSDApps: ussd's apps API (task 11.4) reaches ussd
// with a dashboard session's user or an API client named by its token,
// the token's scopes checked against the operation's, validated against
// ussd's spec; the gateways' route beside it stays out of that chain.
func TestGatewayBackends_USSDApps(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := newTestJWKSServer(t, "kid-1", pub)
	identity := &recordingBackend{}
	identity.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jwks.json" {
			resp, err := http.Get(jwks.URL) //nolint:gosec,noctx // the test's own JWKS server
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.Copy(w, resp.Body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(identity.Close)
	accounts, ussd := newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	root := repoRoot(t)
	backendsConfig = func(c *Config) {
		c.USSDBaseURL = ussd.URL
		c.USSDOpenAPIPath = filepath.Join(root, "docs/api/ussd.yaml")
		c.USSDRateLimit = 100
	}
	gw := newBackendsGateway(t, identity, accounts, sessions)
	backendsConfig = nil

	tenant := "0193a5f2-0000-7000-8000-000000000001"
	apps := "/v1/ussd/tenants/" + tenant + "/apps"
	app := map[string]any{"name": "Balance", "mode": "menu", "default_message": "Sorry, try later."}
	token := func(scope string) string {
		o := defaultTokenOpts("kid-1")
		o.clientID, o.tenantID, o.scope, o.environment, o.ipAllowlist = "client-9", tenant, scope, "sandbox", "192.0.2.0/24"
		return signTestToken(t, priv, o)
	}
	bearer := func(tok string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok, "Idempotency-Key": uuid.NewString(), headerUserID: "spoofed"}
	}

	t.Run("a session reaches ussd with its user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodGet, apps+"?environment=live", map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status != http.StatusOK {
			t.Fatalf("got %d", status)
		}
		req := ussd.last(t)
		if req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded user %q auth %q", req.Header.Get(headerUserID), req.Header.Get("Authorization"))
		}
	})
	t.Run("ussd:manage creates as the client, in its environment", func(t *testing.T) {
		status, got := send(t, gw, http.MethodPost, apps, bearer(token("ussd:manage")), app)
		if status != http.StatusOK {
			t.Fatalf("%d %v", status, got)
		}
		req := ussd.last(t)
		if req.Header.Get(headerClientID) != "client-9" || req.Header.Get(headerTenantID) != tenant ||
			req.Header.Get(headerEnvironment) != "sandbox" || req.Header.Get(headerUserID) != "" {
			t.Fatalf("forwarded client %q tenant %q env %q user %q", req.Header.Get(headerClientID),
				req.Header.Get(headerTenantID), req.Header.Get(headerEnvironment), req.Header.Get(headerUserID))
		}
	})
	t.Run("a write with only ussd:read is AUTH-4014, never reaching ussd", func(t *testing.T) {
		before := ussd.count()
		status, got := send(t, gw, http.MethodPost, apps, bearer(token("ussd:read")), app)
		if status != http.StatusForbidden || got["code"] != "AUTH-4014" || ussd.count() != before {
			t.Fatalf("%d %v", status, got)
		}
	})
	t.Run("no session and no token is refused before ussd", func(t *testing.T) {
		before := ussd.count()
		status, _ := send(t, gw, http.MethodGet, apps, nil, nil)
		if status != http.StatusUnauthorized || ussd.count() != before {
			t.Fatalf("got %d", status)
		}
	})
	t.Run("validated against ussd's spec", func(t *testing.T) {
		before := ussd.count()
		for _, bad := range []map[string]any{
			{"name": "Balance", "mode": "ivr", "default_message": "x"},
			{"name": "Balance", "mode": "menu"},
			{"name": "Balance", "mode": "menu", "default_message": "x", "colour": "red"},
		} {
			status, got := send(t, gw, http.MethodPost, apps, bearer(token("ussd:manage")), bad)
			if status != http.StatusBadRequest || got["code"] != "VAL-4000" || ussd.count() != before {
				t.Fatalf("%v: got %d %v, want 400 VAL-4000 before ussd", bad, status, got)
			}
		}
		draft := apps + "/uap_0193b1d2-4e5f-7a60-8b71-c2d3e4f5a801/draft"
		status, got := send(t, gw, http.MethodPut, draft, bearer(token("ussd:manage")),
			map[string]any{"menu": map[string]any{"start": "a", "nodes": map[string]any{"a": map[string]any{"kind": "ivr"}}}})
		if status != http.StatusBadRequest || got["code"] != "VAL-4000" || ussd.count() != before {
			t.Fatalf("a node of no kind: got %d %v", status, got)
		}
	})
	t.Run("never falls through to identity", func(t *testing.T) {
		if identity.count() != 0 {
			t.Fatalf("identity got %d requests", identity.count())
		}
	})
}
