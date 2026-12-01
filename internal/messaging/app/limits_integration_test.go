//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
)

// TestLimits: the account's limits, set and removed by a manager with a
// fresh step-up, never by an API client (system design §5.1).
func TestLimits(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	manager := app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(manager.User, h.tenant, app.PermManage, app.PermRead)
	h.identity.StepUp(manager.User, manager.Session)

	day := app.SetLimitRequest{Scope: "account", Metric: "messages", Period: "day", Value: "1000", Hard: true}
	l, created, err := h.svc.SetLimit(ctx, manager, h.tenant, day)
	if err != nil || !created || l.WarnPercent != 80 || l.Value.String() != "1000" {
		t.Fatalf("SetLimit = %+v, %v, %v", l, created, err)
	}
	day.Value = "2000"
	again, created, err := h.svc.SetLimit(ctx, manager, h.tenant, day)
	if err != nil || created || again.ID != l.ID || again.Value.String() != "2000" {
		t.Fatalf("setting it again = %+v, %v, %v; want the same limit replaced", again, created, err)
	}
	if _, _, err := h.svc.SetLimit(ctx, manager, h.tenant, app.SetLimitRequest{Scope: "sender_id", ScopeRef: "VASPRO", Metric: "tokens", Period: "month", Value: "250.5"}); err != nil {
		t.Fatal(err)
	}
	list, err := h.svc.ListLimits(ctx, manager, h.tenant)
	if err != nil || len(list.Limits) != 2 || len(list.TierCaps) != 2 {
		t.Fatalf("ListLimits = %+v, %v", list, err)
	}

	t.Run("refused requests", func(t *testing.T) {
		cases := map[string]app.SetLimitRequest{
			"an unknown scope":               {Scope: "user", ScopeRef: "x", Metric: "messages", Period: "day", Value: "1"},
			"the account's naming something": {Scope: "account", ScopeRef: "x", Metric: "messages", Period: "day", Value: "1"},
			"a sender's naming nothing":      {Scope: "sender_id", Metric: "messages", Period: "day", Value: "1"},
			"an API client not an ID":        {Scope: "api_client", ScopeRef: "key-1", Metric: "messages", Period: "day", Value: "1"},
			"a campaign by the day":          {Scope: "campaign", ScopeRef: uuid.NewString(), Metric: "messages", Period: "day", Value: "1"},
			"the account per campaign":       {Scope: "account", Metric: "messages", Period: "campaign", Value: "1"},
			"an unknown metric":              {Scope: "account", Metric: "segments", Period: "day", Value: "1"},
			"zero":                           {Scope: "account", Metric: "messages", Period: "day", Value: "0"},
			"half a message":                 {Scope: "account", Metric: "messages", Period: "day", Value: "10.5"},
			"seven places of tokens":         {Scope: "account", Metric: "tokens", Period: "day", Value: "1.0000001"},
			"not a number":                   {Scope: "account", Metric: "messages", Period: "day", Value: "lots"},
			"a warning at 100%":              {Scope: "account", Metric: "messages", Period: "day", Value: "1", WarnPercent: 100},
		}
		for name, req := range cases {
			if _, _, err := h.svc.SetLimit(ctx, manager, h.tenant, req); !errors.Is(err, app.ErrValidation) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("who", func(t *testing.T) {
		stale := app.Caller{User: manager.User, Session: uuid.New()}
		if _, _, err := h.svc.SetLimit(ctx, stale, h.tenant, day); !errors.Is(err, app.ErrStepUpRequired) {
			t.Errorf("no step-up: %v", err)
		}
		if err := h.svc.DeleteLimit(ctx, stale, h.tenant, l.ID); !errors.Is(err, app.ErrStepUpRequired) {
			t.Errorf("no step-up to delete: %v", err)
		}
		if _, _, err := h.svc.SetLimit(ctx, h.sender, h.tenant, day); !errors.Is(err, app.ErrPermissionDenied) {
			t.Errorf("a sender without messaging:manage: %v", err)
		}
		if _, err := h.svc.ListLimits(ctx, h.client(), h.tenant); !errors.Is(err, app.ErrPermissionDenied) {
			t.Errorf("an API client: %v", err)
		}
		if _, err := h.svc.ListLimits(ctx, app.Caller{User: uuid.New(), Session: uuid.New()}, h.tenant); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("a stranger: %v", err)
		}
	})
	if err := h.svc.DeleteLimit(ctx, manager, h.tenant, l.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.DeleteLimit(ctx, manager, h.tenant, l.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("deleting it again: %v", err)
	}
	if list, _ := h.svc.ListLimits(ctx, manager, h.tenant); len(list.Limits) != 1 {
		t.Fatalf("%d limits left, want 1", len(list.Limits))
	}
}
