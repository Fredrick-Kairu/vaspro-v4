//go:build integration

package app_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/domain"
)

// TestDescribeTenant: what other services need to know about an account
// with no user in hand (task 7.4, answered 24 Nov): messaging for every
// send, including an API client's.
func TestDescribeTenant(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.svc.SyncServiceRules(ctx, kePack(t, nil)); err != nil {
		t.Fatal(err)
	}
	tenant, admin, _, _ := h.newTeam(t)

	p, err := h.svc.DescribeTenant(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if p.CountryCode != "KE" || p.Currency != "KES" || p.Timezone != "Africa/Nairobi" || p.Tier != domain.TierSandbox || p.Status != "active" {
		t.Fatalf("a new account: %+v", p)
	}
	if p.BillingEmail != "" {
		t.Fatalf("an account created without a billing email describes %q", p.BillingEmail)
	}
	if len(p.Services) != 0 || len(p.TierCaps) != 0 {
		t.Fatalf("a new account has services %v and caps %v; want none (the sandbox has no caps seeded)", p.Services, p.TierCaps)
	}

	if _, err := h.svc.SelectService(ctx, admin, tenant, "sms"); err != nil {
		t.Fatal(err)
	}
	if p, _ = h.svc.DescribeTenant(ctx, tenant); p.Services["sms"] != domain.ServiceSelected {
		t.Fatalf("SMS selected in the sandbox: %v", p.Services)
	}

	if err := h.svc.ChangeTier(ctx, app.ChangeTierRequest{TenantID: tenant, To: domain.TierStarter, Reason: "kyc", ChangedBy: ptr(uuid.New())}); err != nil {
		t.Fatal(err)
	}
	p, err = h.svc.DescribeTenant(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if p.Tier != domain.TierStarter || p.Services["sms"] != domain.ServiceEnabled {
		t.Fatalf("on starter: tier %s, services %v", p.Tier, p.Services)
	}
	// OD-04's placeholders, seeded by migration 20261124100000.
	want := []app.TierCap{{Metric: "sms_messages", Period: "day", Value: 500}, {Metric: "sms_messages", Period: "month", Value: 5000}}
	if !slices.Equal(p.TierCaps, want) {
		t.Fatalf("starter's caps = %+v, want %+v", p.TierCaps, want)
	}

	if err := h.svc.ChangeTier(ctx, app.ChangeTierRequest{TenantID: tenant, To: domain.TierBusiness, Reason: "kyb", ChangedBy: ptr(uuid.New())}); err != nil {
		t.Fatal(err)
	}
	if p, _ = h.svc.DescribeTenant(ctx, tenant); p.Tier != domain.TierBusiness || len(p.TierCaps) != 0 {
		t.Fatalf("on business: tier %s, caps %v; OD-04 caps starter only", p.Tier, p.TierCaps)
	}

	if _, err := h.svc.DescribeTenant(ctx, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown account: %v, want ErrNotFound", err)
	}
}
