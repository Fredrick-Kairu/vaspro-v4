//go:build contract_provisional

package adapters_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	v3 "github.com/Fredrick-Kairu/vaspro-v4/internal/contract/v3"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// The VASPRO USSD gateway's samples in test/contract/v3/ussd (task 11.2).
// They're assumed (Africa's Talking's USSD shape) until OQ-60's captures
// replace them; the same tests then check the captures.

func sampleRequest(t *testing.T, rel string) *http.Request {
	t.Helper()
	s := v3.LoadRequest(t, rel)
	r := httptest.NewRequest(s.Method, s.Path, bytes.NewReader(s.Body))
	r.Header = s.Header.Clone()
	return r
}

func TestVASPROGateway_Samples(t *testing.T) {
	g := vasproGateway(t)
	base := adapters.GatewayRequest{SessionID: "ATUid_00000000000000000000000000000001", Code: "*999*12#",
		MSISDN: "254700000001", Network: "SAFARICOM", GatewayNetwork: "63902"}

	for _, c := range []struct {
		sample string
		want   func(adapters.GatewayRequest) adapters.GatewayRequest
	}{
		{"ussd/vaspro_gateway.start.form.txt", func(r adapters.GatewayRequest) adapters.GatewayRequest { return r }},
		{"ussd/vaspro_gateway.input.form.txt", func(r adapters.GatewayRequest) adapters.GatewayRequest { r.Text = "1*250"; return r }},
		{"ussd/vaspro_gateway.end.success.form.txt", func(r adapters.GatewayRequest) adapters.GatewayRequest { r.Ended = true; return r }},
		{"ussd/vaspro_gateway.end.incomplete.form.txt", func(r adapters.GatewayRequest) adapters.GatewayRequest {
			r.Ended, r.EndEvent = true, domain.EventUserCancel
			return r
		}},
		{"ussd/vaspro_gateway.end.failed.form.txt", func(r adapters.GatewayRequest) adapters.GatewayRequest {
			r.Ended, r.EndEvent = true, domain.EventNetworkEnd
			return r
		}},
	} {
		got, err := g.Parse(sampleRequest(t, c.sample))
		if want := c.want(base); err != nil || got != want {
			t.Errorf("%s: %+v, %v\nwant %+v", c.sample, got, err, want)
		}
	}

	input, repeat, err := g.Input("", "1")
	if err != nil || repeat || input != "1" {
		t.Fatalf("the first input: %q, %v, %v", input, repeat, err)
	}
	if input, _, err = g.Input("1", v3.LoadRequest(t, "ussd/vaspro_gateway.input.form.txt").Form.Get("text")); err != nil || input != "250" {
		t.Fatalf("the sample's input after 1: %q, %v", input, err)
	}

	for sample, a := range map[string]adapters.Answer{
		"ussd/vaspro_gateway.reply.continue.txt": {Continue: true, Screen: "Welcome\n1. Balance\n2. Pay"},
		"ussd/vaspro_gateway.reply.end.txt":      {Screen: "Thank you"},
	} {
		w := httptest.NewRecorder()
		if err := g.Write(w, a); err != nil {
			t.Fatal(err)
		}
		if want := v3.LoadText(t, sample); !bytes.Equal(w.Body.Bytes(), want) {
			t.Errorf("%s: wrote %q, want %q", sample, w.Body.Bytes(), want)
		}
	}
}

// TestVASPROGateway_RewriteSample: the input sample forwarded with the
// inputs after a forward node reads back as the same step but text.
func TestVASPROGateway_RewriteSample(t *testing.T) {
	g := vasproGateway(t)
	s := v3.LoadRequest(t, "ussd/vaspro_gateway.input.form.txt")
	body, err := g.Rewrite(s.Body, "250")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(s.Method, s.Path, bytes.NewReader(body))
	r.Header = s.Header.Clone()
	got, err := g.Parse(r)
	if err != nil || got.Text != "250" || got.SessionID != "ATUid_00000000000000000000000000000001" || got.Network != "SAFARICOM" {
		t.Fatalf("%+v, %v", got, err)
	}
}
