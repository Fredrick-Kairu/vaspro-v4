package adapters_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// kePack is the real KE pack, for its USSD block.
func kePack(t *testing.T) *packs.USSD {
	t.Helper()
	p, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return p.USSD
}

func vasproGateway(t *testing.T) adapters.Gateway {
	t.Helper()
	g, err := adapters.NewGateway("vaspro", kePack(t))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// stepForm is a step as the gateway is assumed to send it (OQ-60).
func stepForm() url.Values {
	return url.Values{
		"sessionId": {"ATUid_test_0001"}, "serviceCode": {"*999*12#"}, "phoneNumber": {"+254700000001"},
		"networkCode": {"63902"}, "text": {""},
	}
}

func endForm(status string) url.Values {
	f := stepForm()
	f.Del("text")
	f.Set("status", status)
	f.Set("input", "250")
	return f
}

func post(form url.Values) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func TestNewGateway(t *testing.T) {
	u := kePack(t)
	if g, err := adapters.NewGateway("vaspro", u); err != nil || g.Name() != "vaspro" {
		t.Fatalf("vaspro: %v, %v", g, err)
	}
	if _, err := adapters.NewGateway("africastalking", u); err == nil {
		t.Error("a gateway with no adapter was built")
	}
	without := *u
	without.Gateways = nil
	if _, err := adapters.NewGateway("vaspro", &without); err == nil {
		t.Error("a gateway the pack doesn't list was built")
	}
	if _, err := adapters.NewGateway("vaspro", nil); err == nil {
		t.Error("a gateway was built for a country without USSD")
	}
}

// TestVASPROGateway_Parse: a request in the engine's terms (task 11.2):
// a step, or the gateway's end notice and how it ended; the network from
// the request through the pack; anything it can't read refused.
func TestVASPROGateway_Parse(t *testing.T) {
	g := vasproGateway(t)

	t.Run("a step", func(t *testing.T) {
		f := stepForm()
		f.Set("text", "1*250")
		got, err := g.Parse(post(f))
		if err != nil {
			t.Fatal(err)
		}
		want := adapters.GatewayRequest{SessionID: "ATUid_test_0001", Code: "*999*12#", MSISDN: "254700000001",
			Network: "SAFARICOM", GatewayNetwork: "63902", Text: "1*250"}
		if got != want {
			t.Fatalf("got %+v\nwant %+v", got, want)
		}
	})

	t.Run("the network from the request", func(t *testing.T) {
		for code, want := range map[string]string{"63902": "SAFARICOM", "63903": "AIRTEL_KE", "63907": "TELKOM_KE"} {
			f := stepForm()
			f.Set("networkCode", code)
			got, err := g.Parse(post(f))
			if err != nil || got.Network != want {
				t.Errorf("networkCode %s: %q, %v; want %s", code, got.Network, err, want)
			}
		}
	})

	t.Run("an unknown network is read, not refused", func(t *testing.T) {
		// The caller answers it with END and the unavailable message (OQ-60's answer).
		f := stepForm()
		f.Set("networkCode", "63905")
		got, err := g.Parse(post(f))
		if err != nil || got.Network != "" || got.GatewayNetwork != "63905" || got.SessionID == "" {
			t.Fatalf("got %+v, %v; want no network, the gateway's code kept", got, err)
		}
	})

	t.Run("the number without its plus", func(t *testing.T) {
		f := stepForm()
		f.Set("phoneNumber", "254700000002")
		if got, err := g.Parse(post(f)); err != nil || got.MSISDN != "254700000002" {
			t.Fatalf("got %q, %v", got.MSISDN, err)
		}
	})

	t.Run("end notices", func(t *testing.T) {
		for status, want := range map[string]domain.Event{
			"Success":    "", // the app's END already ended it: only an acknowledgement
			"Incomplete": domain.EventUserCancel,
			"Failed":     domain.EventNetworkEnd,
		} {
			got, err := g.Parse(post(endForm(status)))
			if err != nil || !got.Ended || got.EndEvent != want || got.SessionID != "ATUid_test_0001" || got.Network != "SAFARICOM" {
				t.Errorf("%s: %+v, %v; want ended with %q", status, got, err, want)
			}
		}
	})

	refused := map[string]*http.Request{
		"an unknown end status": post(endForm("Abandoned")),
		"an end with no status": post(endForm("")),
		"a step with no text":   post(func() url.Values { f := stepForm(); f.Del("text"); return f }()),
		"no session ID":         post(func() url.Values { f := stepForm(); f.Del("sessionId"); return f }()),
		"the session ID in the query": func() *http.Request {
			f := stepForm()
			f.Del("sessionId")
			r := post(f)
			r.URL.RawQuery = "sessionId=ATUid_test_0001"
			return r
		}(),
		"a session ID with spaces": post(func() url.Values { f := stepForm(); f.Set("sessionId", "a b"); return f }()),
		"a long session ID":        post(func() url.Values { f := stepForm(); f.Set("sessionId", strings.Repeat("a", 101)); return f }()),
		"no network":               post(func() url.Values { f := stepForm(); f.Del("networkCode"); return f }()),
		"a code without a hash":    post(func() url.Values { f := stepForm(); f.Set("serviceCode", "*999*12"); return f }()),
		"a code with letters":      post(func() url.Values { f := stepForm(); f.Set("serviceCode", "*999*a#"); return f }()),
		"no number":                post(func() url.Values { f := stepForm(); f.Del("phoneNumber"); return f }()),
		"a number with letters":    post(func() url.Values { f := stepForm(); f.Set("phoneNumber", "2547000000x1"); return f }()),
		"a short number":           post(func() url.Values { f := stepForm(); f.Set("phoneNumber", "25470"); return f }()),
		"a field twice":            post(func() url.Values { f := stepForm(); f.Add("sessionId", "other"); return f }()),
		"JSON, not a form": func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", strings.NewReader(`{"sessionId":"x"}`))
			r.Header.Set("Content-Type", "application/json")
			return r
		}(),
		"a body over 8 KiB": post(func() url.Values { f := stepForm(); f.Set("text", strings.Repeat("1", 8<<10)); return f }()),
		"a form sent as JSON": func() *http.Request {
			r := post(stepForm())
			r.Header.Set("Content-Type", "application/json")
			return r
		}(),
		"a form with no content type": func() *http.Request {
			r := post(stepForm())
			r.Header.Del("Content-Type")
			return r
		}(),
		"the fields in the query only": func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro?"+stepForm().Encode(), strings.NewReader(""))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r
		}(),
	}
	for name, r := range refused {
		if got, err := g.Parse(r); !errors.Is(err, adapters.ErrMalformed) {
			t.Errorf("%s: %+v, %v; want ErrMalformed", name, got, err)
		}
	}
}

// TestVASPROGateway_Input: the user's input at a step, from the gateway's
// text (every input so far, joined by *) and the previous step's.
func TestVASPROGateway_Input(t *testing.T) {
	g := vasproGateway(t)
	for _, c := range []struct {
		name, prev, text, input string
		repeat                  bool
	}{
		{"the first input", "", "1", "1", false},
		{"a later input", "1", "1*250", "250", false},
		{"an input with a star", "1", "1*12*3", "12*3", false},
		{"an empty input", "1", "1*", "", false},
		{"the start again", "", "", "", true},
		{"a step again", "1*250", "1*250", "", true},
	} {
		input, repeat, err := g.Input(c.prev, c.text)
		if err != nil || input != c.input || repeat != c.repeat {
			t.Errorf("%s: %q, %v, %v; want %q, %v", c.name, input, repeat, err, c.input, c.repeat)
		}
	}
	for name, c := range map[string][2]string{
		"text that doesn't extend the last": {"1*250", "2*250*9"},
		"text shorter than the last":        {"1*250", "1"},
		"an extension without its star":     {"1", "12"},
	} {
		if _, _, err := g.Input(c[0], c[1]); !errors.Is(err, adapters.ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", name, err)
		}
	}
}

// TestVASPROGateway_Write: the answer with its marker, and the end
// notice's acknowledgement.
func TestVASPROGateway_Write(t *testing.T) {
	g := vasproGateway(t)
	for _, c := range []struct {
		name   string
		answer adapters.Answer
		body   string
	}{
		{"continue", adapters.Answer{Continue: true, Screen: "Welcome\n1. Balance"}, "CON Welcome\n1. Balance"},
		{"end", adapters.Answer{Screen: "Thank you"}, "END Thank you"},
		{"end with nothing to show", adapters.Answer{}, "END "},
	} {
		w := httptest.NewRecorder()
		if err := g.Write(w, c.answer); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if w.Code != http.StatusOK || w.Body.String() != c.body || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s: %d %q %q", c.name, w.Code, w.Header().Get("Content-Type"), w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	if err := g.Write(w, adapters.Answer{Continue: true}); err == nil || w.Body.Len() != 0 {
		t.Errorf("a continue with no screen was written: %q, %v", w.Body.String(), err)
	}
	w = httptest.NewRecorder()
	g.Ack(w)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("ack: %d %q", w.Code, w.Body.String())
	}
}

const (
	secretA = "test-gateway-secret-aaaaaaaaaaaaaaaa"
	secretB = "test-gateway-secret-bbbbbbbbbbbbbbbb"
)

func TestNewGatewayAuth(t *testing.T) {
	cidrs := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	for name, c := range map[string]adapters.GatewayAuthConfig{
		"a secret":         {Secrets: []string{secretA}},
		"two secrets":      {Secrets: []string{secretA, secretB}},
		"CIDRs":            {CIDRs: cidrs},
		"a secret and IPs": {Secrets: []string{secretA}, CIDRs: cidrs},
	} {
		if _, err := adapters.NewGatewayAuth("vaspro", c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]adapters.GatewayAuthConfig{
		"neither":         {},
		"three secrets":   {Secrets: []string{secretA, secretB, secretA + "c"}},
		"a short secret":  {Secrets: []string{"short"}},
		"an empty secret": {Secrets: []string{secretA, ""}},
		"an invalid CIDR": {CIDRs: []netip.Prefix{{}}},
	} {
		if _, err := adapters.NewGatewayAuth("vaspro", c); err == nil {
			t.Errorf("%s: accepted; the route would be open or misconfigured", name)
		}
	}
}

// TestGatewayAuth_Allow: the secret in the path or a header, either of two
// (rotation); the caller's IP as the gateway service saw it; every check
// configured must pass.
func TestGatewayAuth_Allow(t *testing.T) {
	req := func(header, ip string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", nil)
		r.RemoteAddr = "203.0.113.9:5000" // the proxy's own address: never the caller's
		if header != "" {
			r.Header.Set(adapters.HeaderGatewayToken, header)
		}
		if ip != "" {
			r.Header.Set(adapters.HeaderClientIP, ip)
		}
		return r
	}
	secrets, _ := adapters.NewGatewayAuth("vaspro", adapters.GatewayAuthConfig{Secrets: []string{secretA, secretB}})
	ips, _ := adapters.NewGatewayAuth("vaspro", adapters.GatewayAuthConfig{CIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	both, _ := adapters.NewGatewayAuth("vaspro", adapters.GatewayAuthConfig{Secrets: []string{secretA}, CIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})

	for _, c := range []struct {
		name      string
		auth      *adapters.GatewayAuth
		r         *http.Request
		pathToken string
		want      bool
	}{
		{"the secret in the path", secrets, req("", ""), secretA, true},
		{"the secret in a header", secrets, req(secretA, ""), "", true},
		{"the second secret", secrets, req("", ""), secretB, true},
		{"the same secret in both", secrets, req(secretA, ""), secretA, true},
		{"no secret", secrets, req("", ""), "", false},
		{"a wrong secret", secrets, req("", ""), secretA + "x", false},
		{"a prefix of the secret", secrets, req("", ""), secretA[:20], false},
		{"a wrong header beside a right path", secrets, req("wrong", ""), secretA, false},
		{"both secrets, one in each (rotation)", secrets, req(secretB, ""), secretA, true},
		{"an allowed IP", ips, req("", "192.0.2.10"), "", true},
		{"an IP outside", ips, req("", "198.51.100.1"), "", false},
		{"no IP header (RemoteAddr isn't trusted)", ips, req("", ""), "", false},
		{"a malformed IP", ips, req("", "192.0.2"), "", false},
		{"both, both right", both, req("", "192.0.2.10"), secretA, true},
		{"both, the IP wrong", both, req("", "198.51.100.1"), secretA, false},
		{"both, no secret", both, req("", "192.0.2.10"), "", false},
	} {
		if got := c.auth.Allow(c.r, c.pathToken); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestVASPROGateway_Rewrite: a forward node's request is the gateway's
// own, byte for byte, but text (task 11.4): the forwarded app sees the
// session as if it started at the forward.
func TestVASPROGateway_Rewrite(t *testing.T) {
	g := vasproGateway(t)
	body := []byte("sessionId=ATUid_test_0001&serviceCode=%2A999%2A12%23&phoneNumber=%2B254700000001&networkCode=63902&text=3%2A1%2A250")
	for _, c := range []struct{ text, want string }{
		{"", "sessionId=ATUid_test_0001&serviceCode=%2A999%2A12%23&phoneNumber=%2B254700000001&networkCode=63902&text="},
		{"1*250", "sessionId=ATUid_test_0001&serviceCode=%2A999%2A12%23&phoneNumber=%2B254700000001&networkCode=63902&text=1%2A250"},
		{"a b&c=d", "sessionId=ATUid_test_0001&serviceCode=%2A999%2A12%23&phoneNumber=%2B254700000001&networkCode=63902&text=a+b%26c%3Dd"},
	} {
		got, err := g.Rewrite(body, c.text)
		if err != nil || string(got) != c.want {
			t.Errorf("text %q: %s, %v; want %s", c.text, got, err, c.want)
		}
		if f, _ := url.ParseQuery(string(got)); f.Get("text") != c.text {
			t.Errorf("text %q reads back as %q", c.text, f.Get("text"))
		}
	}
	// The other fields' bytes are kept, whatever their order or escaping.
	odd := []byte("text=1&phoneNumber=+254700000001&sessionId=ATUid_test_0001&networkCode=63902&serviceCode=*999*12%23")
	if got, err := g.Rewrite(odd, "9"); err != nil || string(got) != "text=9&phoneNumber=+254700000001&sessionId=ATUid_test_0001&networkCode=63902&serviceCode=*999*12%23" {
		t.Errorf("order and escaping: %s, %v", got, err)
	}
	for name, bad := range map[string]string{
		"no text":    "sessionId=a&serviceCode=%2A1%23",
		"text twice": "text=1&text=2",
		"not a form": "text=%zz",
	} {
		if _, err := g.Rewrite([]byte(bad), "1"); !errors.Is(err, adapters.ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", name, err)
		}
	}
}
