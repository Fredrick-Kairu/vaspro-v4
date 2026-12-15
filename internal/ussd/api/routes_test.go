package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

const secret = "test-gateway-secret-aaaaaaaaaaaaaaaa"

// fakeService answers from a script and records the steps it got.
type fakeService struct {
	got    []app.Step
	result app.Result
	err    error
}

func (f *fakeService) Handle(_ context.Context, st app.Step) (app.Result, error) {
	f.got = append(f.got, st)
	return f.result, f.err
}

func newRouter(t *testing.T, svc *fakeService) http.Handler {
	t.Helper()
	p, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	gw, err := adapters.NewGateway("vaspro", p.USSD)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := adapters.NewGatewayAuth("vaspro", adapters.GatewayAuthConfig{Secrets: []string{secret}})
	if err != nil {
		t.Fatal(err)
	}
	return api.Routes(api.Server{GatewayHandler: &api.GatewayHandler{Service: svc, Gateways: map[string]api.GatewayRoute{"vaspro": {Adapter: gw, Auth: auth}}},
		AppsHandler: &api.AppsHandler{Apps: &fakeApps{}}}, slog.Default(), newMemIdem())
}

func stepBody() string {
	return url.Values{"sessionId": {"ATUid_1"}, "serviceCode": {"*309*12#"}, "phoneNumber": {"+254700000001"},
		"networkCode": {"63902"}, "text": {""}}.Encode()
}

func do(h http.Handler, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		r.Header.Set(adapters.HeaderGatewayToken, token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func problemCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return p.Code
}

// TestGatewayRoute: the gateway's route (task 11.5): authenticated, read
// by the gateway's adapter, answered in its format; the service sees the
// body exactly as sent.
func TestGatewayRoute(t *testing.T) {
	svc := &fakeService{result: app.Result{Answer: adapters.Answer{Continue: true, Screen: "Welcome"}}}
	h := newRouter(t, svc)

	w := do(h, "/v1/ussd/gateway/vaspro", stepBody(), secret)
	if w.Code != 200 || w.Body.String() != "CON Welcome" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("a step: %d %q", w.Code, w.Body.String())
	}
	if len(svc.got) != 1 || string(svc.got[0].Body) != stepBody() || svc.got[0].ContentType != "application/x-www-form-urlencoded" ||
		svc.got[0].Request.SessionID != "ATUid_1" || svc.got[0].Gateway.Name() != "vaspro" {
		t.Fatalf("the service got %+v", svc.got)
	}

	if w := do(h, "/v1/ussd/gateway/vaspro/"+secret, stepBody(), ""); w.Code != 200 || w.Body.String() != "CON Welcome" {
		t.Fatalf("the secret in the path: %d %q", w.Code, w.Body.String())
	}

	svc.result = app.Result{Ack: true}
	if w := do(h, "/v1/ussd/gateway/vaspro", stepBody(), secret); w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("an acknowledgement: %d %q", w.Code, w.Body.String())
	}
}

func TestGatewayRoute_Refusals(t *testing.T) {
	svc := &fakeService{}
	h := newRouter(t, svc)
	for _, c := range []struct {
		name, path, body, token string
		status                  int
		code                    string
	}{
		{"no secret", "/v1/ussd/gateway/vaspro", stepBody(), "", 401, "AUTH-4013"},
		{"a wrong secret", "/v1/ussd/gateway/vaspro", stepBody(), "wrong", 401, "AUTH-4013"},
		{"a wrong path secret", "/v1/ussd/gateway/vaspro/wrong", stepBody(), "", 401, "AUTH-4013"},
		{"an unknown gateway", "/v1/ussd/gateway/other", stepBody(), secret, 404, "VAL-4003"},
		{"a malformed step", "/v1/ussd/gateway/vaspro", "sessionId=x", secret, 400, "VAL-4000"},
		{"a body over 8 KiB", "/v1/ussd/gateway/vaspro", stepBody() + "&pad=" + strings.Repeat("a", 8<<10), secret, 400, "VAL-4000"},
	} {
		w := do(h, c.path, c.body, c.token)
		if w.Code != c.status || problemCode(t, w) != c.code {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
	}
	if len(svc.got) != 0 {
		t.Fatalf("the service was reached %d times", len(svc.got))
	}

	svc.err = errors.New("redis is down")
	if w := do(h, "/v1/ussd/gateway/vaspro", stepBody(), secret); w.Code != 500 || problemCode(t, w) != "SYS-9000" || strings.Contains(w.Body.String(), "redis") {
		t.Fatalf("v4's own failure: %d %s", w.Code, w.Body.String())
	}
	svc.err = adapters.ErrMalformed
	if w := do(h, "/v1/ussd/gateway/vaspro", stepBody(), secret); w.Code != 400 || problemCode(t, w) != "VAL-4000" {
		t.Fatalf("an input the session can't read: %d %s", w.Code, w.Body.String())
	}
}

// TestGatewayRoute_SourceAddress: an allow-listed gateway is checked on
// the address VASPRO's gateway service saw.
func TestGatewayRoute_SourceAddress(t *testing.T) {
	p, _ := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	gw, _ := adapters.NewGateway("vaspro", p.USSD)
	auth, _ := adapters.NewGatewayAuth("vaspro", adapters.GatewayAuthConfig{CIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	svc := &fakeService{result: app.Result{Answer: adapters.Answer{Screen: "Bye"}}}
	h := api.Routes(api.Server{GatewayHandler: &api.GatewayHandler{Service: svc, Gateways: map[string]api.GatewayRoute{"vaspro": {Adapter: gw, Auth: auth}}},
		AppsHandler: &api.AppsHandler{Apps: &fakeApps{}}}, slog.Default(), newMemIdem())
	for ip, want := range map[string]int{"192.0.2.7": 200, "198.51.100.1": 401, "": 401} {
		r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", strings.NewReader(stepBody()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if ip != "" {
			r.Header.Set(adapters.HeaderClientIP, ip)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body, _ := io.ReadAll(w.Body)
		if w.Code != want {
			t.Errorf("from %q: %d %s, want %d", ip, w.Code, body, want)
		}
	}
}
