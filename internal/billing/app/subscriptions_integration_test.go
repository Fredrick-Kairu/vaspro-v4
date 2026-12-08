//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

// TestSubscriptions: subscribing to a plan in force or setting up a
// recurring top-up, cancelling, pausing and resuming (OQ-49), and what
// the run bills of each.
func TestSubscriptions(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	other := h.client(t, "KE", 1)
	manager, reader, stranger := uuid.New(), uuid.New(), uuid.New()
	h.accounts.AddMember(c.id, manager, app.PermBillingRead, app.PermBillingManage)
	h.accounts.AddMember(c.id, reader, app.PermBillingRead)
	h.accounts.AddMember(other.id, manager, app.PermBillingRead, app.PermBillingManage)
	gold := h.plan(t, "Gold support", "month", 1160000)
	pending := uuid.New()
	h.exec(t, `INSERT INTO plans (id, code, name, country_code, currency, interval, price_minor, prices_include_tax, effective_from,
		status, created_by) VALUES ($1, 'pending-one', 'Pending', 'KE', 'KES', 'month', 100, true, '2026-01-01', 'pending', gen_random_uuid())`, pending)
	ended := h.plan(t, "Ended", "month", 100)
	h.exec(t, `UPDATE plans SET effective_to = '2026-06-01' WHERE id = $1`, ended)

	// 10 Dec in Nairobi.
	h.clk.Set(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
	plan, err := h.svc.CreateSubscription(ctx, manager, c.id, app.NewSubscription{Kind: "plan", PlanID: &gold})
	if err != nil || plan.Status != "active" || plan.PlanName != "Gold support" || plan.StartedOn.Format(time.DateOnly) != "2026-12-10" ||
		plan.NextBillOn.Format(time.DateOnly) != "2026-12-10" {
		t.Fatalf("a plan %+v, %v", plan, err)
	}
	topup, err := h.svc.CreateSubscription(ctx, manager, c.id, app.NewSubscription{Kind: "recurring_topup", AmountMinor: 1000000})
	if err != nil || topup.AmountMinor != 1000000 || topup.NextBillOn.Format(time.DateOnly) != "2027-01-01" {
		t.Fatalf("a top-up %+v, %v", topup, err)
	}
	for name, s := range map[string]struct {
		user uuid.UUID
		in   app.NewSubscription
		want error
	}{
		"a pending plan":            {manager, app.NewSubscription{Kind: "plan", PlanID: &pending}, app.ErrNotFound},
		"an ended plan":             {manager, app.NewSubscription{Kind: "plan", PlanID: &ended}, app.ErrNotFound},
		"an unknown plan":           {manager, app.NewSubscription{Kind: "plan", PlanID: ptr(uuid.New())}, app.ErrNotFound},
		"a plan with no plan":       {manager, app.NewSubscription{Kind: "plan"}, app.ErrValidation},
		"a top-up of 0":             {manager, app.NewSubscription{Kind: "recurring_topup"}, app.ErrValidation},
		"a top-up naming a plan":    {manager, app.NewSubscription{Kind: "recurring_topup", AmountMinor: 100, PlanID: &gold}, app.ErrValidation},
		"a top-up over the maximum": {manager, app.NewSubscription{Kind: "recurring_topup", AmountMinor: 15000001}, app.ErrTopupMaximum},
		"an unknown kind":           {manager, app.NewSubscription{Kind: "bundle"}, app.ErrValidation},
		"a reader":                  {reader, app.NewSubscription{Kind: "recurring_topup", AmountMinor: 100}, app.ErrPermissionDenied},
		"a stranger":                {stranger, app.NewSubscription{Kind: "recurring_topup", AmountMinor: 100}, app.ErrNotFound},
	} {
		if _, err := h.svc.CreateSubscription(ctx, s.user, c.id, s.in); !errors.Is(err, s.want) {
			t.Errorf("%s: %v, want %v", name, err, s.want)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM subscriptions WHERE tenant_id = $1`, c.id); n != 2 {
		t.Fatalf("%d subscriptions, want 2: a refusal wrote one", n)
	}
	most, err := h.svc.CreateSubscription(ctx, manager, c.id, app.NewSubscription{Kind: "recurring_topup", AmountMinor: 15000000})
	if err != nil {
		t.Fatalf("exactly the maximum: %v", err)
	}

	list, err := h.svc.ListSubscriptions(ctx, reader, c.id)
	if err != nil || len(list) != 3 {
		t.Fatalf("listed %+v, %v", list, err)
	}

	// Pausing is for top-ups; states move one way at a time.
	if _, err := h.svc.PauseSubscription(ctx, manager, c.id, plan.ID); !errors.Is(err, app.ErrSubscriptionState) {
		t.Fatalf("pausing a plan: %v", err)
	}
	if s, err := h.svc.PauseSubscription(ctx, manager, c.id, topup.ID); err != nil || s.Status != "paused" {
		t.Fatalf("paused %+v, %v", s, err)
	}
	if _, err := h.svc.PauseSubscription(ctx, manager, c.id, topup.ID); !errors.Is(err, app.ErrSubscriptionState) {
		t.Fatalf("paused twice: %v", err)
	}
	if _, err := h.svc.ResumeSubscription(ctx, manager, c.id, plan.ID); !errors.Is(err, app.ErrSubscriptionState) {
		t.Fatalf("resuming an active plan: %v", err)
	}
	if _, err := h.svc.CancelSubscription(ctx, reader, c.id, plan.ID); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("a reader cancelling: %v", err)
	}
	if _, err := h.svc.CancelSubscription(ctx, manager, other.id, plan.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("cancelled from another account: %v", err)
	}

	// 1 Jan: the plan's first invoice is 22/31 of December and January;
	// the other top-up is requested, the paused one isn't.
	run(t, h, "2026-12-31T21:30:00Z")
	inv := h.invoices(t, c)
	if len(inv) != 2 || strings.Join(inv[0].Lines, " | ") != "subscription [2026-12-10,2027-01-01) 709678+113548 | subscription [2027-01-01,2027-02-01) 1000000+160000" ||
		inv[1].SourceKey != "topup:2027-01-01" || strings.Join(inv[1].Lines, "") != "topup [2027-01-01,2027-02-01) 15000000+0" {
		t.Fatalf("January's invoices %+v", inv)
	}
	_ = most

	// Resumed on 5 Jan: requested from 1 Feb, not January.
	h.clk.Set(time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC))
	if s, err := h.svc.ResumeSubscription(ctx, manager, c.id, topup.ID); err != nil || s.Status != "active" || s.NextBillOn.Format(time.DateOnly) != "2027-02-01" {
		t.Fatalf("resumed %+v, %v", s, err)
	}
	if s, err := h.svc.CancelSubscription(ctx, manager, c.id, plan.ID); err != nil || s.Status != "cancelled" || s.CancelledAt == nil {
		t.Fatalf("cancelled %+v, %v", s, err)
	}
	if _, err := h.svc.CancelSubscription(ctx, manager, c.id, plan.ID); !errors.Is(err, app.ErrSubscriptionState) {
		t.Fatalf("cancelled twice: %v", err)
	}
	run(t, h, "2027-01-31T21:30:00Z") // 1 Feb
	inv = h.invoices(t, c)
	if len(inv) != 3 || inv[2].SourceKey != "topup:2027-02-01" ||
		strings.Join(inv[2].Lines, " | ") != "topup [2027-02-01,2027-03-01) 1000000+0 | topup [2027-02-01,2027-03-01) 15000000+0" {
		t.Fatalf("February: both top-ups requested, the cancelled plan not billed: %+v", inv)
	}
}

func ptr[T any](v T) *T { return &v }
