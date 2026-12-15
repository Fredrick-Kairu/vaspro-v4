//go:build integration

package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
)

func eventsOf(t *testing.T, h harness, eventType string, aggregate uuid.UUID) int {
	t.Helper()
	return count(t, h, `SELECT count(*) FROM outbox_events WHERE event_type = $1 AND aggregate_id = $2`, eventType, aggregate)
}

func level(tenant uuid.UUID, tokens, by string) app.LevelRequest {
	return app.LevelRequest{TenantID: tenant, ServiceCode: "sms", Currency: "KES", Level: tok(tokens), SetBy: by}
}

// holdNow is a hold request expiring an hour after the clock's now.
func holdNow(h harness, tenant uuid.UUID, tokens string) app.HoldRequest {
	req := holdReq(tenant, tokens)
	req.ExpiresAt = h.clk.Now().Add(time.Hour)
	return req
}

func hold(t *testing.T, h harness, tenant uuid.UUID, tokens string) app.HoldRequest {
	t.Helper()
	req := holdNow(h, tenant, tokens)
	if _, err := h.svc.PlaceHold(context.Background(), req); err != nil {
		t.Fatalf("hold of %s: %v", tokens, err)
	}
	return req
}

// TestWalletAlerts (task 11.7): wallet.low_balance once on crossing the
// level, re-armed only above it, at most hourly; wallet.empty at 0 or on
// a refused hold, at most hourly; the state on the balances; a client's
// level kept over the system's; none for sandbox wallets.
func TestWalletAlerts(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	tenant := uuid.New()
	fundSMS(t, h, tenant, 100)
	wallet := balanceOf(t, h, tenant, smsKES).AccountID
	alertOf := func() domain.AlertState { return balanceOf(t, h, tenant, smsKES).Alert }

	res, err := h.svc.SetLowBalanceLevel(ctx, level(tenant, "50", "system"))
	if err != nil || res.Kept || res.Alert != domain.AlertNone || !res.Level.Equal(tok("50")) {
		t.Fatalf("setting the level: %+v, %v", res, err)
	}
	if b := balanceOf(t, h, tenant, smsKES); b.LowBalanceLevel == nil || !b.LowBalanceLevel.Equal(tok("50")) {
		t.Fatalf("the balance's level: %+v", b.LowBalanceLevel)
	}

	hold(t, h, tenant, "60") // 40 left: below 50
	if n := eventsOf(t, h, "wallet.low_balance", wallet); n != 1 || alertOf() != domain.AlertLow {
		t.Fatalf("crossing: %d events, alert %s", n, alertOf())
	}
	data := assertEventValid(t, h, "wallet.low_balance", wallet)
	if data["tokens_available"] != "40" || data["level_tokens"] != "50" || data["environment"] != "live" || data["service_code"] != "sms" {
		t.Fatalf("the event: %v", data)
	}
	hold(t, h, tenant, "5") // still below: disarmed
	if n := eventsOf(t, h, "wallet.low_balance", wallet); n != 1 {
		t.Fatalf("a second event while below: %d", n)
	}

	// A purchase lifts it above the level: re-armed; crossing again
	// within the hour is throttled, an hour on it's sent.
	fundSMS(t, h, tenant, 20) // 55
	if alertOf() != domain.AlertNone {
		t.Fatalf("above the level: %s", alertOf())
	}
	again := hold(t, h, tenant, "10") // 45
	if n := eventsOf(t, h, "wallet.low_balance", wallet); n != 1 || alertOf() != domain.AlertLow {
		t.Fatalf("within the hour: %d events, alert %s", n, alertOf())
	}
	if _, err := h.svc.ReleaseHold(ctx, tenant, again.ReferenceType, again.ReferenceID); err != nil { // 55, re-armed
		t.Fatal(err)
	}
	h.clk.Advance(time.Hour)
	hold(t, h, tenant, "10")
	if n := eventsOf(t, h, "wallet.low_balance", wallet); n != 2 {
		t.Fatalf("an hour on: %d events", n)
	}

	// Empty at 0, and on a refused hold at most hourly.
	hold(t, h, tenant, "45")
	if n := eventsOf(t, h, "wallet.empty", wallet); n != 1 || alertOf() != domain.AlertEmpty {
		t.Fatalf("at 0: %d events, alert %s", n, alertOf())
	}
	if d := assertEventValid(t, h, "wallet.empty", wallet); d["tokens_available"] != "0" {
		t.Fatalf("the empty event: %v", d)
	}
	refuse := func() {
		t.Helper()
		_, err := h.svc.PlaceHold(ctx, holdNow(h, tenant, "1"))
		wantErr(t, err, app.ErrInsufficientTokens)
	}
	refuse()
	if n := eventsOf(t, h, "wallet.empty", wallet); n != 1 {
		t.Fatalf("refused within the hour: %d events", n)
	}
	h.clk.Advance(time.Hour)
	refuse()
	if n := eventsOf(t, h, "wallet.empty", wallet); n != 2 {
		t.Fatalf("refused an hour on: %d events", n)
	}
	fundSMS(t, h, tenant, 5)
	if alertOf() != domain.AlertLow {
		t.Fatalf("bought out of empty, below the level: %s", alertOf())
	}

	t.Run("a refused hold empties a wallet with tokens left", func(t *testing.T) {
		other := uuid.New()
		fundSMS(t, h, other, 3)
		_, err := h.svc.PlaceHold(ctx, holdNow(h, other, "5"))
		wantErr(t, err, app.ErrInsufficientTokens)
		if a := balanceOf(t, h, other, smsKES); a.Alert != domain.AlertEmpty || eventsOf(t, h, "wallet.empty", a.AccountID) != 1 {
			t.Fatalf("alert %s", a.Alert)
		}
	})
	t.Run("a capture's unused tokens and an expiry clear empty", func(t *testing.T) {
		other := uuid.New()
		fundSMS(t, h, other, 5)
		first := hold(t, h, other, "3")
		hold(t, h, other, "2")
		alert := func() domain.AlertState { return balanceOf(t, h, other, smsKES).Alert }
		if alert() != domain.AlertEmpty {
			t.Fatalf("all held: %s", alert())
		}
		if _, err := h.svc.CaptureHold(ctx, capture(other, first, "1")); err != nil {
			t.Fatal(err)
		}
		if alert() != domain.AlertNone {
			t.Fatalf("2 unused back: %s", alert())
		}
		hold(t, h, other, "2")
		if alert() != domain.AlertEmpty {
			t.Fatalf("all held again: %s", alert())
		}
		expire(t, h, time.Hour+app.DefaultSettlementWindow+time.Second)
		if alert() != domain.AlertNone {
			t.Fatalf("expired holds give their tokens back: %s", alert())
		}
	})
	t.Run("a client's level is kept over the system's", func(t *testing.T) {
		if _, err := h.svc.SetLowBalanceLevel(ctx, level(tenant, "30", "client")); err != nil {
			t.Fatal(err)
		}
		res, err := h.svc.SetLowBalanceLevel(ctx, level(tenant, "70", "system"))
		if err != nil || !res.Kept || !res.Level.Equal(tok("30")) || res.SetBy != "client" {
			t.Fatalf("%+v, %v", res, err)
		}
	})
	t.Run("level 0 clears it", func(t *testing.T) {
		if _, err := h.svc.SetLowBalanceLevel(ctx, level(tenant, "0", "client")); err != nil {
			t.Fatal(err)
		}
		if b := balanceOf(t, h, tenant, smsKES); b.LowBalanceLevel != nil || b.Alert != domain.AlertNone {
			t.Fatalf("%+v %s", b.LowBalanceLevel, b.Alert)
		}
	})
	t.Run("sandbox wallets have no level", func(t *testing.T) {
		req := level(tenant, "10", "system")
		req.Currency = domain.SandboxCurrency
		_, err := h.svc.SetLowBalanceLevel(ctx, req)
		wantErr(t, err, app.ErrValidation)
	})
	t.Run("refusals", func(t *testing.T) {
		for name, req := range map[string]app.LevelRequest{
			"negative":       level(tenant, "-1", "system"),
			"set by nobody":  level(tenant, "10", "staff"),
			"no service":     {TenantID: tenant, Currency: "KES", Level: tok("1"), SetBy: "system"},
			"seven decimals": level(tenant, "1.0000001", "system"),
		} {
			if _, err := h.svc.SetLowBalanceLevel(ctx, req); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	})
}

// expiredHold places a hold of tokens and runs the expiry job past it.
func expiredHold(t *testing.T, h harness, tenant uuid.UUID, tokens string) app.HoldRequest {
	t.Helper()
	req := hold(t, h, tenant, tokens)
	expire(t, h, time.Hour+app.DefaultSettlementWindow+time.Second)
	if s := holdStatus(t, h, req.ReferenceID); s != "expired" {
		t.Fatalf("the hold is %s", s)
	}
	return req
}

// TestCaptureHold_Expired (task 11.7): a capture after expiry is a late
// capture when the wallet covers it, an uncollected charge otherwise;
// a repeat answers the same and never charges twice.
func TestCaptureHold_Expired(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)

	t.Run("covered: captured late, settled like any capture", func(t *testing.T) {
		tenant := uuid.New()
		fundSMS(t, h, tenant, 10)
		req := expiredHold(t, h, tenant, "3")
		res, err := h.svc.CaptureHold(ctx, capture(tenant, req, "3"))
		if err != nil || res.Outcome != app.OutcomeCapturedLate || res.Hold.Status != domain.HoldCaptured {
			t.Fatalf("%+v, %v", res, err)
		}
		if b := balanceOf(t, h, tenant, smsKES); !b.HeldTokens.Equal(tok("3")) || !b.TokensAvailable.Equal(tok("7")) {
			t.Fatalf("held %s, available %s", b.HeldTokens, b.TokensAvailable)
		}
		again, err := h.svc.CaptureHold(ctx, capture(tenant, req, "3"))
		if err != nil || !again.Replayed || again.Outcome != app.OutcomeCapturedLate {
			t.Fatalf("the repeat: %+v, %v", again, err)
		}
		if b := balanceOf(t, h, tenant, smsKES); !b.HeldTokens.Equal(tok("3")) {
			t.Fatalf("charged twice: held %s", b.HeldTokens)
		}
		if n := count(t, h, `SELECT count(*) FROM holds WHERE reference_id = $1 AND captured_late`, req.ReferenceID); n != 1 {
			t.Fatalf("captured_late: %d", n)
		}
		if _, err := h.svc.SettleUsage(ctx, h.clk.Now().Add(2*app.DefaultSettlementWindow)); err != nil {
			t.Fatal(err)
		}
		if b := balanceOf(t, h, tenant, smsKES); !b.HeldTokens.IsZero() || !b.TokensRemaining.Equal(tok("7")) {
			t.Fatalf("after settlement: held %s, remaining %s", b.HeldTokens, b.TokensRemaining)
		}
	})

	t.Run("not covered: an uncollected charge, once", func(t *testing.T) {
		tenant := uuid.New()
		fundSMS(t, h, tenant, 6)
		req := expiredHold(t, h, tenant, "5")
		hold(t, h, tenant, "4") // 2 left
		res, err := h.svc.CaptureHold(ctx, capture(tenant, req, "5"))
		if err != nil || res.Outcome != app.OutcomeUncollected || res.UncollectedChargeID == nil || res.Hold.Status != domain.HoldExpired {
			t.Fatalf("%+v, %v", res, err)
		}
		again, err := h.svc.CaptureHold(ctx, capture(tenant, req, "5"))
		if err != nil || again.Outcome != app.OutcomeUncollected || again.UncollectedChargeID == nil || *again.UncollectedChargeID != *res.UncollectedChargeID {
			t.Fatalf("the repeat: %+v, %v", again, err)
		}
		if n := count(t, h, `SELECT count(*) FROM uncollected_charges WHERE tenant_id = $1`, tenant); n != 1 {
			t.Fatalf("%d charges", n)
		}
		if b := balanceOf(t, h, tenant, smsKES); !b.HeldTokens.Equal(tok("4")) {
			t.Fatalf("held %s", b.HeldTokens)
		}
		_, err = h.svc.CaptureHold(ctx, capture(tenant, req, "4"))
		wantErr(t, err, domain.ErrHoldState) // recorded for 5
		data := assertEventValid(t, h, "uncollected_charge.changed", *res.UncollectedChargeID)
		if data["change"] != "recorded" || data["tokens"] != "5" {
			t.Fatalf("the event: %v", data)
		}
		if n := count(t, h, `SELECT count(*) FROM uncollected_charge_changes WHERE charge_id = $1 AND change = 'recorded'`, *res.UncollectedChargeID); n != 1 {
			t.Fatalf("audit rows: %d", n)
		}
	})

	t.Run("a different amount after a late capture is refused", func(t *testing.T) {
		tenant := uuid.New()
		fundSMS(t, h, tenant, 10)
		req := expiredHold(t, h, tenant, "3")
		if _, err := h.svc.CaptureHold(ctx, capture(tenant, req, "3")); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.CaptureHold(ctx, capture(tenant, req, "2"))
		wantErr(t, err, domain.ErrHoldState)
	})
}

// drain holds every token the wallet has left, for a day (so later
// expiry runs leave it alone).
func drain(t *testing.T, h harness, tenant uuid.UUID) {
	t.Helper()
	if b := balanceOf(t, h, tenant, smsKES); !b.TokensAvailable.IsZero() {
		req := holdReq(tenant, b.TokensAvailable.String())
		req.ExpiresAt = h.clk.Now().Add(24 * time.Hour)
		if _, err := h.svc.PlaceHold(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
}

// uncollected leaves a charge of tokens on the tenant's wallet: it buys
// them, holds them until the hold expires, and captures once the wallet
// has nothing left.
func uncollected(t *testing.T, h harness, tenant uuid.UUID, tokens string) uuid.UUID {
	t.Helper()
	fundSMS(t, h, tenant, tok(tokens).IntPart())
	req := expiredHold(t, h, tenant, tokens)
	drain(t, h, tenant)
	res, err := h.svc.CaptureHold(context.Background(), capture(tenant, req, tokens))
	if err != nil || res.Outcome != app.OutcomeUncollected {
		t.Fatalf("%+v, %v", res, err)
	}
	return *res.UncollectedChargeID
}

func chargeStatus(t *testing.T, h harness, id uuid.UUID) string {
	t.Helper()
	var s string
	if err := h.super.QueryRow(context.Background(), `SELECT status FROM uncollected_charges WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestUncollected_Collection (task 11.7): charges are collected oldest
// first when the wallet next covers them, on a purchase or after a
// settlement window; collecting again changes nothing.
func TestUncollected_Collection(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	tenant := uuid.New()
	older := uncollected(t, h, tenant, "3")
	h.clk.Advance(time.Minute)
	fundSMS(t, h, tenant, 4)
	if chargeStatus(t, h, older) != "collected" {
		t.Fatalf("the purchase didn't collect it: %s", chargeStatus(t, h, older))
	}
	drain(t, h, tenant) // the 1 left
	newer := uncollected(t, h, tenant, "4")
	h.clk.Advance(time.Minute)
	newest := uncollected(t, h, tenant, "2") // its purchase can't cover the older 4
	if chargeStatus(t, h, newer) != "open" {
		t.Fatal("collected out of turn")
	}
	fundSMS(t, h, tenant, 3) // covers the newest (2), not the oldest (4): neither, oldest first
	if chargeStatus(t, h, newest) != "open" {
		t.Fatal("the newest collected before the oldest")
	}
	fundSMS(t, h, tenant, 2) // 5: the oldest (4), then 1 left
	if chargeStatus(t, h, newer) != "collected" || chargeStatus(t, h, newest) != "open" {
		t.Fatalf("oldest first: %s, %s", chargeStatus(t, h, newer), chargeStatus(t, h, newest))
	}
	if b := balanceOf(t, h, tenant, smsKES); !b.TokensAvailable.Equal(tok("1")) {
		t.Fatalf("available %s", b.TokensAvailable)
	}

	// A released hold frees tokens; the run after a window collects.
	freed := hold(t, h, tenant, "1")
	fundSMS(t, h, tenant, 1) // 1 free: still short of 2
	if chargeStatus(t, h, newest) != "open" {
		t.Fatal("collected short")
	}
	if _, err := h.svc.ReleaseHold(ctx, tenant, freed.ReferenceType, freed.ReferenceID); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(time.Minute)
	sum, err := h.svc.CollectUncollected(ctx)
	if err != nil || sum.Collected != 1 || chargeStatus(t, h, newest) != "collected" {
		t.Fatalf("%+v, %v, %s", sum, err, chargeStatus(t, h, newest))
	}
	if sum, err := h.svc.CollectUncollected(ctx); err != nil || sum.Collected != 0 {
		t.Fatalf("again: %+v, %v", sum, err)
	}
	if n := count(t, h, `SELECT count(*) FROM holds WHERE tenant_id = $1 AND captured_late`, tenant); n != 3 {
		t.Fatalf("%d late captures", n)
	}
	if d := assertEventValid(t, h, "uncollected_charge.changed", newest); d["change"] != "collected" {
		t.Fatalf("the event: %v", d)
	}
}

// TestUncollected_WriteOff (task 11.7): staff request a write-off with a
// reason and a fresh step-up; another approves or rejects it; a
// collection racing a request wins; every change is in the audit rows.
func TestUncollected_WriteOff(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	maker, checker := newStaff(h), newStaff(h)
	tenant := uuid.New()
	charge := uncollected(t, h, tenant, "2")

	page, err := h.svc.ListUncollected(ctx, maker.user, app.UncollectedFilter{Status: "open"})
	if err != nil || len(page.Charges) != 1 || page.Charges[0].ID != charge {
		t.Fatalf("the queue: %+v, %v", page, err)
	}
	_, err = h.svc.RequestWriteOff(ctx, maker.user, maker.session, charge, "")
	wantErr(t, err, app.ErrValidation)
	if _, err := h.svc.RequestWriteOff(ctx, maker.user, maker.session, charge, "client closed; tokens never bought"); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.ApproveWriteOff(ctx, maker.user, maker.session, charge)
	wantErr(t, err, app.ErrMakerCannotApprove)
	stale := newStaff(h)
	h.staff.Expire(stale.user, stale.session)
	_, err = h.svc.ApproveWriteOff(ctx, stale.user, stale.session, charge)
	wantErr(t, err, app.ErrStepUpRequired)
	_, err = h.svc.ApproveWriteOff(ctx, uuid.New(), uuid.New(), charge)
	wantErr(t, err, app.ErrNotStaff)

	got, err := h.svc.ApproveWriteOff(ctx, checker.user, checker.session, charge)
	if err != nil || got.Status != "written_off" || len(got.Changes) != 3 {
		t.Fatalf("%+v, %v", got, err)
	}
	for i, want := range []string{"recorded", "write_off_requested", "written_off"} {
		if got.Changes[i].Change != want {
			t.Fatalf("change %d: %s, want %s", i, got.Changes[i].Change, want)
		}
	}
	_, err = h.svc.ApproveWriteOff(ctx, checker.user, checker.session, charge)
	wantErr(t, err, app.ErrChargeDecided)
	_, err = h.svc.RequestWriteOff(ctx, maker.user, maker.session, charge, "again")
	wantErr(t, err, app.ErrChargeDecided)
	fundSMS(t, h, tenant, 5)
	if chargeStatus(t, h, charge) != "written_off" {
		t.Fatal("a written-off charge was collected")
	}

	t.Run("rejected: open again", func(t *testing.T) {
		other := uuid.New()
		c := uncollected(t, h, other, "1")
		if _, err := h.svc.RequestWriteOff(ctx, maker.user, maker.session, c, "a test account"); err != nil {
			t.Fatal(err)
		}
		got, err := h.svc.RejectWriteOff(ctx, checker.user, checker.session, c, "the client is active")
		if err != nil || got.Status != "open" || got.Changes[len(got.Changes)-1].Change != "write_off_rejected" {
			t.Fatalf("%+v, %v", got, err)
		}
	})
	t.Run("a collection racing a request wins", func(t *testing.T) {
		other := uuid.New()
		c := uncollected(t, h, other, "1")
		if _, err := h.svc.RequestWriteOff(ctx, maker.user, maker.session, c, "a test account"); err != nil {
			t.Fatal(err)
		}
		fundSMS(t, h, other, 1)
		if chargeStatus(t, h, c) != "collected" {
			t.Fatalf("%s", chargeStatus(t, h, c))
		}
		if n := count(t, h, `SELECT count(*) FROM uncollected_charge_changes WHERE charge_id = $1 AND change = 'write_off_voided'`, c); n != 1 {
			t.Fatalf("voided rows: %d", n)
		}
		_, err := h.svc.ApproveWriteOff(ctx, checker.user, checker.session, c)
		wantErr(t, err, app.ErrChargeDecided)
	})
}
