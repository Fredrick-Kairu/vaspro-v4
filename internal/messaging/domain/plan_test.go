package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

func keRoutes(t *testing.T) routing.Table {
	t.Helper()
	ke, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	return ke
}

var senders = []string{"VASPRO"}

// TestPlanSMS: a number, sender and text become what a message is sent
// with, before anything is held (task 7.7).
func TestPlanSMS(t *testing.T) {
	p, err := domain.PlanSMS("0712000001", "vaspro", "Karibu café", senders, keRoutes(t))
	if err != nil {
		t.Fatal(err)
	}
	want := domain.Plan{
		Recipient: domain.Recipient{E164: "+254712000001", Network: "SAFARICOM"},
		Route:     routing.Route{V3Network: "SAFARICOM", NetworkRegex: 1, AlertType: "TRANSACTIONAL"},
		SenderID:  "VASPRO",
		Encoding:  domain.EncodingGSM7,
		Segments:  1,
	}
	if p != want {
		t.Fatalf("PlanSMS = %+v, want %+v", p, want)
	}
	if p, err := domain.PlanSMS("+254712000001", "VASPRO", strings.Repeat("ê", 71), senders, keRoutes(t)); err != nil || p.Encoding != domain.EncodingUCS2 || p.Segments != 2 {
		t.Fatalf("a long UCS-2 message: %+v, %v", p, err)
	}
}

// TestPlanSMS_Refusals: each refusal, and which one wins when several
// apply: the number, then its route, then the sender, then the text.
func TestPlanSMS_Refusals(t *testing.T) {
	const (
		good      = "0712000001"
		airtel    = "0733000001" // a placeholder in KE's routing table
		noNetwork = "254130000001"
	)
	cases := []struct {
		name, number, sender, text string
		err                        error
	}{
		{"not a number", "07120", "VASPRO", "hi", domain.ErrInvalidRecipient},
		{"no operator", noNetwork, "VASPRO", "hi", domain.ErrInvalidRecipient},
		{"a placeholder network", airtel, "VASPRO", "hi", domain.ErrNoRoute},
		{"a placeholder network is ROUTE_NOT_CONFIGURED", airtel, "VASPRO", "hi", routing.ErrRouteNotConfigured},
		{"a sender not in the pack", good, "OTHER", "hi", domain.ErrSenderNotAllowed},
		{"empty text", good, "VASPRO", "", domain.ErrInvalidText},
		{"16 segments", good, "VASPRO", strings.Repeat("a", 153*15+1), domain.ErrInvalidText},
		{"bad number before a bad route, sender and text", "07120", "OTHER", "", domain.ErrInvalidRecipient},
		{"a placeholder before a bad sender and text", airtel, "OTHER", "", domain.ErrNoRoute},
		{"a bad sender before bad text", good, "OTHER", "", domain.ErrSenderNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := domain.PlanSMS(tc.number, tc.sender, tc.text, senders, keRoutes(t))
			if !errors.Is(err, tc.err) {
				t.Fatalf("PlanSMS = %+v, %v; want %v", p, err, tc.err)
			}
		})
	}
}
