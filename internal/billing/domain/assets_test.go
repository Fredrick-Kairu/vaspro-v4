package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestCheckAsset(t *testing.T) {
	good := domain.Asset{Kind: "ussd_code", Label: "*384*12#", CountryCode: "KE", RevenueCode: "ussd", Currency: "KES",
		FeeMinor: 1000000, Interval: "month", BillingStartsOn: d("2026-12-10")}
	if err := domain.CheckAsset(good); err != nil {
		t.Fatal(err)
	}
	for _, k := range [][2]string{{"ussd_shared_channel", "ussd"}, {"ussd_extension_range", "ussd"}, {"shortcode", "shortcode"}, {"sender_id", "sender_id"}} {
		a := good
		a.Kind, a.RevenueCode = k[0], k[1]
		if err := domain.CheckAsset(a); err != nil {
			t.Errorf("%s with %s revenue: %v", k[0], k[1], err)
		}
	}
	for name, change := range map[string]func(*domain.Asset){
		"a shortcode as USSD revenue": func(a *domain.Asset) { a.Kind = "shortcode" },
		"USSD as sender ID revenue":   func(a *domain.Asset) { a.RevenueCode = "sender_id" },
		"an unknown kind":             func(a *domain.Asset) { a.Kind = "keyword" },
		"no label":                    func(a *domain.Asset) { a.Label = " " },
		"a 65-character label":        func(a *domain.Asset) { a.Label = strings.Repeat("1", 65) },
		"a negative fee":              func(a *domain.Asset) { a.FeeMinor = -1 },
		"weekly":                      func(a *domain.Asset) { a.Interval = "week" },
		"no start":                    func(a *domain.Asset) { a.BillingStartsOn = d("0001-01-01") },
		"a country in lower case":     func(a *domain.Asset) { a.CountryCode = "ke" },
	} {
		a := good
		change(&a)
		if err := domain.CheckAsset(a); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckRelease(t *testing.T) {
	start := d("2026-12-10")
	for _, ok := range []string{"2026-12-10", "2027-01-01"} {
		if err := domain.CheckRelease(start, d(ok)); err != nil {
			t.Errorf("released %s: %v", ok, err)
		}
	}
	if err := domain.CheckRelease(start, d("2026-12-09")); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("released before it started: %v", err)
	}
}
