//go:build integration

package app_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/domain"
)

// TestHasVerifiedEndpoint: the go-live checklist's callback URL (task
// 8.5, OQ-42) is an active endpoint of the environment, which has passed
// its challenge. Pending, disabled and deleted endpoints don't count, nor
// another environment's or another account's.
func TestHasVerifiedEndpoint(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	has := func(tenant uuid.UUID, env string) bool {
		t.Helper()
		ok, err := h.svc.HasVerifiedEndpoint(ctx, tenant, env)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	m := admin(h, uuid.New())
	if has(m.tenant, domain.EnvLive) {
		t.Fatal("an account with no endpoints has one")
	}
	createIn(t, h, m, domain.EnvSandbox, "*")
	if has(m.tenant, domain.EnvLive) || !has(m.tenant, domain.EnvSandbox) {
		t.Fatal("a sandbox endpoint counts for live, or not for sandbox")
	}
	pending := create(t, h, m, h.recv.URL(), "*")
	if has(m.tenant, domain.EnvLive) {
		t.Fatal("an endpoint that hasn't passed its challenge counts")
	}
	if _, err := h.svc.VerifyEndpoint(ctx, m.user, m.tenant, pending.ID); err != nil {
		t.Fatal(err)
	}
	if !has(m.tenant, domain.EnvLive) {
		t.Fatal("a verified live endpoint doesn't count")
	}
	if has(uuid.New(), domain.EnvLive) {
		t.Fatal("another account's endpoint counts")
	}
	if _, err := h.svc.DisableEndpoint(ctx, m.user, m.tenant, pending.ID); err != nil {
		t.Fatal(err)
	}
	if has(m.tenant, domain.EnvLive) {
		t.Fatal("a disabled endpoint counts")
	}
	if _, err := h.svc.VerifyEndpoint(ctx, m.user, m.tenant, pending.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.DeleteEndpoint(ctx, m.user, m.tenant, pending.ID); err != nil {
		t.Fatal(err)
	}
	if has(m.tenant, domain.EnvLive) {
		t.Fatal("a deleted endpoint counts")
	}
	if _, err := h.svc.HasVerifiedEndpoint(ctx, m.tenant, "test"); err == nil {
		t.Fatal("an unknown environment answered")
	}
	_ = app.ErrValidation
}
