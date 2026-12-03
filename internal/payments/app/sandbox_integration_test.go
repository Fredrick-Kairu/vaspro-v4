//go:build integration

package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/daraja"
)

// The payments sandbox (task 8.2c, OQ-37): a sandbox API client's
// top-ups go to the STK simulator, in sandbox money, scripted by the
// amount's last digit, and only to the reserved numbers.

func newSandboxHarness(t *testing.T) *stkHarness {
	t.Helper()
	sb, err := packs.LoadSandbox("../../../packs/sandbox.schema.json", "../../../packs/ke/sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var sim *adapters.STKSimulator
	sh := newSTKHarness(t, func(d *app.Deps) {
		sim = adapters.NewSTKSimulator(sb, d.Clock, daraja.EAT)
		d.Rails[app.SandboxRail] = sim
		d.Sandboxes = map[string]*packs.Sandbox{"KE": sb}
		d.CheckoutSecret = checkoutSecret
	})
	sim.Deliver(sh.svc.ReceiveSandboxSTKCallback)
	return sh
}

func (sh *stkHarness) sandboxClient() app.Client {
	c := app.Client{ID: uuid.New(), Tenant: uuid.New(), Environment: environment.Sandbox}
	sh.accounts.SetAccount(c.Tenant, "KE", "KES")
	return c
}

const reservedPayer = "+254700000001"

func TestSandboxTopup_EachDigit(t *testing.T) {
	sh := newSandboxHarness(t)
	ctx := context.Background()
	c := sh.sandboxClient()

	ids := map[int64]uuid.UUID{}
	for whole := int64(100); whole <= 109; whole++ {
		top, err := sh.svc.StartClientTopup(ctx, c, c.Tenant, uuid.NewString(), whole*100, reservedPayer)
		if err != nil {
			t.Fatalf("%d: %v", whole, err)
		}
		if top.Currency != "XTS" {
			t.Fatalf("%d: a sandbox top-up in %s", whole, top.Currency)
		}
		ids[whole] = top.ID
	}
	// 102 is never answered: pending until the sweep gives up on it.
	sh.clk.Advance(app.DefaultSTKExpiry + time.Second)
	sh.sweep(t)
	sh.clk.Advance(app.DefaultSTKGiveUp)
	sh.sweep(t)

	for whole, want := range map[int64]string{
		100: "succeeded", 101: "failed PAY-6505", 102: "expired PAY-6508", 103: "cancelled PAY-6503",
		104: "failed PAY-6506", 105: "failed PAY-6504", 106: "succeeded", 107: "succeeded", 108: "succeeded", 109: "succeeded",
	} {
		got, err := sh.svc.GetClientTopup(ctx, c, c.Tenant, ids[whole])
		if err != nil {
			t.Fatal(err)
		}
		if st := got.Status + map[bool]string{true: " " + got.ErrorCode, false: ""}[got.ErrorCode != ""]; st != want {
			t.Errorf("%d: %s, want %s", whole, st, want)
		}
	}
	t.Run("credited in sandbox money from the sandbox rail, never through Daraja", func(t *testing.T) {
		var credited int64
		for _, p := range sh.ledger.Postings() {
			if p.Currency != "XTS" || p.Rail != app.SandboxRail || p.TenantID != c.Tenant {
				t.Fatalf("a sandbox posting %+v", p)
			}
			credited += p.AmountMinor
		}
		if credited != (100+106+107+108+109)*100 {
			t.Fatalf("credited %d", credited)
		}
		if sh.daraja.Pushes() != 0 {
			t.Fatalf("Daraja got %d pushes", sh.daraja.Pushes())
		}
	})
	t.Run("the events say sandbox", func(t *testing.T) { // task 8.2d
		for typ, id := range map[string]uuid.UUID{"payment_intent.succeeded": ids[100], "payment_intent.failed": ids[101]} {
			if data := assertEventValid(t, sh.harness, typ, id); data["environment"] != "sandbox" {
				t.Errorf("%s says %v", typ, data["environment"])
			}
		}
	})
}

func TestSandboxTopup_Rules(t *testing.T) {
	sh := newSandboxHarness(t)
	ctx := context.Background()
	c := sh.sandboxClient()

	_, err := sh.svc.StartClientTopup(ctx, c, c.Tenant, uuid.NewString(), 10000, "+254712000001") // made up, outside the block
	wantErr(t, err, app.ErrNotReserved)
	live := c
	live.Environment = environment.Live
	_, err = sh.svc.StartClientTopup(ctx, live, c.Tenant, uuid.NewString(), 10000, reservedPayer)
	wantErr(t, err, app.ErrLiveClientTopups)
	_, err = sh.svc.StartClientTopup(ctx, c, uuid.New(), uuid.NewString(), 10000, reservedPayer)
	wantErr(t, err, app.ErrNotFound)
	if n := count(t, sh.harness, `SELECT count(*) FROM payment_intents`); n != 0 {
		t.Fatalf("refusals recorded %d intents", n)
	}

	t.Run("the sandbox paybill has no statement to reconcile", func(t *testing.T) {
		staff := sh.staff.Add("ops@example.com")
		_, err := sh.svc.ImportStatement(ctx, staff, uuid.MustParse(app.SandboxRailAccountID), "2026-11-10", []byte(strings.Join(domain.StatementHeader, ",")+"\n")) // a valid, empty day
		wantErr(t, err, app.ErrValidation)
		if n := count(t, sh.harness, `SELECT count(*) FROM statement_imports`); n != 0 {
			t.Fatalf("%d imports", n)
		}
	})
	t.Run("the sandbox intake takes callbacks for the sandbox paybill only", func(t *testing.T) {
		err := sh.svc.ReceiveSandboxSTKCallback(ctx, sh.paybill, []byte(`{"Body":{"stkCallback":{"ResultCode":0}}}`))
		wantErr(t, err, app.ErrBadCallback)
		if n := count(t, sh.harness, `SELECT count(*) FROM stk_callbacks`); n != 0 {
			t.Fatalf("recorded %d callbacks", n)
		}
	})
	t.Run("a dashboard top-up stays live and goes to Daraja", func(t *testing.T) {
		user, tenant := sh.client()
		top := sh.start(t, user, tenant, 10000)
		if top.Currency != "KES" || sh.daraja.Pushes() != 1 {
			t.Fatalf("%+v, %d pushes", top, sh.daraja.Pushes())
		}
		c := app.Client{ID: uuid.New(), Tenant: tenant, Environment: environment.Sandbox}
		_, err := sh.svc.GetClientTopup(ctx, c, tenant, top.ID)
		wantErr(t, err, app.ErrNotFound) // a sandbox client never reads a live top-up
	})
}

func TestSandboxCheckout(t *testing.T) {
	sh := newSandboxHarness(t)
	ctx := context.Background()
	c := sh.sandboxClient()

	link, err := sh.svc.CreateClientCheckoutLink(ctx, c, c.Tenant, 25000, time.Hour)
	if err != nil || link.Currency != "XTS" {
		t.Fatalf("%+v, %v", link, err)
	}
	view, err := sh.svc.GetCheckout(ctx, link.Token)
	if err != nil || view.Currency != "XTS" || view.Payee != "VASPRO Sandbox" {
		t.Fatalf("%+v, %v", view, err)
	}
	_, err = sh.svc.PayCheckout(ctx, link.Token, uuid.NewString(), "+254712000001")
	wantErr(t, err, app.ErrNotReserved)
	// 250 ends in 0: succeeds, through the simulator.
	top, err := sh.svc.PayCheckout(ctx, link.Token, uuid.NewString(), reservedPayer)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := sh.svc.GetCheckoutPayment(ctx, link.Token, top.ID); got.Status != "succeeded" {
		t.Fatalf("%+v", got)
	}
	if view, _ := sh.svc.GetCheckout(ctx, link.Token); view.Status != "paid" {
		t.Fatalf("the link after paying: %s", view.Status)
	}
	if sh.daraja.Pushes() != 0 {
		t.Fatal("a sandbox link reached Daraja")
	}
}
