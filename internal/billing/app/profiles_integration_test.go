//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
)

func tenantCreated(t *testing.T, tenant, creator uuid.UUID, country, kind string) []byte {
	t.Helper()
	data := map[string]any{"tenant_id": tenant, "environment": "live", "type": kind, "display_name": "Acme Ltd",
		"country_code": country, "region": "ke", "tier": "sandbox", "created_by": creator}
	if kind == "sub_account" {
		data["parent_tenant_id"] = uuid.New()
	}
	env, err := events.New(uuid.New(), "tenant.created", 1, tenant, time.Now().UTC(), "", data)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type profileRow struct {
	Email, Name, Currency, Zone string
	Day, Terms                  int
}

func (h *harness) profile(t *testing.T, tenant uuid.UUID) (profileRow, bool) {
	t.Helper()
	var p profileRow
	err := h.super.QueryRow(context.Background(), `SELECT billing_email::text, billing_name, currency, timezone, billing_day, payment_terms_days
		FROM billing_profiles WHERE tenant_id = $1`, tenant).Scan(&p.Email, &p.Name, &p.Currency, &p.Zone, &p.Day, &p.Terms)
	return p, err == nil
}

// TestTenantCreated_MakesAProfile: a billing profile for every new
// account (OQ-45), once however often the event comes; the account's
// billing email, else its creator's.
func TestTenantCreated_MakesAProfile(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ke := adapters.Tenant{CountryCode: "KE", Currency: "KES", Timezone: "Africa/Nairobi"}

	withEmail, creator := uuid.New(), uuid.New()
	h.accounts.SetTenant(withEmail, adapters.Tenant{CountryCode: "KE", Currency: "KES", Timezone: "Africa/Nairobi", BillingEmail: "billing@acme.example"})
	ev := tenantCreated(t, withEmail, creator, "KE", "direct")
	for range 3 {
		if err := h.svc.HandleTenantCreated(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	p, ok := h.profile(t, withEmail)
	if !ok || p != (profileRow{Email: "billing@acme.example", Name: "Acme Ltd", Currency: "KES", Zone: "Africa/Nairobi", Day: 1, Terms: 7}) {
		t.Fatalf("the profile %+v (%v)", p, ok)
	}
	if n := h.count(t, `SELECT count(*) FROM billing_profiles`); n != 1 {
		t.Fatalf("%d profiles from one event three times", n)
	}

	noEmail, ada := uuid.New(), uuid.New()
	h.accounts.SetTenant(noEmail, ke)
	h.identity.AddUser(ada, "ada@acme.example")
	if err := h.svc.HandleTenantCreated(ctx, tenantCreated(t, noEmail, ada, "KE", "direct")); err != nil {
		t.Fatal(err)
	}
	if p, _ := h.profile(t, noEmail); p.Email != "ada@acme.example" {
		t.Fatalf("with no billing email, the profile's is %q, want the creator's", p.Email)
	}

	sub := uuid.New()
	h.accounts.SetTenant(sub, adapters.Tenant{CountryCode: "KE", Currency: "KES", Timezone: "Africa/Nairobi", BillingEmail: "sub@acme.example"})
	if err := h.svc.HandleTenantCreated(ctx, tenantCreated(t, sub, ada, "KE", "sub_account")); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.profile(t, sub); !ok {
		t.Fatal("a sub-account has no profile")
	}

	// Each failure writes nothing and isn't recorded as processed, so the
	// bus retries it.
	failing := map[string]func() (uuid.UUID, []byte){
		"a country with no pack": func() (uuid.UUID, []byte) {
			id := uuid.New()
			h.accounts.SetTenant(id, adapters.Tenant{CountryCode: "TZ", Currency: "TZS", Timezone: "Africa/Dar_es_Salaam", BillingEmail: "a@b.example"})
			return id, tenantCreated(t, id, ada, "TZ", "direct")
		},
		"an account accounts doesn't know": func() (uuid.UUID, []byte) {
			id := uuid.New()
			return id, tenantCreated(t, id, ada, "KE", "direct")
		},
		"no billing email and an unknown creator": func() (uuid.UUID, []byte) {
			id := uuid.New()
			h.accounts.SetTenant(id, ke)
			return id, tenantCreated(t, id, uuid.New(), "KE", "direct")
		},
	}
	for name, mk := range failing {
		t.Run(name, func(t *testing.T) {
			id, ev := mk()
			if err := h.svc.HandleTenantCreated(ctx, ev); err == nil {
				t.Fatal("accepted")
			}
			if _, ok := h.profile(t, id); ok {
				t.Fatal("a profile written")
			}
		})
	}
	t.Run("accounts down", func(t *testing.T) {
		id := uuid.New()
		h.accounts.SetTenant(id, ke)
		h.accounts.FailWith(errors.New("accounts unreachable"))
		defer h.accounts.FailWith(nil)
		ev := tenantCreated(t, id, ada, "KE", "direct")
		if err := h.svc.HandleTenantCreated(ctx, ev); err == nil {
			t.Fatal("accepted with accounts down")
		}
		h.accounts.FailWith(nil)
		if err := h.svc.HandleTenantCreated(ctx, ev); err != nil {
			t.Fatalf("the retry: %v", err)
		}
		if _, ok := h.profile(t, id); !ok {
			t.Fatal("the retry wrote no profile")
		}
	})
	t.Run("a malformed event is dropped", func(t *testing.T) {
		if err := h.svc.HandleTenantCreated(ctx, []byte(`{"type":"tenant.created"`)); err != nil {
			t.Fatalf("a malformed event: %v", err)
		}
	})
}

// TestProfile: who reads and changes it; step-up for the billing email
// and auto-pay only (OQ-49).
func TestProfile(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	reader, manager, stranger, noBilling := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	session := uuid.New()
	h.accounts.AddMember(c.id, reader, app.PermBillingRead)
	h.accounts.AddMember(c.id, manager, app.PermBillingRead, app.PermBillingManage)
	h.accounts.AddMember(c.id, noBilling, "account:read")
	str := func(s string) *string { return &s }
	day := func(n int) *int { return &n }
	on := true

	if p, err := h.svc.GetProfile(ctx, reader, c.id); err != nil || p.BillingName != "Example Ltd" || p.TaxPin != "P051234567X" {
		t.Fatalf("the reader reads %+v, %v", p, err)
	}
	if _, err := h.svc.GetProfile(ctx, stranger, c.id); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	if _, err := h.svc.GetProfile(ctx, noBilling, c.id); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("no billing:read: %v", err)
	}

	p, err := h.svc.UpdateProfile(ctx, manager, session, c.id, domain.ProfileChange{BillingDay: day(15), TaxPin: str(""), PostalAddress: str("PO Box 1, Nairobi")})
	if err != nil || p.BillingDay != 15 || p.TaxPin != "" || p.PostalAddress != "PO Box 1, Nairobi" || p.BillingEmail != "billing@example.com" {
		t.Fatalf("a change without step-up %+v, %v", p, err)
	}
	for name, change := range map[string]domain.ProfileChange{
		"the billing email": {BillingEmail: str("finance@example.com")},
		"auto-pay":          {AutoPay: &on},
		"auto-pay sources":  {AutoPaySources: []string{"main_wallet"}},
	} {
		if _, err := h.svc.UpdateProfile(ctx, manager, session, c.id, change); !errors.Is(err, app.ErrStepUpRequired) {
			t.Errorf("%s without step-up: %v", name, err)
		}
	}
	if p, _ := h.profile(t, c.id); p.Email != "billing@example.com" {
		t.Fatal("a refused change was written")
	}
	h.identity.StepUp(manager, session)
	p, err = h.svc.UpdateProfile(ctx, manager, session, c.id, domain.ProfileChange{BillingEmail: str("finance@example.com"), AutoPay: &on, AutoPaySources: []string{"main_wallet"}})
	if err != nil || p.BillingEmail != "finance@example.com" || !p.AutoPay || len(p.AutoPaySources) != 1 {
		t.Fatalf("with step-up %+v, %v", p, err)
	}
	for name, c2 := range map[string]struct {
		user   uuid.UUID
		change domain.ProfileChange
		want   error
	}{
		"a card source naming no card": {manager, domain.ProfileChange{AutoPaySources: []string{"main_wallet", "card"}}, app.ErrValidation},
		"billing day 29":               {manager, domain.ProfileChange{BillingDay: day(29)}, app.ErrValidation},
		"nothing":                      {manager, domain.ProfileChange{}, app.ErrValidation},
		"a reader":                     {reader, domain.ProfileChange{BillingDay: day(2)}, app.ErrPermissionDenied},
		"a stranger":                   {stranger, domain.ProfileChange{BillingDay: day(2)}, app.ErrNotFound},
	} {
		if _, err := h.svc.UpdateProfile(ctx, c2.user, session, c.id, c2.change); !errors.Is(err, c2.want) {
			t.Errorf("%s: %v, want %v", name, err, c2.want)
		}
	}
	if p, _ := h.profile(t, c.id); p.Day != 15 {
		t.Fatal("a refused change was written")
	}
	// A saved card (task 9.7b), after the wallet; then the wallet alone
	// clears it.
	card := uuid.New()
	p, err = h.svc.UpdateProfile(ctx, manager, session, c.id, domain.ProfileChange{AutoPaySources: []string{"main_wallet", "card"}, AutoPayCardID: &card})
	if err != nil || len(p.AutoPaySources) != 2 || p.AutoPayCardID == nil || *p.AutoPayCardID != card {
		t.Fatalf("a card: %+v, %v", p, err)
	}
	p, err = h.svc.UpdateProfile(ctx, manager, session, c.id, domain.ProfileChange{AutoPaySources: []string{"main_wallet"}})
	if err != nil || p.AutoPayCardID != nil {
		t.Fatalf("the wallet alone: %+v, %v", p, err)
	}
	h.accounts.FailWith(errors.New("accounts unreachable"))
	if _, err := h.svc.GetProfile(ctx, reader, c.id); err == nil {
		t.Fatal("read with accounts down")
	}
	h.accounts.FailWith(nil)
}
