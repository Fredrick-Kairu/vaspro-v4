//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
)

func assetEvent(t *testing.T, eventType string, tenant uuid.UUID, data map[string]any) []byte {
	t.Helper()
	data["tenant_id"] = tenant
	env, err := events.New(uuid.New(), eventType, 1, tenant, time.Now().UTC(), "", data)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(env)
	return b
}

func activated(t *testing.T, tenant, source uuid.UUID, startsOn string) []byte {
	return assetEvent(t, "billable_asset.activated", tenant, map[string]any{
		"asset_type": "ussd_code", "source_id": source, "kind": "ussd_code", "label": "*384*40#", "country_code": "KE",
		"operator_code": "SAFARICOM", "revenue_code": "ussd", "currency": "KES", "fee_minor": 1000000,
		"prices_include_tax": true, "interval": "month", "billing_starts_on": startsOn,
	})
}

func released(t *testing.T, tenant, source uuid.UUID, on string) []byte {
	return assetEvent(t, "billable_asset.released", tenant, map[string]any{"asset_type": "ussd_code", "source_id": source, "released_on": on})
}

// TestAssetEvents: the register from Applications' and USSD's events
// (OQ-50), each applied once; the run bills what they say.
func TestAssetEvents(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	source := uuid.New()

	ev := activated(t, c.id, source, "2026-12-10")
	for range 3 {
		if err := h.svc.HandleAssetEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM billable_assets WHERE tenant_id = $1 AND source_id = $2 AND status = 'active'
		AND next_bill_on = '2026-12-10' AND operator_code = 'SAFARICOM'`, c.id, source); n != 1 {
		t.Fatalf("%d assets from one activation three times", n)
	}
	started := h.events(t, "asset.billing_started")
	if len(started) != 1 {
		t.Fatalf("%d asset.billing_started events", len(started))
	}
	assertEventValid(t, started[0])

	// Released on 20 Jan, before January's run: the run bills December's
	// part and January up to the release, and nothing after.
	rel := released(t, c.id, source, "2027-01-20")
	for range 2 {
		if err := h.svc.HandleAssetEvent(ctx, rel); err != nil {
			t.Fatal(err)
		}
	}
	gone := h.events(t, "asset.released")
	if len(gone) != 1 {
		t.Fatalf("%d asset.released events", len(gone))
	}
	assertEventValid(t, gone[0])
	run(t, h, "2026-12-31T21:30:00Z") // 1 Jan
	run(t, h, "2027-01-31T21:30:00Z") // 1 Feb
	inv := h.invoices(t, c)
	if len(inv) != 1 || strings.Join(inv[0].Lines, " | ") != "asset [2026-12-10,2027-01-01) 611791+97886 | asset [2027-01-01,2027-01-20) 528365+84538" {
		t.Fatalf("invoices %+v", inv)
	}

	// Refused, retried by the bus: nothing written.
	noProfile := uuid.New()
	for name, raw := range map[string][]byte{
		"an account with no billing profile yet": activated(t, noProfile, uuid.New(), "2026-12-10"),
		"a fee in another currency": func() []byte {
			b := assetEvent(t, "billable_asset.activated", c.id, map[string]any{"asset_type": "ussd_code", "source_id": uuid.New(),
				"kind": "ussd_code", "label": "*384*41#", "country_code": "KE", "operator_code": nil, "revenue_code": "ussd",
				"currency": "USD", "fee_minor": 100, "prices_include_tax": true, "interval": "month", "billing_starts_on": "2026-12-10"})
			return b
		}(),
		"a shortcode earning USSD revenue": func() []byte {
			b := assetEvent(t, "billable_asset.activated", c.id, map[string]any{"asset_type": "shortcode", "source_id": uuid.New(),
				"kind": "shortcode", "label": "22384", "country_code": "KE", "operator_code": nil, "revenue_code": "ussd",
				"currency": "KES", "fee_minor": 100, "prices_include_tax": true, "interval": "month", "billing_starts_on": "2026-12-10"})
			return b
		}(),
		"a release before the activation": released(t, c.id, uuid.New(), "2027-01-20"),
		"a release before billing started": func() []byte {
			s := uuid.New()
			if err := h.svc.HandleAssetEvent(ctx, activated(t, c.id, s, "2026-12-10")); err != nil {
				t.Fatal(err)
			}
			return released(t, c.id, s, "2026-12-09")
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			before := h.count(t, `SELECT count(*) FROM billable_assets WHERE status = 'released' OR tenant_id = $1`, noProfile)
			if err := h.svc.HandleAssetEvent(ctx, raw); err == nil {
				t.Fatal("accepted")
			}
			if n := h.count(t, `SELECT count(*) FROM billable_assets WHERE status = 'released' OR tenant_id = $1`, noProfile); n != before {
				t.Fatal("something written")
			}
		})
	}
	t.Run("an event naming another account than its envelope is dropped", func(t *testing.T) {
		env, _ := events.New(uuid.New(), "billable_asset.activated", 1, uuid.New(), time.Now(), "", map[string]any{"tenant_id": c.id})
		b, _ := json.Marshal(env)
		before := h.count(t, `SELECT count(*) FROM billable_assets`)
		if err := h.svc.HandleAssetEvent(ctx, b); err != nil || h.count(t, `SELECT count(*) FROM billable_assets`) != before {
			t.Fatalf("a mismatched event: %v", err)
		}
	})
}

func staffAsset(tenant uuid.UUID) app.StaffAsset {
	return app.StaffAsset{TenantID: tenant, Asset: domain.Asset{Kind: "sender_id", Label: "ACME",
		RevenueCode: "sender_id", FeeMinor: 50000, PricesIncludeTax: true, Interval: "month", BillingStartsOn: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}}
}

// TestStaffAssets: staff add and release assets by hand, with step-up
// (OQ-50); clients read the register.
func TestStaffAssets(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	staff, session, member, reader := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	h.identity.AddStaff(staff)
	h.accounts.AddMember(c.id, reader, app.PermBillingRead)

	if _, err := h.svc.CreateStaffAsset(ctx, member, session, staffAsset(c.id)); !errors.Is(err, app.ErrNotStaff) {
		t.Fatalf("a client: %v", err)
	}
	if _, err := h.svc.CreateStaffAsset(ctx, staff, session, staffAsset(c.id)); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("no step-up: %v", err)
	}
	h.identity.StepUp(staff, session)
	a, err := h.svc.CreateStaffAsset(ctx, staff, session, staffAsset(c.id))
	if err != nil || a.SourceType != "staff" || a.Currency != "KES" || a.CountryCode != "KE" || a.Status != "active" || a.NextBillOn.Format(time.DateOnly) != "2026-12-01" {
		t.Fatalf("added %+v, %v", a, err)
	}
	if !strings.Contains(h.logs.String(), staff.String()) || !strings.Contains(h.logs.String(), a.ID.String()) {
		t.Fatal("no audit line naming the staff member and the asset")
	}
	if len(h.events(t, "asset.billing_started")) != 1 {
		t.Fatal("no asset.billing_started")
	}
	for name, in := range map[string]app.StaffAsset{
		"no billing profile": staffAsset(uuid.New()),
		"USSD revenue on a sender ID": func() app.StaffAsset {
			s := staffAsset(c.id)
			s.RevenueCode = "ussd"
			return s
		}(),
	} {
		if _, err := h.svc.CreateStaffAsset(ctx, staff, session, in); !errors.Is(err, app.ErrNotFound) && !errors.Is(err, app.ErrValidation) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if _, err := h.svc.ReleaseStaffAsset(ctx, staff, session, a.ID, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("released before it started: %v", err)
	}
	out, err := h.svc.ReleaseStaffAsset(ctx, staff, session, a.ID, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	if err != nil || out.Status != "released" || out.ReleasedOn == nil || out.ReleasedOn.Format(time.DateOnly) != "2026-12-20" {
		t.Fatalf("released %+v, %v", out, err)
	}
	if again, err := h.svc.ReleaseStaffAsset(ctx, staff, session, a.ID, time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)); err != nil ||
		again.ReleasedOn.Format(time.DateOnly) != "2026-12-20" || len(h.events(t, "asset.released")) != 1 {
		t.Fatalf("released again: %+v, %v", again, err)
	}
	if _, err := h.svc.ReleaseStaffAsset(ctx, staff, session, uuid.New(), time.Now()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown asset: %v", err)
	}

	list, err := h.svc.ListAssets(ctx, reader, c.id)
	if err != nil || len(list) != 1 || list[0].Label != "ACME" {
		t.Fatalf("listed %+v, %v", list, err)
	}
	if _, err := h.svc.ListAssets(ctx, member, c.id); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
}
