package routing_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

func TestKE(t *testing.T) {
	ke, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("Safaricom is configured", func(t *testing.T) {
		r, err := ke.For("SAFARICOM")
		if err != nil {
			t.Fatal(err)
		}
		if r != (routing.Route{V3Network: "SAFARICOM", NetworkRegex: 1, AlertType: "TRANSACTIONAL"}) {
			t.Fatalf("SAFARICOM = %+v", r)
		}
	})
	for _, n := range []msisdn.Network{"AIRTEL_KE", "TELKOM_KE", "EQUITEL"} {
		t.Run(string(n)+" is a placeholder, refused", func(t *testing.T) {
			if r, err := ke.For(n); !errors.Is(err, routing.ErrRouteNotConfigured) {
				t.Fatalf("For(%s) = %+v, %v; want ErrRouteNotConfigured", n, r, err)
			}
		})
	}
	for _, n := range []msisdn.Network{"UNKNOWN", "GHANA_TRX", "", "safaricom"} {
		t.Run("not in the table: "+string(n), func(t *testing.T) {
			if _, err := ke.For(n); !errors.Is(err, routing.ErrRouteNotConfigured) {
				t.Fatalf("For(%q) = %v; want ErrRouteNotConfigured", n, err)
			}
		})
	}
	if !strings.Contains(routing.ErrRouteNotConfigured.Error(), "ROUTE_NOT_CONFIGURED") {
		t.Fatalf("the error is %q; it names ROUTE_NOT_CONFIGURED", routing.ErrRouteNotConfigured)
	}
}

// TestKE_CoversEveryNetworkThePrefixTableGives: no number can reach a
// network the routing table has never heard of.
func TestKE_CoversEveryNetworkThePrefixTableGives(t *testing.T) {
	ke, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	networks, err := msisdn.KENetworks()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range networks {
		if !ke.Has(n) {
			t.Errorf("%s has no entry, not even a placeholder", n)
		}
	}
}

func TestParse_Refusals(t *testing.T) {
	cases := map[string]string{
		"not JSON":                   `{`,
		"no networks":                `{"networks":[]}`,
		"a network twice":            `{"networks":[{"network":"A","v3_network":"A","network_regex":1,"alert_type":"TRANSACTIONAL"},{"network":"A","v3_network":"A","network_regex":1,"alert_type":"TRANSACTIONAL"}]}`,
		"configured with regex 0":    `{"networks":[{"network":"A","v3_network":"A","network_regex":0,"alert_type":"TRANSACTIONAL"}]}`,
		"configured with no alert":   `{"networks":[{"network":"A","v3_network":"A","network_regex":1,"alert_type":""}]}`,
		"an unknown alert type":      `{"networks":[{"network":"A","v3_network":"A","network_regex":1,"alert_type":"mo"}]}`,
		"a placeholder with a regex": `{"networks":[{"network":"A","v3_network":"A","network_regex":2,"alert_type":"","placeholder":true}]}`,
		"no v3 network":              `{"networks":[{"network":"A","v3_network":"","network_regex":1,"alert_type":"TRANSACTIONAL"}]}`,
		"an unknown field":           `{"networks":[{"network":"A","v3_network":"A","network_regex":1,"alert_type":"TRANSACTIONAL","smsc":"X"}]}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := routing.Parse([]byte(in)); err == nil {
				t.Fatalf("Parse accepted %s", in)
			}
		})
	}
	tab, err := routing.Parse([]byte(`{"networks":[{"network":"UK","v3_network":"UK_TRX","network_regex":2,"alert_type":"INTERNATIONAL"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if r, err := tab.For("UK"); err != nil || r.NetworkRegex != 2 || r.AlertType != "INTERNATIONAL" || r.V3Network != "UK_TRX" {
		t.Fatalf("For(UK) = %+v, %v", r, err)
	}
}

func TestKE_ConfiguredLeavesOutPlaceholders(t *testing.T) {
	ke, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(ke.Configured()); got != "[SAFARICOM]" {
		t.Fatalf("configured %s", got)
	}
}
