//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// approvedShortcode is a live shortcode approved on Safaricom with the
// option given; Airtel is withdrawn so it doesn't get in the way.
func (h *harness) approvedShortcode(t *testing.T, a account, opt app.OptionInput) app.Application {
	t.Helper()
	ctx := context.Background()
	st := h.newStaff()
	x := h.submittedCode(t, a, "shortcode")
	if _, err := h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, []string{"AIRTEL_KE"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.StartSourcing(ctx, st, x.ID, "SAFARICOM"); err != nil {
		t.Fatal(err)
	}
	tk, err := h.svc.OfferOptions(ctx, st, x.ID, "SAFARICOM", []app.OptionInput{opt})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ChooseOption(ctx, a.asManager(), a.id, x.ID, "SAFARICOM", item(t, tk.Application, "SAFARICOM").Options[0].ID); err != nil {
		t.Fatal(err)
	}
	h.verified(t, st, x.ID)
	tk, err = h.svc.Approve(ctx, st, x.ID, "SAFARICOM")
	if err != nil {
		t.Fatal(err)
	}
	return tk.Application
}

var fee = app.OptionInput{Code: "29001", SetupFeeMinor: 500000, RecurringFeeMinor: 100000, Interval: "month", PricesIncludeTax: true}

// billingEvent is an event as billing publishes it.
func billingEvent(t *testing.T, eventType string, tenant uuid.UUID, data map[string]any) []byte {
	t.Helper()
	data["tenant_id"] = tenant
	env, err := events.New(uuid.New(), eventType, 1, tenant, time.Now().UTC(), "", data)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sourceKey(it app.Item) string { return "application_item:" + it.ID.String() }

func TestPayment_TheInvoice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x := h.approvedShortcode(t, a, fee)
	saf := item(t, x, "SAFARICOM")
	if saf.State != domain.StateAwaitingPayment {
		t.Fatalf("approved %+v", saf)
	}
	if _, _, ok := h.billing.Invoice(sourceKey(saf)); ok {
		t.Fatal("invoiced inside the approval's transaction")
	}

	h.billing.FailWith(errors.New("billing down"))
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatalf("a sweep with billing down fails: %v", err)
	}
	h.billing.FailWith(nil)
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	id, req, ok := h.billing.Invoice(sourceKey(saf))
	if !ok || h.billing.Issued != 1 {
		t.Fatalf("invoiced %v, %d times", ok, h.billing.Issued)
	}
	if req.TenantID != a.id || req.AmountMinor != 500000 || !req.PricesIncludeTax || req.RevenueCode != "shortcode" ||
		req.Currency != "KES" || req.PaymentTermsDays != 7 || !strings.Contains(req.Description, "29001") || !strings.Contains(req.Description, "SAFARICOM") {
		t.Fatalf("the invoice asked for %+v", req)
	}
	if n := h.count(t, `SELECT count(*) FROM application_items WHERE id = $1 AND invoice_id = $2 AND payment_due_at IS NULL`, saf.ID, id); n != 1 {
		t.Fatal("the item doesn't name its invoice (or its window started before delivery)")
	}

	t.Run("no billing profile yet: tried again", func(t *testing.T) {
		b := h.newAccount("business")
		h.billing.NoProfile(b.id, true)
		y := h.approvedShortcode(t, b, fee)
		if _, err := h.svc.RunPayments(ctx); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := h.billing.Invoice(sourceKey(item(t, y, "SAFARICOM"))); ok {
			t.Fatal("invoiced with no profile")
		}
		h.billing.NoProfile(b.id, false)
		if _, err := h.svc.RunPayments(ctx); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := h.billing.Invoice(sourceKey(item(t, y, "SAFARICOM"))); !ok {
			t.Fatal("not invoiced once the profile exists")
		}
	})

	t.Run("delivery starts the window", func(t *testing.T) {
		due := h.clock.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Second)
		ev := billingEvent(t, "invoice.issued", a.id, map[string]any{"invoice_id": id, "due_at": due.Format(time.RFC3339)})
		for range 3 {
			if err := h.svc.HandleBillingEvent(ctx, ev); err != nil {
				t.Fatal(err)
			}
		}
		if n := h.count(t, `SELECT count(*) FROM application_items WHERE id = $1 AND payment_due_at = $2`, saf.ID, due); n != 1 {
			t.Fatal("the window doesn't end at the invoice's due date")
		}
		if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "invoice.issued", a.id, map[string]any{"invoice_id": uuid.New(),
			"due_at": due.Format(time.RFC3339)})); err != nil {
			t.Fatalf("another service's invoice: %v", err)
		}
	})
}

func TestPayment_PaidActivatesOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x := h.approvedShortcode(t, a, fee)
	saf := item(t, x, "SAFARICOM")
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	id, _, _ := h.billing.Invoice(sourceKey(saf))
	paid := billingEvent(t, "invoice.paid", a.id, map[string]any{"invoice_id": id, "total_minor": 500000, "paid_minor": 500000, "credited_minor": 0})

	// Delivered twice, and twenty copies of another delivery at once.
	for range 2 {
		if err := h.svc.HandleBillingEvent(ctx, paid); err != nil {
			t.Fatal(err)
		}
	}
	again := billingEvent(t, "invoice.paid", a.id, map[string]any{"invoice_id": id, "total_minor": 500000, "paid_minor": 500000, "credited_minor": 0})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.svc.HandleBillingEvent(ctx, again); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	got, err := h.svc.Get(ctx, a.asReader(), a.id, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s := item(t, got, "SAFARICOM").State; s != domain.StateActive {
		t.Fatalf("paid, then %s", s)
	}
	activations := h.events(t, "billable_asset.activated")
	if len(activations) != 1 {
		t.Fatalf("%d billable_asset.activated for one payment delivered 22 times", len(activations))
	}
	assertEventValid(t, activations[0])
	var d map[string]any
	if err := json.Unmarshal(activations[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"asset_type": "application_item", "source_id": saf.ID.String(), "kind": "shortcode", "label": "29001",
		"country_code": "KE", "operator_code": "SAFARICOM", "revenue_code": "shortcode", "currency": "KES", "fee_minor": float64(100000),
		"prices_include_tax": true, "interval": "month", "billing_starts_on": "2026-12-09"}
	for k, v := range want {
		if d[k] != v {
			t.Errorf("%s = %v, want %v", k, d[k], v)
		}
	}
	tk, _ := h.svc.Ticket(ctx, h.newStaff(), x.ID)
	if tk.ClosedAt == nil {
		t.Fatal("the ticket stays open with every network active or ended")
	}

	t.Run("a credit that clears it isn't a payment", func(t *testing.T) {
		b := h.newAccount("business")
		y := h.approvedShortcode(t, b, fee)
		if _, err := h.svc.RunPayments(ctx); err != nil {
			t.Fatal(err)
		}
		yid, _, _ := h.billing.Invoice(sourceKey(item(t, y, "SAFARICOM")))
		if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "invoice.paid", b.id, map[string]any{"invoice_id": yid,
			"total_minor": 500000, "paid_minor": 0, "credited_minor": 500000})); err != nil {
			t.Fatal(err)
		}
		got, _ := h.svc.Get(ctx, b.asReader(), b.id, y.ID)
		if s := item(t, got, "SAFARICOM").State; s != domain.StateAwaitingPayment {
			t.Fatalf("a credit activated it: %s", s)
		}
	})
}

func TestPayment_ZeroSetupFeeActivatesAtApproval(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	free := fee
	free.SetupFeeMinor = 0
	x := h.approvedShortcode(t, a, free)
	if s := item(t, x, "SAFARICOM").State; s != domain.StateActive {
		t.Fatalf("approved with no setup fee: %s", s)
	}
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	if h.billing.Issued != 0 {
		t.Fatal("invoiced a zero setup fee")
	}
	if n := len(h.events(t, "billable_asset.activated")); n != 1 {
		t.Fatalf("%d activations", n)
	}
}

func TestPayment_TheWindowLapses(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x := h.approvedShortcode(t, a, fee)
	saf := item(t, x, "SAFARICOM")
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	id, _, _ := h.billing.Invoice(sourceKey(saf))
	due := h.clock.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Second)
	if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "invoice.issued", a.id, map[string]any{"invoice_id": id,
		"due_at": due.Format(time.RFC3339)})); err != nil {
		t.Fatal(err)
	}
	before := len(h.events(t, "application.status_changed"))

	h.clock.Set(due.Add(-time.Second))
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.billing.Credited(sourceKey(saf)); ok {
		t.Fatal("credited a second early")
	}
	h.clock.Set(due)
	h.billing.FailWith(errors.New("billing down"))
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	h.billing.FailWith(nil)
	got, _ := h.svc.Get(ctx, a.asReader(), a.id, x.ID)
	if s := item(t, got, "SAFARICOM").State; s != domain.StateAwaitingPayment {
		t.Fatalf("lapsed with billing down: %s", s)
	}
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	if reason, ok := h.billing.Credited(sourceKey(saf)); !ok || reason != "Payment window lapsed" {
		t.Fatalf("credited %v %q", ok, reason)
	}
	got, _ = h.svc.Get(ctx, a.asReader(), a.id, x.ID)
	lapsed := item(t, got, "SAFARICOM")
	if lapsed.State != domain.StateLapsed || len(lapsed.Options) != 0 || lapsed.Reason == nil {
		t.Fatalf("after the window %+v", lapsed)
	}
	evs := h.events(t, "application.status_changed")[before:]
	if len(evs) != 1 {
		t.Fatalf("%d events for the lapse", len(evs))
	}
	assertEventValid(t, evs[0])
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(h.events(t, "application.status_changed")) - before; n != 1 {
		t.Fatal("lapsed twice")
	}

	t.Run("a payment first: no lapse", func(t *testing.T) {
		b := h.newAccount("business")
		y := h.approvedShortcode(t, b, fee)
		ysaf := item(t, y, "SAFARICOM")
		if _, err := h.svc.RunPayments(ctx); err != nil {
			t.Fatal(err)
		}
		yid, _, _ := h.billing.Invoice(sourceKey(ysaf))
		if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "invoice.issued", b.id, map[string]any{"invoice_id": yid,
			"due_at": h.clock.Now().UTC().Format(time.RFC3339)})); err != nil {
			t.Fatal(err)
		}
		h.billing.MarkPaid(sourceKey(ysaf))
		if _, err := h.svc.RunPayments(ctx); err != nil {
			t.Fatal(err)
		}
		got, _ := h.svc.Get(ctx, b.asReader(), b.id, y.ID)
		if s := item(t, got, "SAFARICOM").State; s != domain.StateAwaitingPayment {
			t.Fatalf("a part-paid invoice's item lapsed: %s", s)
		}
	})
}

func TestPayment_WithdrawnWhileAwaiting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x := h.approvedShortcode(t, a, fee)
	saf := item(t, x, "SAFARICOM")
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	h.billing.MarkPaid(sourceKey(saf))
	_, err := h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, []string{"SAFARICOM"}, "")
	wantCode(t, err, problem.VAL4035)

	b := h.newAccount("business")
	y := h.approvedShortcode(t, b, fee)
	ysaf := item(t, y, "SAFARICOM")
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.svc.Withdraw(ctx, b.asManager(), b.id, y.ID, nil, "Changed our minds")
	if err != nil {
		t.Fatal(err)
	}
	if s := item(t, got, "SAFARICOM").State; s != domain.StateWithdrawn {
		t.Fatalf("withdrawn %s", s)
	}
	if _, ok := h.billing.Credited(sourceKey(ysaf)); !ok {
		t.Fatal("its invoice wasn't credited")
	}
}

func TestPayment_BillingSuspends(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	free := fee
	free.SetupFeeMinor = 0
	x := h.approvedShortcode(t, a, free)
	saf := item(t, x, "SAFARICOM")
	asset := map[string]any{"source_type": "application_item", "source_id": saf.ID}
	suspended := billingEvent(t, "asset.suspended", a.id, asset)
	for range 2 {
		if err := h.svc.HandleBillingEvent(ctx, suspended); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := h.svc.Get(ctx, a.asReader(), a.id, x.ID)
	if it := item(t, got, "SAFARICOM"); it.State != domain.StateSuspended || it.Reason == nil {
		t.Fatalf("suspended %+v", it)
	}
	if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "asset.reactivated", a.id, map[string]any{"source_type": "application_item",
		"source_id": saf.ID})); err != nil {
		t.Fatal(err)
	}
	got, _ = h.svc.Get(ctx, a.asReader(), a.id, x.ID)
	if s := item(t, got, "SAFARICOM").State; s != domain.StateActive {
		t.Fatalf("reactivated %s", s)
	}
	// Another producer's asset, and an unreadable event, change nothing.
	if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "asset.suspended", a.id, map[string]any{"source_type": "ussd_code",
		"source_id": saf.ID})); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.HandleBillingEvent(ctx, []byte("nope")); err != nil {
		t.Fatal(err)
	}
	got, _ = h.svc.Get(ctx, a.asReader(), a.id, x.ID)
	if s := item(t, got, "SAFARICOM").State; s != domain.StateActive {
		t.Fatalf("another producer's event moved it: %s", s)
	}
}

func TestPayment_SandboxPaysOnItsOwn(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sb := h.newAccount("sandbox")
	c := sb.asClient(app.EnvSandbox)
	req := sb.senderID()
	req.DocumentIDs, req.Networks = nil, []string{"SAFARICOM"}
	x, err := h.svc.Create(ctx, c, sb.id, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Submit(ctx, c, sb.id, x.ID); err != nil {
		t.Fatal(err)
	}
	// The payment sweep runs between every sandbox step, so it sees the
	// item while it's approved and awaiting payment.
	for range 3 {
		h.clock.Advance(sandboxDelay)
		if _, err := h.svc.RunSandbox(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.RunPayments(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := h.svc.Get(ctx, c, sb.id, x.ID)
	if s := item(t, got, "SAFARICOM").State; s != domain.StateActive {
		t.Fatalf("a sandbox sender ID ends %s", s)
	}
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	if h.billing.Issued != 0 || len(h.events(t, "billable_asset.activated")) != 0 {
		t.Fatal("a sandbox application reached billing")
	}
}
