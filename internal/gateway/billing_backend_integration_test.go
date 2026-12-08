//go:build integration

package gateway

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// TestGatewayBackends_Billing: /v1/billing reaches billing with the
// session's user when it's configured, validated against billing's spec
// (task 9.2); without it, billing's paths are never proxied anywhere.
func TestGatewayBackends_Billing(t *testing.T) {
	identity, accounts, billing := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	root := repoRoot(t)
	backendsConfig = func(c *Config) {
		c.BillingBaseURL = billing.URL
		c.BillingOpenAPIPath = filepath.Join(root, "docs/api/billing.yaml")
	}
	gw := newBackendsGateway(t, identity, accounts, sessions)
	backendsConfig = nil
	tenant := uuid.NewString()
	profile := "/v1/billing/tenants/" + tenant + "/profile"

	t.Run("a profile read reaches billing with the session's user, not the token or a spoofed user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodGet, profile,
			map[string]string{"Authorization": "Bearer sess_good", headerUserID: "33333333-3333-3333-3333-333333333333"}, nil)
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := billing.last(t)
		if req.URL.Path != profile || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" ||
			req.Header.Get(headerSessionID) != "11111111-1111-1111-1111-111111111111" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %s user %q session %q auth %q", req.URL.Path, req.Header.Get(headerUserID),
				req.Header.Get(headerSessionID), req.Header.Get("Authorization"))
		}
	})
	t.Run("no session is 401 and never reaches billing", func(t *testing.T) {
		before := billing.count()
		status, body := send(t, gw, http.MethodGet, profile, nil, nil)
		if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || billing.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("validated against billing's spec", func(t *testing.T) {
		before := billing.count()
		for _, bad := range []map[string]any{{"billing_day": 29}, {"colour": "blue"}, {}} {
			status, body := send(t, gw, http.MethodPatch, profile,
				map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": uuid.NewString()}, bad)
			if status != http.StatusBadRequest || body["code"] != "VAL-4000" || billing.count() != before {
				t.Fatalf("%v: got %d %v, want 400 VAL-4000 before billing", bad, status, body)
			}
		}
	})
	t.Run("a write without an Idempotency-Key is refused at the edge", func(t *testing.T) {
		before := billing.count()
		status, _ := send(t, gw, http.MethodPost, "/v1/billing/tenants/"+tenant+"/subscriptions",
			map[string]string{"Authorization": "Bearer sess_good"}, map[string]any{"kind": "recurring_topup", "amount_minor": 100})
		if status != http.StatusBadRequest || billing.count() != before {
			t.Fatalf("got %d", status)
		}
	})
	t.Run("billing paths never fall through to identity", func(t *testing.T) {
		before := identity.count()
		send(t, gw, http.MethodGet, profile, map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if identity.count() != before {
			t.Fatal("a billing path reached identity")
		}
	})

	t.Run("not configured: never proxied", func(t *testing.T) {
		identity2, accounts2 := newRecordingBackend(t), newRecordingBackend(t)
		gw2 := newBackendsGateway(t, identity2, accounts2, sessions)
		status, _ := send(t, gw2, http.MethodGet, profile, map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status == http.StatusOK || identity2.count() != 0 || accounts2.count() != 0 {
			t.Fatalf("got %d; identity %d, accounts %d requests", status, identity2.count(), accounts2.count())
		}
	})
}
