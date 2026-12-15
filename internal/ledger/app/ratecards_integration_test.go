//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

// TestSyncRateCards: the packs' standard rate cards land in
// ledger.rate_cards at startup (task 7.6, answered 24 Nov), as tax rates
// do: idempotent, a changed rate needs a new date.
func TestSyncRateCards(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	for range 2 {
		if err := h.svc.SyncRateCards(ctx); err != nil {
			t.Fatalf("SyncRateCards: %v", err)
		}
	}
	var n int
	var tokens string
	var inclusive bool
	if err := h.super.QueryRow(ctx, `SELECT count(*), max(tokens_per_event)::text, bool_and(prices_include_tax)
		FROM rate_cards WHERE country_code = 'KE' AND service_code = 'sms' AND tenant_id IS NULL
		  AND operator_code IS NULL AND variant IS NULL AND effective_from = '2026-01-01'`).Scan(&n, &tokens, &inclusive); err != nil {
		t.Fatal(err)
	}
	if n != 1 || tokens != "1.000000" || !inclusive {
		t.Fatalf("KE's SMS card: %d rows, %s tokens, inclusive %v; want one, 1, true (KE's prices include VAT)", n, tokens, inclusive)
	}
	// USSD's per-session cards, one per network (task 11.0).
	var operators string
	if err := h.super.QueryRow(ctx, `SELECT count(*), string_agg(operator_code, ',' ORDER BY operator_code)
		FROM rate_cards WHERE country_code = 'KE' AND service_code = 'ussd' AND tenant_id IS NULL
		  AND tokens_per_event = 1 AND effective_from = '2026-01-01'`).Scan(&n, &operators); err != nil {
		t.Fatal(err)
	}
	if n != 3 || operators != "AIRTEL_KE,SAFARICOM,TELKOM_KE" {
		t.Fatalf("KE's USSD cards: %d, %s; want one per network", n, operators)
	}

	withCards := func(cards ...packs.RateCard) *app.Service {
		ps := testPacks(t)
		ke := *ps["KE"]
		ke.RateCards = cards
		ps["KE"] = &ke
		return app.New(app.Deps{Pool: h.app, Clock: h.clk, Packs: ps})
	}
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Run("a changed rate for the same date stops startup", func(t *testing.T) {
		svc := withCards(packs.RateCard{Service: "sms", TokensPerEvent: "2", EffectiveFrom: jan1})
		if err := svc.SyncRateCards(ctx); err == nil {
			t.Fatal("a different rate for an existing date was accepted")
		}
	})
	t.Run("a new date and an operator's card are new rows", func(t *testing.T) {
		svc := withCards(
			packs.RateCard{Service: "sms", TokensPerEvent: "1", EffectiveFrom: jan1},
			packs.RateCard{Service: "sms", TokensPerEvent: "1.5", EffectiveFrom: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
			packs.RateCard{Service: "sms", Operator: "AIRTEL_KE", Variant: "promotional", TokensPerEvent: "0.5", EffectiveFrom: jan1},
		)
		if err := svc.SyncRateCards(ctx); err != nil {
			t.Fatal(err)
		}
		if err := h.super.QueryRow(ctx, `SELECT count(*) FROM rate_cards WHERE tenant_id IS NULL AND country_code = 'KE' AND service_code = 'sms'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Fatalf("%d standard KE SMS cards, want 3", n)
		}
	})
}

// TestRateFor: which card is in force for a client (task 7.6): the
// client's own before the standard, a named operator and variant before
// any, the latest start, never one not yet started or ended, never
// another client's.
func TestRateFor(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.svc.SyncRateCards(ctx); err != nil { // KE sms: 1 from 2026-01-01
		t.Fatal(err)
	}
	client, other := uuid.New(), uuid.New()
	card := func(tenant *uuid.UUID, operator, variant, tokens string, from time.Time, to *time.Time) {
		t.Helper()
		var op, va any
		if operator != "" {
			op = operator
		}
		if variant != "" {
			va = variant
		}
		if _, err := h.super.Exec(ctx, `INSERT INTO rate_cards (id, tenant_id, service_code, country_code, operator_code, variant,
			tokens_per_event, prices_include_tax, effective_from, effective_to) VALUES ($1, $2, 'sms', 'KE', $3, $4, $5, true, $6, $7)`,
			uuid.New(), tenant, op, va, tokens, from, to); err != nil {
			t.Fatal(err)
		}
	}
	nov1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	ended := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC) // before testNow
	card(nil, "TELKOM_KE", "", "2", nov1, nil)
	card(nil, "TELKOM_KE", "promotional", "3", nov1, nil)
	card(nil, "EQUITEL", "", "4", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), nil) // not yet
	card(nil, "AIRTEL_KE", "", "5", nov1, &ended)                                   // over
	card(nil, "", "international", "6", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
	card(nil, "", "international", "7", time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), nil) // replaces it
	card(&client, "", "", "0.5", nov1, nil)
	card(&other, "SAFARICOM", "", "9", nov1, nil)

	at := testNow
	cases := []struct {
		name                    string
		tenant                  uuid.UUID
		operator, variant, want string
	}{
		{"the standard card", other, "AIRTEL_KE", "transactional", "1"},
		{"an ended operator card falls back to the standard", uuid.New(), "AIRTEL_KE", "", "1"},
		{"a card not yet started falls back", uuid.New(), "EQUITEL", "", "1"},
		{"an operator's card before any operator", uuid.New(), "TELKOM_KE", "transactional", "2"},
		{"an operator's and variant's card before the operator's", uuid.New(), "TELKOM_KE", "promotional", "3"},
		{"the client's own card first", client, "TELKOM_KE", "promotional", "0.5"},
		{"the latest start of two in force", uuid.New(), "SAFARICOM", "international", "7"},
		{"another client's card is never used", uuid.New(), "SAFARICOM", "", "1"},
		{"the other client gets its own", other, "SAFARICOM", "", "9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := h.svc.RateFor(ctx, app.RateQuery{Tenant: tc.tenant, Service: "sms", Country: "KE", Operator: tc.operator, Variant: tc.variant, At: at})
			if err != nil {
				t.Fatal(err)
			}
			if r.TokensPerEvent.String() != tc.want || !r.PricesIncludeTax {
				t.Fatalf("RateFor = %s (inclusive %v), want %s", r.TokensPerEvent, r.PricesIncludeTax, tc.want)
			}
		})
	}
	t.Run("before any card", func(t *testing.T) {
		_, err := h.svc.RateFor(ctx, app.RateQuery{Tenant: client, Service: "sms", Country: "KE", At: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)})
		if !errors.Is(err, app.ErrNoRate) {
			t.Fatalf("RateFor = %v, want ErrNoRate", err)
		}
	})
	for name, q := range map[string]app.RateQuery{
		"another service": {Tenant: client, Service: "ussd", Country: "KE", At: at},
		"another country": {Tenant: client, Service: "sms", Country: "UG", At: at},
	} {
		t.Run("no card: "+name, func(t *testing.T) {
			if _, err := h.svc.RateFor(ctx, q); !errors.Is(err, app.ErrNoRate) {
				t.Fatalf("RateFor = %v, want ErrNoRate", err)
			}
		})
	}
	for name, q := range map[string]app.RateQuery{
		"no tenant":          {Service: "sms", Country: "KE", At: at},
		"no service":         {Tenant: client, Country: "KE", At: at},
		"a bad country":      {Tenant: client, Service: "sms", Country: "ke", At: at},
		"an unknown variant": {Tenant: client, Service: "sms", Country: "KE", Variant: "bulk", At: at},
		"no time":            {Tenant: client, Service: "sms", Country: "KE"},
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			if _, err := h.svc.RateFor(ctx, q); !errors.Is(err, app.ErrValidation) {
				t.Fatalf("RateFor = %v, want ErrValidation", err)
			}
		})
	}
}
