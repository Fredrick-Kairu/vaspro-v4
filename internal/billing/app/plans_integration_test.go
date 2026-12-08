//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

func planInput(code string, from time.Time) app.PlanInput {
	return app.PlanInput{Code: code, Name: "Gold support", CountryCode: "KE", Interval: "month", PriceMinor: 500000,
		PricesIncludeTax: true, EffectiveFrom: from}
}

// TestPlans_MakerChecker: a plan version is entered by one staff member
// and approved by another with step-up; a pending one is never sold;
// two active versions of a code never overlap (OQ-49).
func TestPlans_MakerChecker(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	maker, checker, client, member := uuid.New(), uuid.New(), h.client(t, "KE", 1), uuid.New()
	makerSession, checkerSession := uuid.New(), uuid.New()
	h.identity.AddStaff(maker)
	h.identity.AddStaff(checker)
	h.accounts.AddMember(client.id, member, app.PermBillingRead, app.PermBillingManage)
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if _, err := h.svc.CreatePlan(ctx, member, planInput("gold", jan)); !errors.Is(err, app.ErrNotStaff) {
		t.Fatalf("a client creating a plan: %v", err)
	}
	gold, err := h.svc.CreatePlan(ctx, maker, planInput("gold", jan))
	if err != nil || gold.Status != "pending" || gold.CreatedBy != maker {
		t.Fatalf("created %+v, %v", gold, err)
	}
	if plans, _ := h.svc.ListPlans(ctx, member, client.id); len(plans) != 0 {
		t.Fatalf("a pending plan offered: %+v", plans)
	}
	h.identity.StepUp(maker, makerSession)
	if _, err := h.svc.ApprovePlan(ctx, maker, makerSession, gold.ID); !errors.Is(err, app.ErrMakerCannotDecide) {
		t.Fatalf("the maker approving: %v", err)
	}
	if _, err := h.svc.ApprovePlan(ctx, checker, checkerSession, gold.ID); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("no step-up: %v", err)
	}
	h.identity.StepUp(checker, checkerSession)
	approved, err := h.svc.ApprovePlan(ctx, checker, checkerSession, gold.ID)
	if err != nil || approved.Status != "active" || approved.DecidedBy == nil || *approved.DecidedBy != checker {
		t.Fatalf("approved %+v, %v", approved, err)
	}
	if _, err := h.svc.ApprovePlan(ctx, checker, checkerSession, gold.ID); !errors.Is(err, app.ErrAlreadyDecided) {
		t.Fatalf("approved twice: %v", err)
	}
	if plans, err := h.svc.ListPlans(ctx, member, client.id); err != nil || len(plans) != 1 || plans[0].ID != gold.ID {
		t.Fatalf("plans offered %+v, %v", plans, err)
	}

	// A new price from June overlaps the open version: refused until the
	// old one ends.
	jun := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	dearer, err := h.svc.CreatePlan(ctx, maker, func() app.PlanInput { p := planInput("gold", jun); p.PriceMinor = 600000; return p }())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ApprovePlan(ctx, checker, checkerSession, dearer.ID); !errors.Is(err, app.ErrPlanOverlap) {
		t.Fatalf("an overlapping version approved: %v", err)
	}
	if _, err := h.svc.EndPlan(ctx, checker, uuid.New(), gold.ID, jun); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("ending without step-up: %v", err)
	}
	if ended, err := h.svc.EndPlan(ctx, checker, checkerSession, gold.ID, jun); err != nil || ended.EffectiveTo == nil || !ended.EffectiveTo.Equal(jun) {
		t.Fatalf("ended %+v, %v", ended, err)
	}
	if v, err := h.svc.ApprovePlan(ctx, checker, checkerSession, dearer.ID); err != nil || v.Status != "active" {
		t.Fatalf("the June version: %+v, %v", v, err)
	}
	if _, err := h.svc.EndPlan(ctx, checker, checkerSession, gold.ID, jan); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("ending at its own start: %v", err)
	}

	// Rejecting, and what's never accepted.
	silver, _ := h.svc.CreatePlan(ctx, maker, planInput("silver", jan))
	if r, err := h.svc.RejectPlan(ctx, checker, checkerSession, silver.ID); err != nil || r.Status != "rejected" {
		t.Fatalf("rejected %+v, %v", r, err)
	}
	if _, err := h.svc.RejectPlan(ctx, checker, checkerSession, silver.ID); !errors.Is(err, app.ErrAlreadyDecided) {
		t.Fatalf("rejected twice: %v", err)
	}
	tokens := planInput("bundle", jan)
	tokens.Includes = map[string]any{"sms_tokens": 5000}
	for name, in := range map[string]app.PlanInput{
		"included tokens":  tokens,
		"no country pack":  func() app.PlanInput { p := planInput("tz", jan); p.CountryCode = "TZ"; return p }(),
		"a capital code":   planInput("Gold", jan),
		"a negative price": func() app.PlanInput { p := planInput("neg", jan); p.PriceMinor = -1; return p }(),
	} {
		if _, err := h.svc.CreatePlan(ctx, maker, in); !errors.Is(err, app.ErrValidation) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := h.svc.ApprovePlan(ctx, checker, checkerSession, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown plan: %v", err)
	}

	list, err := h.svc.ListStaffPlans(ctx, checker, app.PlanFilter{Status: "active"})
	if err != nil || len(list) != 2 {
		t.Fatalf("active versions %+v, %v", list, err)
	}
	if _, err := h.svc.ListStaffPlans(ctx, member, app.PlanFilter{}); !errors.Is(err, app.ErrNotStaff) {
		t.Fatalf("a client listing staff's plans: %v", err)
	}
	h.identity.FailWith(errors.New("identity unreachable"))
	if _, err := h.svc.CreatePlan(ctx, maker, planInput("down", jan)); err == nil {
		t.Fatal("created with identity down")
	}
	h.identity.FailWith(nil)
}
