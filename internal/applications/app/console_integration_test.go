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
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// noFee activates at approval, with no invoice.
var noFee = app.OptionInput{Code: "29009", SetupFeeMinor: 0, RecurringFeeMinor: 100000, Interval: "month", PricesIncludeTax: true}

// activeShortcode is a live shortcode active on Safaricom.
func (h *harness) activeShortcode(t *testing.T, a account) (app.Application, app.Item) {
	t.Helper()
	x := h.approvedShortcode(t, a, noFee)
	it := item(t, x, "SAFARICOM")
	if it.State != domain.StateActive {
		t.Fatalf("not active: %+v", it)
	}
	return x, it
}

// applyingCode is a live shortcode the client chose on Safaricom, in
// applying, its checklist verified.
func (h *harness) applyingCode(t *testing.T, a account) app.Application {
	t.Helper()
	x := h.applyingCodeOpen(t, a)
	h.verified(t, h.newStaff(), x.ID)
	return x
}

// applyingCodeOpen is applyingCode with its checklist still open.
func (h *harness) applyingCodeOpen(t *testing.T, a account) app.Application {
	t.Helper()
	x := h.offered(t, a, a.asManager())
	x, err := h.svc.ChooseOption(context.Background(), a.asManager(), a.id, x.ID, "SAFARICOM", item(t, x, "SAFARICOM").Options[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// released is the billable_asset.released events for an item.
func (h *harness) released(t *testing.T, it uuid.UUID) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range h.events(t, "billable_asset.released") {
		assertEventValid(t, e)
		var d map[string]any
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d["source_id"] == it.String() {
			out = append(out, d)
		}
	}
	return out
}

func codeOf(err error) problem.Code {
	var p *problem.Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return ""
}

// TestStaff_SuspendReactivateExpire: staff suspend for misuse and
// reactivate what they suspended; billing's suspension is billing's to
// lift; expiring releases the asset once (task 10.7a, OQ-56).
func TestStaff_SuspendReactivateExpire(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	st := h.newStaff()
	x, saf := h.activeShortcode(t, a)
	misuse := "Messages sent to people who never opted in."

	stale := app.Staff{User: st.User, Session: uuid.New()}
	if _, err := h.svc.Suspend(ctx, stale, x.ID, "SAFARICOM", misuse); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("no step-up: %v", err)
	}
	if _, err := h.svc.Suspend(ctx, st, x.ID, "SAFARICOM", " "); codeOf(err) != problem.VAL4000 {
		t.Fatalf("no reason: %v", err)
	}
	if _, err := h.svc.Suspend(ctx, app.Staff{User: a.manager, Session: uuid.New()}, x.ID, "SAFARICOM", misuse); !errors.Is(err, app.ErrStaffOnly) {
		t.Fatalf("not staff: %v", err)
	}
	tk, err := h.svc.Suspend(ctx, st, x.ID, "SAFARICOM", misuse)
	if err != nil {
		t.Fatal(err)
	}
	if it := item(t, tk.Application, "SAFARICOM"); it.State != domain.StateSuspended || it.Reason == nil || *it.Reason != misuse {
		t.Fatalf("suspended %+v", it)
	}
	if last := tk.History[len(tk.History)-1]; last.Event != "suspend" || last.Actor != "staff" || *last.ActorID != st.User {
		t.Fatalf("history %+v", last)
	}
	if _, err := h.svc.Suspend(ctx, st, x.ID, "SAFARICOM", misuse); codeOf(err) != problem.VAL4035 {
		t.Fatalf("suspended twice: %v", err)
	}
	// Billing's reactivation doesn't lift staff's suspension.
	if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "asset.reactivated", a.id, map[string]any{"source_type": "application_item", "source_id": saf.ID})); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.svc.Get(ctx, a.asReader(), a.id, x.ID); item(t, got, "SAFARICOM").State != domain.StateSuspended {
		t.Fatal("billing lifted staff's suspension")
	}
	if tk, err = h.svc.Reactivate(ctx, st, x.ID, "SAFARICOM"); err != nil || item(t, tk.Application, "SAFARICOM").State != domain.StateActive {
		t.Fatalf("reactivated: %v", err)
	}

	t.Run("billing's suspension is billing's to lift", func(t *testing.T) {
		if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "asset.suspended", a.id, map[string]any{"source_type": "application_item", "source_id": saf.ID})); err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.Reactivate(ctx, st, x.ID, "SAFARICOM"); codeOf(err) != problem.VAL4035 {
			t.Fatalf("staff lifted billing's suspension: %v", err)
		}
		if err := h.svc.HandleBillingEvent(ctx, billingEvent(t, "asset.reactivated", a.id, map[string]any{"source_type": "application_item", "source_id": saf.ID})); err != nil {
			t.Fatal(err)
		}
		if got, _ := h.svc.Get(ctx, a.asReader(), a.id, x.ID); item(t, got, "SAFARICOM").State != domain.StateActive {
			t.Fatal("billing's reactivation didn't lift its suspension")
		}
	})

	t.Run("expired once, released once", func(t *testing.T) {
		if _, err := h.svc.Expire(ctx, stale, x.ID, "SAFARICOM", "Not renewing"); !errors.Is(err, app.ErrStepUpRequired) {
			t.Fatalf("no step-up: %v", err)
		}
		h.clock.Set(time.Date(2026, 12, 20, 22, 0, 0, 0, time.UTC)) // 21 Dec in Nairobi
		tk, err := h.svc.Expire(ctx, st, x.ID, "SAFARICOM", "The client asked not to renew it.")
		if err != nil {
			t.Fatal(err)
		}
		if it := item(t, tk.Application, "SAFARICOM"); it.State != domain.StateExpired {
			t.Fatalf("expired %+v", it)
		}
		if _, err := h.svc.Expire(ctx, st, x.ID, "SAFARICOM", "again"); codeOf(err) != problem.VAL4035 {
			t.Fatalf("expired twice: %v", err)
		}
		rel := h.released(t, saf.ID)
		if len(rel) != 1 || rel[0]["released_on"] != "2026-12-21" || rel[0]["asset_type"] != "application_item" || rel[0]["tenant_id"] != a.id.String() {
			t.Fatalf("released %v", rel)
		}
	})
	t.Run("only an active or suspended network", func(t *testing.T) {
		b := h.newAccount("business")
		y := h.approvedShortcode(t, b, fee) // awaiting payment
		if _, err := h.svc.Suspend(ctx, st, y.ID, "SAFARICOM", misuse); codeOf(err) != problem.VAL4035 {
			t.Fatalf("suspended while awaiting payment: %v", err)
		}
		if _, err := h.svc.Expire(ctx, st, y.ID, "SAFARICOM", "x"); codeOf(err) != problem.VAL4035 {
			t.Fatalf("expired while awaiting payment: %v", err)
		}
		if _, err := h.svc.Reactivate(ctx, st, y.ID, "SAFARICOM"); codeOf(err) != problem.VAL4035 {
			t.Fatalf("reactivated while awaiting payment: %v", err)
		}
	})
}

// TestRenewals: the operator's expiry date; the renewal due once, the
// renewal's new date clearing it; an unrenewed network expired at its
// date, released once, however many sweeps run at once (task 10.7a).
func TestRenewals(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st := h.newStaff()
	a := h.newAccount("business")
	x, saf := h.activeShortcode(t, a)
	expires := time.Date(2027, 12, 11, 0, 0, 0, 0, time.UTC)

	if _, err := h.svc.SetOperatorExpiry(ctx, st, x.ID, "SAFARICOM", time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)); codeOf(err) != problem.VAL4000 {
		t.Fatalf("a date before today: %v", err)
	}
	if _, err := h.svc.SetOperatorExpiry(ctx, app.Staff{User: a.manager}, x.ID, "SAFARICOM", expires); !errors.Is(err, app.ErrStaffOnly) {
		t.Fatalf("not staff: %v", err)
	}
	b := h.newAccount("business")
	y := h.approvedShortcode(t, b, fee)
	if _, err := h.svc.SetOperatorExpiry(ctx, st, y.ID, "SAFARICOM", expires); codeOf(err) != problem.VAL4035 {
		t.Fatalf("awaiting payment: %v", err)
	}
	tk, err := h.svc.SetOperatorExpiry(ctx, st, x.ID, "SAFARICOM", expires)
	if err != nil {
		t.Fatal(err)
	}
	if len(tk.Expiries) != 1 || tk.Expiries[0].Network != "SAFARICOM" || tk.Expiries[0].ExpiresOn.Format(time.DateOnly) != "2027-12-11" || tk.Expiries[0].RenewalNotifiedAt != nil {
		t.Fatalf("expiries %+v", tk.Expiries)
	}
	sweep := func() (int, int) {
		t.Helper()
		n, e, err := h.svc.RunRenewals(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n, e
	}
	due := time.Date(2027, 11, 10, 21, 0, 0, 0, time.UTC) // 11 Nov 00:00 Nairobi, 30 days before
	h.clock.Set(due.Add(-time.Second))
	if n, _ := sweep(); n != 0 {
		t.Fatal("due a second early")
	}
	h.clock.Set(due)
	if n, _ := sweep(); n != 1 {
		t.Fatalf("%d renewals due, want 1", n)
	}
	if n, _ := sweep(); n != 0 {
		t.Fatal("due twice")
	}
	evs := h.events(t, "application.renewal_due")
	if len(evs) != 1 {
		t.Fatalf("%d application.renewal_due", len(evs))
	}
	assertEventValid(t, evs[0])
	page, err := h.svc.Renewals(ctx, st, "", 0)
	if err != nil || len(page.Renewals) != 1 || page.Renewals[0].ItemID != saf.ID || !page.Renewals[0].DueAt.Equal(due) ||
		page.Renewals[0].Reference != *x.Reference || page.Renewals[0].Label != "29009" {
		t.Fatalf("renewals %+v, %v", page, err)
	}
	if _, err := h.svc.Renewals(ctx, app.Staff{User: a.manager}, "", 0); !errors.Is(err, app.ErrStaffOnly) {
		t.Fatalf("not staff: %v", err)
	}

	// Renewed: a new date clears it.
	if _, err := h.svc.SetOperatorExpiry(ctx, st, x.ID, "SAFARICOM", expires.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if page, _ := h.svc.Renewals(ctx, st, "", 0); len(page.Renewals) != 0 {
		t.Fatal("renewed, still listed")
	}
	if n, e := sweep(); n != 0 || e != 0 {
		t.Fatal("renewed, still due")
	}

	t.Run("expired at its date, released once", func(t *testing.T) {
		c := h.newAccount("business")
		z, zs := h.activeShortcode(t, c)
		on := time.Date(2027, 12, 20, 0, 0, 0, 0, time.UTC)
		if _, err := h.svc.SetOperatorExpiry(ctx, st, z.ID, "SAFARICOM", on); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2027, 12, 19, 21, 0, 0, 0, time.UTC) // 20 Dec 00:00 Nairobi
		h.clock.Set(at.Add(-time.Second))
		if _, e := sweep(); e != 0 {
			t.Fatal("expired a second early")
		}
		h.clock.Set(at)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, err := h.svc.RunRenewals(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		got, _ := h.svc.Get(ctx, c.asReader(), c.id, z.ID)
		if it := item(t, got, "SAFARICOM"); it.State != domain.StateExpired || it.Reason == nil {
			t.Fatalf("at its date %+v", it)
		}
		rel := h.released(t, zs.ID)
		if len(rel) != 1 || rel[0]["released_on"] != "2027-12-20" {
			t.Fatalf("released %v", rel)
		}
		tk, _ := h.svc.Ticket(ctx, st, z.ID)
		if last := tk.History[len(tk.History)-1]; last.Event != "expire" || last.Actor != "system" {
			t.Fatalf("history %+v", last)
		}
	})
	t.Run("a late sweep releases it on its date, not the sweep's", func(t *testing.T) {
		c := h.newAccount("business")
		z, zs := h.activeShortcode(t, c)
		h.clock.Set(time.Date(2027, 12, 21, 9, 0, 0, 0, time.UTC))
		if _, err := h.svc.SetOperatorExpiry(ctx, st, z.ID, "SAFARICOM", time.Date(2027, 12, 22, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		h.clock.Set(time.Date(2027, 12, 25, 9, 0, 0, 0, time.UTC)) // three days late
		sweep()
		if rel := h.released(t, zs.ID); len(rel) != 1 || rel[0]["released_on"] != "2027-12-22" {
			t.Fatalf("released %v", rel)
		}
	})
	t.Run("no date, never expired; the client is told when it expires", func(t *testing.T) {
		d := h.newAccount("business")
		w, _ := h.activeShortcode(t, d)
		h.clock.Set(time.Date(2028, 6, 1, 0, 0, 0, 0, time.UTC)) // before the renewed date's notice
		sweep()
		got, _ := h.svc.Get(ctx, d.asReader(), d.id, w.ID)
		if s := item(t, got, "SAFARICOM").State; s != domain.StateActive {
			t.Fatalf("with no date: %s", s)
		}
		if n := h.count(t, `SELECT count(*) FROM notifications n JOIN state_changes c ON c.id = n.state_change_id
			WHERE c.to_state = 'expired' AND n.email_status = 'pending'`); n != 2 {
			t.Fatalf("%d expiries emailed, want the two swept", n)
		}
	})
}

// TestBulk: one of staff's steps on networks across accounts, all or
// nothing (task 10.7a, OQ-56).
func TestBulk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st := h.newStaff()
	var apps []app.Application
	var accts []account
	for range 3 {
		a := h.newAccount("business")
		accts = append(accts, a)
		apps = append(apps, h.applyingCode(t, a))
	}
	items := func(xs ...app.Application) []app.BulkItem {
		var out []app.BulkItem
		for _, x := range xs {
			out = append(out, app.BulkItem{Application: x.ID, Network: "SAFARICOM"})
		}
		return out
	}
	stateOf := func(a account, x app.Application) domain.State {
		got, err := h.svc.Get(ctx, a.asReader(), a.id, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		return item(t, got, "SAFARICOM").State
	}

	t.Run("refusals change nothing and name every network", func(t *testing.T) {
		submitted := h.submittedCode(t, h.newAccount("business"), "shortcode")
		submitted2 := h.submittedCode(t, h.newAccount("business"), "shortcode")
		sb := h.newAccount("sandbox")
		req := sb.senderID()
		req.DocumentIDs, req.Networks, req.Environment = nil, []string{"SAFARICOM"}, app.EnvSandbox
		sandbox, err := h.svc.Create(ctx, sb.asManager(), sb.id, req)
		if err != nil {
			t.Fatal(err)
		}
		before := h.count(t, `SELECT count(*) FROM state_changes`)
		unknown := uuid.New()
		bulk := append(items(apps[0], submitted, submitted2, sandbox), app.BulkItem{Application: unknown, Network: "SAFARICOM"})
		_, err = h.svc.Bulk(ctx, st, app.BulkRequest{Action: "approve", Items: bulk})
		if codeOf(err) != problem.VAL4000 {
			t.Fatalf("got %v", err)
		}
		for _, want := range []string{*submitted.Reference + " SAFARICOM", *submitted2.Reference + " SAFARICOM", unknown.String(), sandbox.ID.String()} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q not named in %v", want, err)
			}
		}
		if strings.Contains(err.Error(), *apps[0].Reference) {
			t.Errorf("the network that could move is named: %v", err)
		}
		if stateOf(accts[0], apps[0]) != domain.StateApplying || h.count(t, `SELECT count(*) FROM state_changes`) != before {
			t.Fatal("something moved")
		}
		_, err = h.svc.Bulk(ctx, st, app.BulkRequest{Action: "approve", Items: items(apps[0], submitted)})
		if codeOf(err) != problem.VAL4035 || stateOf(accts[0], apps[0]) != domain.StateApplying {
			t.Fatalf("only a state's refusal: %v", err)
		}
	})
	t.Run("bad requests", func(t *testing.T) {
		many := make([]app.BulkItem, 101)
		for i := range many {
			many[i] = app.BulkItem{Application: uuid.New(), Network: "SAFARICOM"}
		}
		for name, req := range map[string]app.BulkRequest{
			"an unknown action":                    {Action: "delete", Items: items(apps[0])},
			"no networks":                          {Action: "approve"},
			"101 networks":                         {Action: "approve", Items: many},
			"one network twice":                    {Action: "approve", Items: items(apps[0], apps[0])},
			"a rejection with no reason":           {Action: "reject", Items: items(apps[0])},
			"start_applying with no option":        {Action: "start_applying", Items: items(apps[0])},
			"set_mno_reference with no reference":  {Action: "set_mno_reference", Items: items(apps[0])},
			"a reference on another action's item": {Action: "approve", Items: []app.BulkItem{{Application: apps[0].ID, Network: "SAFARICOM", MNOReference: "X"}}},
		} {
			if _, err := h.svc.Bulk(ctx, st, req); codeOf(err) != problem.VAL4000 {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := h.svc.Bulk(ctx, app.Staff{User: accts[0].manager}, app.BulkRequest{Action: "approve", Items: items(apps[0])}); !errors.Is(err, app.ErrStaffOnly) {
			t.Errorf("not staff: %v", err)
		}
		stale := app.Staff{User: st.User, Session: uuid.New()}
		if _, err := h.svc.Bulk(ctx, stale, app.BulkRequest{Action: "reject", Reason: "x", Items: items(apps[0])}); !errors.Is(err, app.ErrStepUpRequired) {
			t.Errorf("reject with no step-up: %v", err)
		}
		if stateOf(accts[0], apps[0]) != domain.StateApplying {
			t.Fatal("a bad request moved it")
		}
	})
	t.Run("references, then approval across three accounts", func(t *testing.T) {
		refs := items(apps...)
		for i := range refs {
			refs[i].MNOReference = "SAF-" + string(rune('A'+i))
		}
		if _, err := h.svc.Bulk(ctx, st, app.BulkRequest{Action: "set_mno_reference", Items: refs}); err != nil {
			t.Fatal(err)
		}
		before := len(h.events(t, "application.status_changed"))
		res, err := h.svc.Bulk(ctx, st, app.BulkRequest{Action: "approve", Items: items(apps...)})
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 3 {
			t.Fatalf("results %+v", res)
		}
		for i, r := range res {
			if r.State != domain.StateAwaitingPayment || r.Network != "SAFARICOM" || r.Reference == "" {
				t.Errorf("result %+v", r)
			}
			got, _ := h.svc.Get(ctx, accts[i].asReader(), accts[i].id, apps[i].ID)
			if it := item(t, got, "SAFARICOM"); it.State != domain.StateAwaitingPayment || it.MNOReference == nil {
				t.Errorf("account %d: %+v", i, it)
			}
		}
		if n := len(h.events(t, "application.status_changed")) - before; n != 3 {
			t.Fatalf("%d events for 3 moves", n)
		}
	})
	t.Run("two at once: one wins whole", func(t *testing.T) {
		var more []app.Application
		for range 3 {
			more = append(more, h.applyingCode(t, h.newAccount("business")))
		}
		// The first holds its first lock while the second, asking in the
		// other order, starts: locked in the same order, the second waits
		// and is refused whole; in request order they'd deadlock.
		forward, backward := items(more...), items(more[2], more[1], more[0])
		held := make(chan struct{})
		var once sync.Once
		app.SetBulkHook(func(uuid.UUID) { once.Do(func() { close(held); time.Sleep(500 * time.Millisecond) }) })
		defer app.SetBulkHook(nil)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[0] = h.svc.Bulk(ctx, st, app.BulkRequest{Action: "approve", Items: forward})
		}()
		<-held
		go func() {
			defer wg.Done()
			_, errs[1] = h.svc.Bulk(ctx, st, app.BulkRequest{Action: "approve", Items: backward})
		}()
		wg.Wait()
		ok := 0
		for _, err := range errs {
			if err == nil {
				ok++
			} else if codeOf(err) != problem.VAL4035 {
				t.Fatalf("the loser: %v", err)
			}
		}
		if ok != 1 {
			t.Fatalf("%d of 2 won: %v", ok, errs)
		}
	})
	t.Run("rejection with step-up and a reason", func(t *testing.T) {
		x := h.applyingCode(t, h.newAccount("business"))
		y := h.applyingCode(t, h.newAccount("business"))
		res, err := h.svc.Bulk(ctx, st, app.BulkRequest{Action: "reject", Reason: "Safaricom refused both.", Items: items(x, y)})
		if err != nil || len(res) != 2 || res[0].State != domain.StateRejected || res[1].State != domain.StateRejected {
			t.Fatalf("%+v, %v", res, err)
		}
	})
	t.Run("sender IDs into applying with their options", func(t *testing.T) {
		a := h.newAccount("business")
		x := h.submittedSenderID(t, a)
		opt := app.OptionInput{Code: "ACME", SetupFeeMinor: 0, RecurringFeeMinor: 0, Interval: "month", PricesIncludeTax: true}
		res, err := h.svc.Bulk(ctx, st, app.BulkRequest{Action: "start_applying", Items: []app.BulkItem{
			{Application: x.ID, Network: "SAFARICOM", Option: &opt}, {Application: x.ID, Network: "AIRTEL_KE", Option: &opt}}})
		if err != nil || len(res) != 2 || res[0].State != domain.StateApplying {
			t.Fatalf("%+v, %v", res, err)
		}
	})
}
