//go:build integration

package app_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

// Live API top-ups' guardrails (task 8.2c-2, OQ-38): the payer allowlist
// (dashboard only, billing:manage and step-up, at most 20, an event per
// change), KE's per-request maximum (KES 150,000) and rolling-hour limit
// (10 per account).

func newLiveHarness(t *testing.T) *stkHarness {
	t.Helper()
	return newSTKHarness(t, func(d *app.Deps) { d.Limiter = adapters.NewRedisTopupLimiter(testkit.StartRedis(t)) })
}

// admin is a billing:manage user of tenant with a fresh step-up.
func (sh *stkHarness) admin(t *testing.T) (user, session, tenant uuid.UUID) {
	t.Helper()
	user, tenant = sh.client()
	session = uuid.New()
	sh.staff.StepUp(user, session)
	return user, session, tenant
}

func TestPayerAllowlist(t *testing.T) {
	sh := newLiveHarness(t)
	ctx := context.Background()
	user, session, tenant := sh.admin(t)

	p, created, err := sh.svc.AddPayer(ctx, user, session, tenant, "+254700000001")
	if err != nil || !created || p.Phone != "+254700000001" || p.CreatedBy != user {
		t.Fatalf("%+v %v %v", p, created, err)
	}
	data := assertEventValid(t, sh.harness, "payer_allowlist.changed", p.ID)
	if data["action"] != "added" || data["entries"] != float64(1) || data["environment"] != "live" {
		t.Fatalf("the event %v", data)
	}
	if _, ok := data["phone"]; ok {
		t.Fatal("the event carries the number")
	}
	again, created, err := sh.svc.AddPayer(ctx, user, session, tenant, "+254700000001")
	if err != nil || created || again.ID != p.ID {
		t.Fatalf("adding it again: %+v %v %v", again, created, err)
	}
	if n := count(t, sh.harness, `SELECT count(*) FROM outbox_events WHERE event_type = 'payer_allowlist.changed'`); n != 1 {
		t.Fatalf("%d events for one change", n)
	}

	t.Run("refusals write nothing", func(t *testing.T) {
		reader, other := uuid.New(), uuid.New()
		sh.accounts.Grant(reader, tenant, "KE", "KES", app.PermBillingRead)
		stale := uuid.New() // a session with no step-up
		for name, c := range map[string]struct {
			user, session uuid.UUID
			phone         string
			want          error
		}{
			"a reader":            {reader, session, "+254700000002", app.ErrPermissionDenied},
			"no fresh step-up":    {user, stale, "+254700000002", app.ErrStepUpRequired},
			"a stranger":          {other, session, "+254700000002", app.ErrNotFound},
			"not a Kenyan number": {user, session, "+255700000002", app.ErrValidation},
			"not E.164":           {user, session, "0700000002", app.ErrValidation},
		} {
			_, _, err := sh.svc.AddPayer(ctx, c.user, c.session, tenant, c.phone)
			if !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", name, err, c.want)
			}
		}
		if n := count(t, sh.harness, `SELECT count(*) FROM payer_allowlist`); n != 1 {
			t.Fatalf("%d numbers", n)
		}
	})
	t.Run("at most 20", func(t *testing.T) {
		for i := 2; i <= 20; i++ {
			if _, _, err := sh.svc.AddPayer(ctx, user, session, tenant, phoneN(i)); err != nil {
				t.Fatal(err)
			}
		}
		_, _, err := sh.svc.AddPayer(ctx, user, session, tenant, phoneN(21))
		wantErr(t, err, app.ErrAllowlistFull)
		list, err := sh.svc.ListPayers(ctx, user, tenant)
		if err != nil || len(list) != 20 || list[0].ID != p.ID {
			t.Fatalf("%d listed, %v", len(list), err)
		}
	})
	t.Run("removal needs step-up and writes its event", func(t *testing.T) {
		wantErr(t, sh.svc.RemovePayer(ctx, user, uuid.New(), tenant, p.ID), app.ErrStepUpRequired)
		sh.clk.Advance(time.Second) // so the removal's event is the newest for the entry
		if err := sh.svc.RemovePayer(ctx, user, session, tenant, p.ID); err != nil {
			t.Fatal(err)
		}
		wantErr(t, sh.svc.RemovePayer(ctx, user, session, tenant, p.ID), app.ErrNotFound)
		data := assertEventValid(t, sh.harness, "payer_allowlist.changed", p.ID)
		if data["action"] != "removed" || data["entries"] != float64(19) {
			t.Fatalf("%v", data)
		}
	})
	t.Run("another account sees none of it", func(t *testing.T) {
		u2, t2 := sh.client()
		list, err := sh.svc.ListPayers(ctx, u2, t2)
		if err != nil || len(list) != 0 {
			t.Fatalf("%d, %v", len(list), err)
		}
	})
}

func phoneN(i int) string { return "+2547000000" + string(rune('0'+i/10)) + string(rune('0'+i%10)) }

func TestLiveClientTopup_Guardrails(t *testing.T) {
	sh := newLiveHarness(t)
	ctx := context.Background()
	user, session, tenant := sh.admin(t)
	live := app.Client{ID: uuid.New(), Tenant: tenant, Environment: environment.Live}
	if _, _, err := sh.svc.AddPayer(ctx, user, session, tenant, payer); err != nil {
		t.Fatal(err)
	}

	t.Run("a payer not on the allowlist is VAL-4030, before any push", func(t *testing.T) {
		_, err := sh.svc.StartClientTopup(ctx, live, tenant, uuid.NewString(), 10000, "+254700000002")
		wantErr(t, err, app.ErrPayerNotAllowed)
	})
	t.Run("over KES 150,000 is PAY-6509, exactly 150,000 goes", func(t *testing.T) {
		_, err := sh.svc.StartClientTopup(ctx, live, tenant, uuid.NewString(), 15000100, payer)
		wantErr(t, err, app.ErrOverAPIMaximum)
		top, err := sh.svc.StartClientTopup(ctx, live, tenant, uuid.NewString(), 15000000, payer)
		if err != nil || top.Currency != "KES" {
			t.Fatalf("%+v, %v", top, err)
		}
	})
	if sh.daraja.Pushes() != 1 {
		t.Fatalf("%d pushes: refusals reached Daraja", sh.daraja.Pushes())
	}

	t.Run("10 an hour per account; the 11th says when to retry", func(t *testing.T) {
		key := uuid.NewString()
		for i := 2; i <= 10; i++ { // the 150,000 above was the first
			k := uuid.NewString()
			if i == 2 {
				k = key
			}
			if _, err := sh.svc.StartClientTopup(ctx, live, tenant, k, 10000, payer); err != nil {
				t.Fatalf("top-up %d: %v", i, err)
			}
		}
		// A replayed key is the same top-up: not counted again.
		if _, err := sh.svc.StartClientTopup(ctx, live, tenant, key, 10000, payer); err != nil {
			t.Fatalf("a replay: %v", err)
		}
		// Another client of the account shares the count.
		other := live
		other.ID = uuid.New()
		_, err := sh.svc.StartClientTopup(ctx, other, tenant, uuid.NewString(), 10000, payer)
		var tm *app.TooManyTopups
		if !errors.As(err, &tm) || tm.RetryAfter <= 0 || tm.RetryAfter > time.Hour {
			t.Fatalf("the 11th: %v", err)
		}
		if sh.daraja.Pushes() != 10 {
			t.Fatalf("%d pushes", sh.daraja.Pushes())
		}
		sh.clk.Advance(time.Hour)
		if _, err := sh.svc.StartClientTopup(ctx, other, tenant, uuid.NewString(), 10000, payer); err != nil {
			t.Fatalf("an hour on: %v", err)
		}
	})
	t.Run("a refusal before the push gives its count back", func(t *testing.T) {
		u3, s3, t3 := sh.admin(t)
		c3 := app.Client{ID: uuid.New(), Tenant: t3, Environment: environment.Live}
		if _, _, err := sh.svc.AddPayer(ctx, u3, s3, t3, payer); err != nil {
			t.Fatal(err)
		}
		for range 10 { // cents: refused by the top-up's own rules, after the guardrails
			_, err := sh.svc.StartClientTopup(ctx, c3, t3, uuid.NewString(), 10050, payer)
			wantErr(t, err, app.ErrValidation)
		}
		if _, err := sh.svc.StartClientTopup(ctx, c3, t3, uuid.NewString(), 10000, payer); err != nil {
			t.Fatalf("refusals used up the hour: %v", err)
		}
	})
	t.Run("dashboard top-ups aren't limited by the allowlist or the maximum", func(t *testing.T) {
		top, err := sh.svc.StartTopup(ctx, user, tenant, uuid.NewString(), 20000000, "+254700000002")
		if err != nil || top.Currency != "KES" {
			t.Fatalf("%+v, %v", top, err)
		}
	})
	t.Run("a live link is held to the maximum", func(t *testing.T) {
		sh2 := newSTKHarness(t, func(d *app.Deps) {
			d.Limiter = adapters.NewRedisTopupLimiter(testkit.StartRedis(t))
			d.CheckoutSecret = checkoutSecret
		})
		_, t2 := sh2.client()
		c2 := app.Client{ID: uuid.New(), Tenant: t2, Environment: environment.Live}
		_, err := sh2.svc.CreateClientCheckoutLink(ctx, c2, t2, 15000100, time.Hour)
		wantErr(t, err, app.ErrOverAPIMaximum)
		link, err := sh2.svc.CreateClientCheckoutLink(ctx, c2, t2, 15000000, time.Hour)
		if err != nil || link.Currency != "KES" {
			t.Fatalf("%+v, %v", link, err)
		}
	})
}

// TestPayerAllowlist_ConcurrentAdds: 30 numbers added at once to an
// empty allowlist leave exactly 20 (the per-account lock).
func TestPayerAllowlist_ConcurrentAdds(t *testing.T) {
	sh := newLiveHarness(t)
	ctx := context.Background()
	user, session, tenant := sh.admin(t)
	warmPool(t, sh.app)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 1; i <= 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, _ = sh.svc.AddPayer(ctx, user, session, tenant, "+254700000"+string(rune('0'+i/100))+string(rune('0'+i/10%10))+string(rune('0'+i%10)))
		}()
	}
	close(start)
	wg.Wait()
	if n := count(t, sh.harness, `SELECT count(*) FROM payer_allowlist WHERE tenant_id = $1`, tenant); n != 20 {
		t.Fatalf("%d numbers, want 20", n)
	}
}
