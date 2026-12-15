//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
)

func walletEvent(t *testing.T, tenant uuid.UUID, eventType, env string) []byte {
	t.Helper()
	data := map[string]any{
		"tenant_id": tenant, "environment": env, "account_id": uuid.New(), "service_code": "ussd", "currency": "KES",
		"tokens_available": "12.5", "at": "2026-12-15T09:00:00Z",
	}
	if eventType == "wallet.low_balance" {
		data["level_tokens"] = "30"
	}
	e, err := events.New(uuid.New(), eventType, 1, tenant, time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC), "", data)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestWalletAlertEmails (task 11.7): wallet.low_balance and wallet.empty
// are emailed once per event to the billing address and the account's
// admins, deduplicated, with a top-up link; sandbox wallets aren't
// emailed; a failed email is retried by redelivery.
func TestWalletAlertEmails(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(d *app.Deps) { d.DashboardURL = "https://dashboard.example.test/" })
	c := h.client(t, "KE", 1)
	admin, alsoBilling, noEmail := uuid.New(), uuid.New(), uuid.New()
	h.accounts.SetAdmins(c.id, admin, alsoBilling, noEmail)
	h.identity.AddUser(admin, "admin@example.com")
	h.identity.AddUser(alsoBilling, "billing@example.com") // the billing address too: one copy

	low := walletEvent(t, c.id, "wallet.low_balance", "live")
	if err := h.svc.HandleWalletAlert(ctx, low); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.HandleWalletAlert(ctx, low); err != nil { // redelivered
		t.Fatal(err)
	}
	sent := h.mailer.WalletAlerts()
	if len(sent) != 1 {
		t.Fatalf("%d emails, want 1", len(sent))
	}
	got := sent[0]
	to := slices.Clone(got.To)
	slices.Sort(to)
	if !slices.Equal(to, []string{"admin@example.com", "billing@example.com"}) {
		t.Fatalf("recipients %v", to)
	}
	if got.Kind != "low_balance" || got.ServiceCode != "ussd" || got.TokensAvailable != "12.5" || got.Level != "30" ||
		got.TopUpURL != "https://dashboard.example.test/billing/top-up?service=ussd" || got.BillingName != "Example Ltd" {
		t.Fatalf("the email %+v", got)
	}
	msg, err := adapters.WalletAlertMessage("billing@vaspro.example", got)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Subject: Your VASPRO ussd tokens are running low", "12.5 tokens", "30", "https://dashboard.example.test/billing/top-up?service=ussd"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the message lacks %q:\n%s", want, msg)
		}
	}

	t.Run("empty", func(t *testing.T) {
		if err := h.svc.HandleWalletAlert(ctx, walletEvent(t, c.id, "wallet.empty", "live")); err != nil {
			t.Fatal(err)
		}
		all := h.mailer.WalletAlerts()
		if len(all) != 2 || all[1].Kind != "empty" || all[1].Level != "" {
			t.Fatalf("%+v", all)
		}
		msg, err := adapters.WalletAlertMessage("billing@vaspro.example", all[1])
		if err != nil || !strings.Contains(msg, "Subject: Your VASPRO ussd tokens have run out") {
			t.Fatalf("%v\n%s", err, msg)
		}
	})
	t.Run("sandbox wallets aren't emailed", func(t *testing.T) {
		before := len(h.mailer.WalletAlerts())
		if err := h.svc.HandleWalletAlert(ctx, walletEvent(t, c.id, "wallet.empty", "sandbox")); err != nil {
			t.Fatal(err)
		}
		if len(h.mailer.WalletAlerts()) != before {
			t.Fatal("a sandbox alert was emailed")
		}
	})
	t.Run("a failed email is retried", func(t *testing.T) {
		ev := walletEvent(t, c.id, "wallet.empty", "live")
		h.mailer.FailWith(errors.New("relay down"))
		if err := h.svc.HandleWalletAlert(ctx, ev); err == nil {
			t.Fatal("a failed email was acknowledged")
		}
		h.mailer.FailWith(nil)
		before := len(h.mailer.WalletAlerts())
		if err := h.svc.HandleWalletAlert(ctx, ev); err != nil {
			t.Fatal(err)
		}
		if len(h.mailer.WalletAlerts()) != before+1 {
			t.Fatal("the redelivery sent nothing")
		}
	})
	t.Run("no billing profile yet is retried", func(t *testing.T) {
		if err := h.svc.HandleWalletAlert(ctx, walletEvent(t, uuid.New(), "wallet.empty", "live")); err == nil {
			t.Fatal("acknowledged with no profile")
		}
	})
	t.Run("a malformed event is dropped", func(t *testing.T) {
		if err := h.svc.HandleWalletAlert(ctx, []byte(`{"id":"nope"}`)); err != nil {
			t.Fatal(err)
		}
	})
}
