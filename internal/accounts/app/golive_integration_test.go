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

// TestGoLiveChecklist: the go-live checklist (task 8.5, OQ-42), worked
// out on every read from the account's tier and what the ledger and
// webhooks answer, for a dashboard user and for identity (no user).
func TestGoLiveChecklist(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, admin, _, viewer := h.newTeam(t)
	missing := func(t *testing.T) []string {
		t.Helper()
		c, err := h.svc.GoLiveChecklist(ctx, admin, tenant)
		if err != nil {
			t.Fatal(err)
		}
		check, err := h.svc.CheckGoLive(ctx, tenant)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(check.Missing(), c.Missing()) {
			t.Fatalf("identity's answer %v and the dashboard's %v differ", check.Missing(), c.Missing())
		}
		return c.Missing()
	}

	if got := missing(t); !slices.Equal(got, []string{domain.GoLiveKYCTier, domain.GoLiveFirstTopup, domain.GoLiveCallbackURL}) {
		t.Fatalf("a new account is missing %v", got)
	}
	if err := h.svc.ChangeTier(ctx, app.ChangeTierRequest{TenantID: tenant, To: domain.TierStarter, Reason: "kyc", ChangedBy: ptr(uuid.New())}); err != nil {
		t.Fatal(err)
	}
	if got := missing(t); !slices.Equal(got, []string{domain.GoLiveFirstTopup, domain.GoLiveCallbackURL}) {
		t.Fatalf("on Starter, missing %v", got)
	}
	h.golive.ToppedUp(tenant)
	h.golive.Verified(tenant)
	if got := missing(t); len(got) != 0 {
		t.Fatalf("everything done, still missing %v", got)
	}
	c, err := h.svc.GoLiveChecklist(ctx, viewer, tenant)
	if err != nil || !c.Complete() {
		t.Fatalf("a reader sees it: %v %v", c, err)
	}

	t.Run("refusals", func(t *testing.T) {
		if _, err := h.svc.GoLiveChecklist(ctx, uuid.New(), tenant); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
		if _, err := h.svc.CheckGoLive(ctx, uuid.New()); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("an unknown account: %v", err)
		}
	})
	t.Run("a source down fails closed", func(t *testing.T) {
		h.golive.FailWith(errors.New("the ledger is down"))
		defer h.golive.FailWith(nil)
		if _, err := h.svc.CheckGoLive(ctx, tenant); err == nil {
			t.Fatal("answered with the ledger down")
		}
		if _, err := h.svc.GoLiveChecklist(ctx, admin, tenant); err == nil {
			t.Fatal("the checklist answered with the ledger down")
		}
	})
}
