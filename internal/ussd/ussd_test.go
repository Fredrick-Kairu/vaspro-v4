package ussd_test

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd"
)

func validConfig() ussd.Config {
	return ussd.Config{
		PacksDir: "../../packs", Country: "KE", HTTPAddr: ":0",
		NumberHashKey:      base64.StdEncoding.EncodeToString([]byte(strings.Repeat("n", 32))),
		SecretsKMSKey:      base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))),
		VASPROSecrets:      []string{"test-gateway-secret-aaaaaaaaaaaaaaaa"},
		SweepInterval:      5 * time.Second,
		Grace:              10 * time.Minute,
		ReconcileInterval:  2 * time.Minute,
		StreamRetry:        5 * time.Second,
		HoldShare:          time.Second,
		LowBalanceInterval: time.Hour,
	}
}

// TestNew_Refusals: the service doesn't start with an open gateway route,
// a missing key or a country without USSD (task 11.5).
func TestNew_Refusals(t *testing.T) {
	if _, err := ussd.New(validConfig(), nil, nil, nil); err != nil {
		t.Fatalf("a valid config: %v", err)
	}
	cidrsOnly := validConfig()
	cidrsOnly.VASPROSecrets, cidrsOnly.VASPROCIDRs = nil, []string{"192.0.2.0/24", "198.51.100.7"}
	if _, err := ussd.New(cidrsOnly, nil, nil, nil); err != nil {
		t.Fatalf("CIDRs only: %v", err)
	}
	for name, change := range map[string]func(*ussd.Config){
		"a gateway with neither a secret nor CIDRs": func(c *ussd.Config) { c.VASPROSecrets = nil },
		"three secrets": func(c *ussd.Config) {
			c.VASPROSecrets = append(c.VASPROSecrets, c.VASPROSecrets[0]+"b", c.VASPROSecrets[0]+"c")
		},
		"a short secret":                func(c *ussd.Config) { c.VASPROSecrets = []string{"short"} },
		"no reconcile interval":         func(c *ussd.Config) { c.ReconcileInterval = 0 },
		"no stream retry":               func(c *ussd.Config) { c.StreamRetry = 0 },
		"a CIDR that isn't one":         func(c *ussd.Config) { c.VASPROCIDRs = []string{"not-an-address"} },
		"no number hash key":            func(c *ussd.Config) { c.NumberHashKey = "" },
		"a short number hash key":       func(c *ussd.Config) { c.NumberHashKey = base64.StdEncoding.EncodeToString([]byte("short")) },
		"a KMS key that isn't base64":   func(c *ussd.Config) { c.SecretsKMSKey = "%%%" },
		"a KMS key that isn't 32 bytes": func(c *ussd.Config) { c.SecretsKMSKey = base64.StdEncoding.EncodeToString([]byte("short")) },
		"a country without a pack":      func(c *ussd.Config) { c.Country = "ZZ" },
		"no sweep interval":             func(c *ussd.Config) { c.SweepInterval = 0 },
		"a grace shorter than a sweep":  func(c *ussd.Config) { c.Grace = time.Second },
		"no hold share":                 func(c *ussd.Config) { c.HoldShare = 0 },
		"a hold share past the budget":  func(c *ussd.Config) { c.HoldShare = time.Minute },
		"no low-balance interval":       func(c *ussd.Config) { c.LowBalanceInterval = 0 },
	} {
		c := validConfig()
		change(&c)
		if _, err := ussd.New(c, nil, nil, nil); err == nil {
			t.Errorf("%s: started", name)
		}
	}
}
