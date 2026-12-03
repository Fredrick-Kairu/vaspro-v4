//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/identity/app"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/tenantaccess"
)

// TestCreateApiClient_LiveNeedsTheGoLiveChecklist (task 8.5, OQ-42): a
// live API client is refused until the account's go-live checklist is
// complete, naming what's missing; sandbox clients never wait for it;
// live clients made before keep working; accounts unreachable refuses.
func TestCreateApiClient_LiveNeedsTheGoLiveChecklist(t *testing.T) {
	ctx := context.Background()
	access := &tenantaccess.Fake{AllowAll: true}
	svc, pool, sender, _, _ := newTestServiceWith(t, nil, access)
	user := signedInUserID(t, ctx, svc, sender, "golive@example.com")
	tenant := tenantOf(user)
	existing, err := svc.CreateApiClient(ctx, tenant, user, "made before", "live", []string{"sms:send"}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	clients := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_clients`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := clients()

	access.GoLiveMissing(tenant, "first_topup", "callback_url")
	_, err = svc.CreateApiClient(ctx, tenant, user, "live", "live", []string{"sms:send"}, nil, nil, nil, nil)
	if !errors.Is(err, app.ErrGoLiveIncomplete) || !strings.Contains(err.Error(), "first_topup") || !strings.Contains(err.Error(), "callback_url") {
		t.Fatalf("an incomplete checklist: %v", err)
	}
	if clients() != before {
		t.Fatal("a refused live client was created")
	}
	if _, err := svc.CreateApiClient(ctx, tenant, user, "sandbox", "sandbox", []string{"sms:send"}, nil, nil, nil, nil); err != nil {
		t.Fatalf("a sandbox client waits for the checklist: %v", err)
	}
	if _, err := svc.RotateApiClientSecret(ctx, tenant, user, existing.ID); err != nil {
		t.Fatalf("an existing live client's rotation: %v", err)
	}

	access.GoLiveMissing(tenant)
	if _, err := svc.CreateApiClient(ctx, tenant, user, "live", "live", []string{"sms:send"}, nil, nil, nil, nil); err != nil {
		t.Fatalf("a complete checklist: %v", err)
	}

	access.GoLiveFailWith(errors.New("accounts is down"))
	_, err = svc.CreateApiClient(ctx, tenant, user, "live again", "live", []string{"sms:send"}, nil, nil, nil, nil)
	if err == nil || errors.Is(err, app.ErrGoLiveIncomplete) {
		t.Fatalf("accounts down: %v", err)
	}
	_ = uuid.Nil
}
