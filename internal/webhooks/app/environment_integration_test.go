//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/domain"
)

// Webhook endpoints by environment (task 8.2d, data model §12): an
// endpoint is live or sandbox, fixed when created; an event goes only to
// endpoints of its environment; a client event that doesn't say its
// environment is never delivered.

func createIn(t *testing.T, h harness, m member, environment string, events ...string) app.CreatedEndpoint {
	t.Helper()
	ep, err := h.svc.CreateEndpoint(context.Background(), m.user, m.session, m.tenant,
		app.NewEndpoint{URL: h.recv.URL(), Events: events, Environment: environment})
	if err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	if _, err := h.svc.VerifyEndpoint(context.Background(), m.user, m.tenant, ep.ID); err != nil {
		t.Fatalf("VerifyEndpoint: %v", err)
	}
	h.recv.reset()
	return ep
}

func TestEndpointEnvironment(t *testing.T) {
	h := newHarness(t, maxEndpoints(2))
	ctx := context.Background()
	m := admin(h, uuid.New())

	live := createIn(t, h, m, "", "*") // the default
	sandbox := createIn(t, h, m, domain.EnvSandbox, "*")
	if live.Environment != domain.EnvLive || sandbox.Environment != domain.EnvSandbox {
		t.Fatalf("environments %q and %q", live.Environment, sandbox.Environment)
	}
	got, err := h.svc.GetEndpoint(ctx, m.user, m.tenant, sandbox.ID)
	if err != nil || got.Environment != domain.EnvSandbox {
		t.Fatalf("read back: %q, %v", got.Environment, err)
	}

	t.Run("each environment's events go only to its endpoints", func(t *testing.T) {
		for _, c := range []struct {
			environment string
			want        uuid.UUID
		}{{domain.EnvLive, live.ID}, {domain.EnvSandbox, sandbox.ID}} {
			env := publishIn(t, h, "wallet.credited", m.tenant, c.environment)
			ds := deliveriesFor(t, h, env.ID)
			if len(ds) != 1 || ds[0].endpoint != c.want {
				t.Fatalf("%s: %d deliveries %+v", c.environment, len(ds), ds)
			}
		}
	})
	t.Run("a client event without its environment is never delivered", func(t *testing.T) {
		for name, data := range map[string]map[string]any{
			"none":          {"tenant_id": m.tenant},
			"another value": {"tenant_id": m.tenant, "environment": "test"},
		} {
			env, _ := events.New(uuid.New(), "wallet.credited", 1, m.tenant, h.clk.Now(), "", data)
			raw, _ := json.Marshal(env)
			err := h.svc.HandleEvent(ctx, raw)
			if !errors.Is(err, domain.ErrNoEnvironment) {
				t.Fatalf("%s: %v", name, err)
			}
			if n := len(deliveriesFor(t, h, env.ID)); n != 0 {
				t.Fatalf("%s: %d deliveries", name, n)
			}
			if n := count(t, h, `SELECT count(*) FROM processed_events WHERE event_id = $1`, env.ID); n != 0 {
				t.Fatalf("%s: recorded as processed", name)
			}
		}
		if !strings.Contains(h.logs.String(), "alert=webhooks_event_without_environment") {
			t.Fatal("no alert logged")
		}
	})
	t.Run("an internal event needs no environment", func(t *testing.T) {
		env, _ := events.New(uuid.New(), "ledger.rebuild_passed", 1, m.tenant, h.clk.Now(), "", map[string]any{"tenant_id": m.tenant})
		raw, _ := json.Marshal(env)
		if err := h.svc.HandleEvent(ctx, raw); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the cap is per environment", func(t *testing.T) {
		createIn(t, h, m, domain.EnvLive, "*")
		_, err := h.svc.CreateEndpoint(ctx, m.user, m.session, m.tenant, app.NewEndpoint{URL: h.recv.URL(), Events: []string{"*"}})
		wantErr(t, err, app.ErrValidation)
		createIn(t, h, m, domain.EnvSandbox, "*") // the second sandbox one still fits
	})
	t.Run("another environment is refused", func(t *testing.T) {
		n := count(t, h, `SELECT count(*) FROM endpoints`)
		_, err := h.svc.CreateEndpoint(ctx, m.user, m.session, m.tenant, app.NewEndpoint{URL: h.recv.URL(), Events: []string{"*"}, Environment: "test"})
		wantErr(t, err, app.ErrValidation)
		if count(t, h, `SELECT count(*) FROM endpoints`) != n {
			t.Fatal("an endpoint was created")
		}
	})
	t.Run("the service can't change an endpoint's environment", func(t *testing.T) {
		_, err := h.app.Exec(ctx, `UPDATE endpoints SET environment = 'live' WHERE id = $1`, sandbox.ID)
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("%v", err)
		}
	})
}
