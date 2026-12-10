//go:build integration

package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestGatewayBackends_Applications: /v1/applications reaches applications
// when it's configured (task 10.2), with a dashboard session's user or an
// API client named by its token, the token's scopes checked against the
// operation's; validated against applications' spec; and, unconfigured,
// never proxied anywhere.
func TestGatewayBackends_Applications(t *testing.T) {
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
	accounts, applications := newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	root := repoRoot(t)
	backendsConfig = func(c *Config) {
		c.ApplicationsBaseURL = applications.URL
		c.ApplicationsOpenAPIPath = filepath.Join(root, "docs/api/applications.yaml")
	}
	gw := newBackendsGateway(t, identity, accounts, sessions)
	backendsConfig = nil

	tenant := "0193a5f2-0000-7000-8000-000000000001"
	list := "/v1/applications/tenants/" + tenant + "/applications"
	draft := map[string]any{"kind": "sender_id", "networks": []string{"SAFARICOM"}, "name": "ACME", "purpose": "Alerts"}
	token := func(scope string) string {
		o := defaultTokenOpts("kid-1")
		o.clientID, o.tenantID, o.scope, o.environment, o.ipAllowlist = "client-9", tenant, scope, "sandbox", "192.0.2.0/24"
		return signTestToken(t, priv, o)
	}
	bearer := func(tok string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok, "Idempotency-Key": uuid.NewString(), headerUserID: "spoofed"}
	}

	t.Run("a session reaches applications with its user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodGet, list, map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status != http.StatusOK {
			t.Fatalf("got %d", status)
		}
		req := applications.last(t)
		if req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded user %q auth %q", req.Header.Get(headerUserID), req.Header.Get("Authorization"))
		}
	})
	t.Run("applications:manage drafts as the client, in its environment", func(t *testing.T) {
		status, got := send(t, gw, http.MethodPost, list, bearer(token("applications:manage")), draft)
		if status != http.StatusOK {
			t.Fatalf("%d %v", status, got)
		}
		req := applications.last(t)
		if req.Header.Get(headerClientID) != "client-9" || req.Header.Get(headerTenantID) != tenant ||
			req.Header.Get(headerEnvironment) != "sandbox" || req.Header.Get(headerUserID) != "" {
			t.Fatalf("forwarded client %q tenant %q env %q user %q", req.Header.Get(headerClientID),
				req.Header.Get(headerTenantID), req.Header.Get(headerEnvironment), req.Header.Get(headerUserID))
		}
	})
	t.Run("a draft with only applications:read is AUTH-4014, never reaching applications", func(t *testing.T) {
		before := applications.count()
		status, got := send(t, gw, http.MethodPost, list, bearer(token("applications:read")), draft)
		if status != http.StatusForbidden || got["code"] != "AUTH-4014" || applications.count() != before {
			t.Fatalf("%d %v", status, got)
		}
	})
	t.Run("validated against applications' spec", func(t *testing.T) {
		before := applications.count()
		for _, bad := range []map[string]any{
			{"kind": "keyword", "networks": []string{"SAFARICOM"}, "purpose": "x"},
			{"kind": "sender_id", "networks": []string{}, "purpose": "x"},
			{"kind": "sender_id", "networks": []string{"SAFARICOM"}, "purpose": "x", "colour": "blue"},
			{"kind": "sender_id", "networks": []string{"SAFARICOM"}, "name": "ABCDEFGHIJKL", "purpose": "x"},
		} {
			status, got := send(t, gw, http.MethodPost, list,
				map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": uuid.NewString()}, bad)
			if status != http.StatusBadRequest || got["code"] != "VAL-4000" || applications.count() != before {
				t.Fatalf("%v: got %d %v, want 400 VAL-4000 before applications", bad, status, got)
			}
		}
	})
	t.Run("staff's queue takes a session, never an API client's token", func(t *testing.T) {
		queue := "/v1/applications/staff/queue"
		if status, _ := send(t, gw, http.MethodGet, queue, map[string]string{"Authorization": "Bearer sess_good"}, nil); status != http.StatusOK {
			t.Fatalf("a session: %d", status)
		}
		if req := applications.last(t); req.URL.Path != queue || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" {
			t.Fatalf("forwarded %s user %q", req.URL.Path, req.Header.Get(headerUserID))
		}
		before := applications.count()
		status, got := send(t, gw, http.MethodGet, queue, bearer(token("applications:read applications:manage")), nil)
		if status != http.StatusForbidden || got["code"] != "AUTH-4014" || applications.count() != before {
			t.Fatalf("a client token: %d %v", status, got)
		}
	})
	t.Run("the dashboard's notifications take a session, never an API client's token", func(t *testing.T) {
		notes := strings.TrimSuffix(list, "/applications") + "/notifications"
		if !strings.HasSuffix(notes, "/notifications") {
			t.Fatalf("path %s", notes)
		}
		if status, _ := send(t, gw, http.MethodGet, notes, map[string]string{"Authorization": "Bearer sess_good"}, nil); status != http.StatusOK {
			t.Fatalf("a session: %d", status)
		}
		before := applications.count()
		status, got := send(t, gw, http.MethodGet, notes, bearer(token("applications:read applications:manage")), nil)
		if status != http.StatusForbidden || got["code"] != "AUTH-4014" || applications.count() != before {
			t.Fatalf("a client token: %d %v", status, got)
		}
	})
	t.Run("an operator's results CSV reaches applications as sent", func(t *testing.T) {
		csv := "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,approved,SAF-1,\n"
		req := httptest.NewRequest(http.MethodPost, "/v1/applications/staff/batches/"+uuid.NewString()+"/results", strings.NewReader(csv))
		req.Header.Set("Content-Type", "text/csv")
		req.Header.Set("Authorization", "Bearer sess_good")
		req.Header.Set("Idempotency-Key", uuid.NewString())
		before := applications.count()
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || applications.count() != before+1 {
			t.Fatalf("got %d %s", rec.Code, rec.Body)
		}
		if got := applications.last(t); got.Header.Get("Content-Type") != "text/csv" {
			t.Fatalf("forwarded as %q", got.Header.Get("Content-Type"))
		}
	})
	t.Run("no credential is 401", func(t *testing.T) {
		before := applications.count()
		status, got := send(t, gw, http.MethodGet, list, nil, nil)
		if status != http.StatusUnauthorized || got["code"] != "AUTH-4010" || applications.count() != before {
			t.Fatalf("%d %v", status, got)
		}
	})
	t.Run("not configured: never proxied", func(t *testing.T) {
		identity2, accounts2 := newRecordingBackend(t), newRecordingBackend(t)
		gw2 := newBackendsGateway(t, identity2, accounts2, sessions)
		status, _ := send(t, gw2, http.MethodGet, list, map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status == http.StatusOK || accounts2.count() != 0 {
			t.Fatalf("got %d; accounts %d requests", status, accounts2.count())
		}
	})
}
