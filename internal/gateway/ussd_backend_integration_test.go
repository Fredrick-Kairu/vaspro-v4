//go:build integration

package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// TestGatewayBackends_USSD: the USSD gateway's route (task 11.5) reaches
// ussd with no session and no Idempotency-Key (ussd authenticates the
// gateway), with the caller's address as the gateway saw it, validated
// against ussd's spec and limited per address by its own limit, not the
// clients' 1,200 a minute.
func TestGatewayBackends_USSD(t *testing.T) {
	identity, accounts, ussd := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	root := repoRoot(t)
	backendsConfig = func(c *Config) {
		c.USSDBaseURL = ussd.URL
		c.USSDOpenAPIPath = filepath.Join(root, "docs/api/ussd.yaml")
		c.USSDRateLimit = 3
	}
	gw := newBackendsGateway(t, identity, accounts, fakeSessions{})
	backendsConfig = nil

	step := url.Values{"sessionId": {"ATUid_1"}, "serviceCode": {"*309*12#"}, "phoneNumber": {"+254700000001"},
		"networkCode": {"63902"}, "text": {""}}.Encode()
	post := func(path, ctype, body, from string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", ctype)
		r.RemoteAddr = from + ":4000"
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		gw.ServeHTTP(w, r)
		return w
	}
	form := "application/x-www-form-urlencoded"

	t.Run("a step reaches ussd with the caller's address, a spoofed one dropped", func(t *testing.T) {
		w := post("/v1/ussd/gateway/vaspro", form, step, "192.0.2.10", map[string]string{headerClientIP: "10.0.0.1"})
		if w.Code != http.StatusOK {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
		req := ussd.last(t)
		if req.URL.Path != "/v1/ussd/gateway/vaspro" || req.Header.Get(headerClientIP) != "192.0.2.10" {
			t.Fatalf("forwarded %s from %q", req.URL.Path, req.Header.Get(headerClientIP))
		}
		if w := post("/v1/ussd/gateway/vaspro/the-path-token", form, step, "192.0.2.11", nil); w.Code != http.StatusOK ||
			ussd.last(t).URL.Path != "/v1/ussd/gateway/vaspro/the-path-token" {
			t.Fatalf("the path token's route: %d", w.Code)
		}
	})
	t.Run("validated against ussd's spec", func(t *testing.T) {
		before := ussd.count()
		if w := post("/v1/ussd/gateway/vaspro", "application/json", `{"sessionId":"x"}`, "192.0.2.12", nil); w.Code != http.StatusBadRequest || ussd.count() != before {
			t.Fatalf("JSON: %d %s", w.Code, w.Body.String())
		}
		if w := post("/v1/ussd/gateway/Not-A-Gateway", form, step, "192.0.2.12", nil); w.Code != http.StatusBadRequest || ussd.count() != before {
			t.Fatalf("a gateway name the spec refuses: %d", w.Code)
		}
	})
	t.Run("its own limit per address", func(t *testing.T) {
		// The clients' counter for the same address isn't the gateway's.
		for range 2 {
			post("/v1/accounts/me", "application/json", "{}", "192.0.2.20", nil)
		}
		for i := range 3 {
			if w := post("/v1/ussd/gateway/vaspro", form, step, "192.0.2.20", nil); w.Code != http.StatusOK {
				t.Fatalf("request %d: %d", i, w.Code)
			}
		}
		before := ussd.count()
		if w := post("/v1/ussd/gateway/vaspro", form, step, "192.0.2.20", nil); w.Code != http.StatusTooManyRequests || ussd.count() != before {
			t.Fatalf("over the limit: %d", w.Code)
		}
		if w := post("/v1/ussd/gateway/vaspro", form, step, "192.0.2.21", nil); w.Code != http.StatusOK {
			t.Fatalf("another address: %d", w.Code)
		}
	})
	t.Run("never falls through to identity", func(t *testing.T) {
		if identity.count() != 0 {
			t.Fatalf("identity got %d requests", identity.count())
		}
	})

	t.Run("not configured: never proxied", func(t *testing.T) {
		identity2, accounts2 := newRecordingBackend(t), newRecordingBackend(t)
		gw2 := newBackendsGateway(t, identity2, accounts2, fakeSessions{})
		r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", strings.NewReader(step))
		r.Header.Set("Content-Type", form)
		w := httptest.NewRecorder()
		gw2.ServeHTTP(w, r)
		if w.Code == http.StatusOK || identity2.count() != 0 || accounts2.count() != 0 {
			t.Fatalf("got %d", w.Code)
		}
	})
}
