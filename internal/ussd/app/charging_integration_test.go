//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// endNotice sends the gateway's notice that the user cancelled.
func (h *harness) endNotice(session, code string) {
	h.t.Helper()
	notice := form(session, code, "")
	notice.Del("text")
	notice.Set("status", "Incomplete")
	if got := h.step(notice); !got.Ack {
		h.t.Fatalf("notice: %+v", got)
	}
}

func sessionOf(t *testing.T, e map[string]any) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(e["session_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestCharging_HoldAndCaptureOnce (task 11.7): a live session holds the
// network's rate at its start and captures it once at its end, however
// it ends; a capture the ledger refuses is retried by the sweep, and the
// session is recorded once.
func TestCharging_HoldAndCaptureOnce(t *testing.T) {
	h := newHarness(t)
	h.ledger.SetRate("SAFARICOM", "2.5")
	client := newClientApp(t, script("CON Menu\n1. Pay", "END Thanks", "CON Menu\n1. Pay", "CON Menu\n1. Pay"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(60))

	// The app's END.
	h.step(form("gw-c1", "*309*60#", ""))
	if got := h.step(form("gw-c1", "*309*60#", "1")); got.Answer.Continue {
		t.Fatalf("%+v", got)
	}
	// The user's cancel, through the gateway's end notice.
	h.step(form("gw-c2", "*309*60#", ""))
	h.endNotice("gw-c2", "*309*60#")
	// The network's timeout, through the sweep.
	h.step(form("gw-c3", "*309*60#", ""))
	h.clk.Advance(10 * time.Minute)
	if _, err := h.svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}

	events := h.ended()
	if len(events) != 3 || h.ledger.Holds() != 3 {
		t.Fatalf("%d events, %d holds", len(events), h.ledger.Holds())
	}
	for _, e := range events {
		if e["tokens_charged"] != "2.5" || e["charge"] != "captured" || h.ledger.Captures(sessionOf(t, e)) != 1 {
			t.Fatalf("%s: %v, captured %d times", e["reason"], e, h.ledger.Captures(sessionOf(t, e)))
		}
	}
	var tokens string
	if err := h.super.QueryRow(context.Background(), `SELECT sum(tokens)::text FROM ussd.daily_sessions`).Scan(&tokens); err != nil || tokens != "7.500000" {
		t.Fatalf("daily tokens %q, %v", tokens, err)
	}

	t.Run("a refused capture is retried by the sweep, once", func(t *testing.T) {
		h.ledger.FailCaptures(errors.New("ledger down"))
		h.step(form("gw-c4", "*309*60#", ""))
		h.endNotice("gw-c4", "*309*60#")
		if n := len(h.ended()); n != 3 {
			t.Fatalf("recorded before its capture: %d events", n)
		}
		// Kept while its hold lives, not just the grace, so the sweep can
		// still capture it after a long outage.
		if ttl := h.redis.TTL(context.Background(), "ussd:session:{vaspro}:gw-c4").Val(); ttl <= h.svc.Grace {
			t.Fatalf("kept for %s", ttl)
		}
		h.ledger.FailCaptures(nil)
		h.clk.Advance(time.Second)
		for range 2 {
			if _, err := h.svc.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		e := h.ended()
		if len(e) != 4 || e[3]["charge"] != "captured" || h.ledger.Captures(sessionOf(t, e[3])) != 1 {
			t.Fatalf("%d events; the last %v", len(e), e[len(e)-1])
		}
	})
	t.Run("a late or uncollected capture says so", func(t *testing.T) {
		h.ledger.SetOutcome("uncollected")
		h.step(form("gw-c5", "*309*60#", ""))
		h.endNotice("gw-c5", "*309*60#")
		e := h.ended()
		if last := e[len(e)-1]; last["charge"] != "uncollected" || last["tokens_charged"] != "2.5" {
			t.Fatalf("%v", last)
		}
	})
}

// TestCharging_EmptyWallet: no hold, no session: it ends at once with
// the app's unavailable text, no_funds, and nothing is captured.
func TestCharging_EmptyWallet(t *testing.T) {
	h := newHarness(t)
	h.ledger.SetTokens(h.tenant, "0.5") // less than a session
	client := newClientApp(t, script("CON never"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, unavailable: "Top up to continue"}, channel(61))
	if got := h.step(form("gw-e1", "*309*61#", "")); got != end("Top up to continue") || client.calls() != 0 {
		t.Fatalf("%+v, %d calls", got, client.calls())
	}
	e := h.ended()
	if len(e) != 1 || e[0]["reason"] != "no_funds" || e[0]["charge"] != "none" || e[0]["tokens_charged"] != "0" || h.ledger.Captures(sessionOf(t, e[0])) != 0 {
		t.Fatalf("%v", e)
	}
	if h.dailySessions() != 0 || h.metrics.ended["live/no_funds"] != 1 {
		t.Fatalf("counted %d; %v", h.dailySessions(), h.metrics.ended)
	}
	t.Run("no rate for the network: no_funds too, not a page", func(t *testing.T) {
		h.ledger.SetTokens(h.tenant, "100")
		h.ledger.NoRate("SAFARICOM")
		h.step(form("gw-e2", "*309*61#", ""))
		if e := h.ended(); len(e) != 2 || e[1]["reason"] != "no_funds" || len(h.metrics.charging) != 0 {
			t.Fatalf("%v; paged %v", e, h.metrics.charging)
		}
	})
}

// TestCharging_LedgerDown: the ledger unreachable, or slower than its
// share, ends the session charging_failed with the unavailable message,
// paged and counted; never no_funds (the client isn't told their wallet
// is empty).
func TestCharging_LedgerDown(t *testing.T) {
	h := newHarness(t)
	client := newClientApp(t, script("CON never"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(62))
	pack := h.svc.Pack.USSD.UnavailableMessage

	h.ledger.FailWith(errors.New("connection refused"))
	if got := h.step(form("gw-d1", "*309*62#", "")); got != end(pack) || client.calls() != 0 {
		t.Fatalf("down: %+v", got)
	}
	h.ledger.FailWith(nil)
	h.ledger.Block(true)
	h.charger.Share = 50 * time.Millisecond
	if got := h.step(form("gw-d2", "*309*62#", "")); got != end(pack) || client.calls() != 0 {
		t.Fatalf("too slow: %+v", got)
	}
	e := h.ended()
	if len(e) != 2 || e[0]["reason"] != "charging_failed" || e[1]["reason"] != "charging_failed" || e[0]["charge"] != "none" {
		t.Fatalf("%v", e)
	}
	if h.metrics.ended["live/charging_failed"] != 2 || h.metrics.ended["live/no_funds"] != 0 || len(h.metrics.charging) != 2 || h.metrics.charging[0] != "SAFARICOM" {
		t.Fatalf("metrics %v %v", h.metrics.ended, h.metrics.charging)
	}
	if h.dailySessions() != 0 {
		t.Fatal("an uncharged session was counted")
	}
}

// TestCharging_NotEnabled: a build with no ledger refuses every live
// session (charging_not_enabled); nothing is captured.
func TestCharging_NotEnabled(t *testing.T) {
	h := newHarness(t)
	h.svc.Charger = app.ChargingNotEnabled{}
	client := newClientApp(t, script("CON never"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(63))
	h.step(form("gw-n1", "*309*63#", ""))
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "charging_not_enabled" || e[0]["charge"] != "none" {
		t.Fatalf("%v", e)
	}
}

// countDay writes a tenant's live sessions and tokens on a day.
func (h *harness) countDay(tenant uuid.UUID, day time.Time, network string, sessions int, tokens string) {
	h.t.Helper()
	if _, err := h.super.Exec(context.Background(), `INSERT INTO ussd.daily_sessions (tenant_id, environment, day, network, sessions, tokens)
		VALUES ($1, 'live', $2, $3, $4, $5)`, tenant, day, network, sessions, tokens); err != nil {
		h.t.Fatal(err)
	}
}

// TestLowBalanceLevels (task 11.7): once a day, each tenant's USSD level
// is set in the ledger to N days of its last 7 complete days' average
// (today and older days left out); a tenant whose use stopped has its
// level cleared; a client's own level is kept and recorded so.
func TestLowBalanceLevels(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.apps.Ledger = h.ledger
	today := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) // t0 is 12:00 in Nairobi
	busy, client := uuid.New(), uuid.New()
	h.countDay(busy, today.AddDate(0, 0, -1), "SAFARICOM", 30, "30")
	h.countDay(busy, today.AddDate(0, 0, -7), "AIRTEL_KE", 10, "40")   // mixed rates
	h.countDay(busy, today, "SAFARICOM", 500, "500")                   // today: not complete
	h.countDay(busy, today.AddDate(0, 0, -8), "SAFARICOM", 500, "500") // before the window
	h.countDay(client, today.AddDate(0, 0, -2), "SAFARICOM", 7, "7")
	h.ledger.SetClientLevel(client, "100")

	set, err := h.apps.SetLowBalanceLevels(ctx)
	if err != nil || set != 2 {
		t.Fatalf("set %d, %v", set, err)
	}
	if level, ok := h.ledger.Level(busy); !ok || level.String() != "30" { // 70 tokens ÷ 7 × 3 days
		t.Fatalf("busy's level %s (%v)", level, ok)
	}
	var kept bool
	if err := h.super.QueryRow(ctx, `SELECT kept FROM ussd.low_balance_levels WHERE tenant_id = $1`, client).Scan(&kept); err != nil || !kept {
		t.Fatalf("the client's level: kept %v, %v", kept, err)
	}

	h.countDay(busy, today.AddDate(0, 0, -3), "SAFARICOM", 70, "70")
	if set, err := h.apps.SetLowBalanceLevels(ctx); err != nil || set != 0 {
		t.Fatalf("again the same day: set %d, %v", set, err)
	}
	if level, _ := h.ledger.Level(busy); level.String() != "30" {
		t.Fatalf("changed the same day: %s", level)
	}

	// A week on, busy's use has stopped: its level is cleared.
	h.clk.Advance(8 * 24 * time.Hour)
	if _, err := h.apps.SetLowBalanceLevels(ctx); err != nil {
		t.Fatal(err)
	}
	if level, ok := h.ledger.Level(busy); ok {
		t.Fatalf("a level left after use stopped: %s", level)
	}

	t.Run("the ledger down: tried again", func(t *testing.T) {
		h.clk.Advance(24 * time.Hour)
		h.countDay(busy, time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), "SAFARICOM", 7, "7")
		h.ledger.FailWith(errors.New("ledger down"))
		if _, err := h.apps.SetLowBalanceLevels(ctx); err == nil {
			t.Fatal("no error")
		}
		h.ledger.FailWith(nil)
		if set, err := h.apps.SetLowBalanceLevels(ctx); err != nil || set != 1 {
			t.Fatalf("the retry: set %d, %v", set, err)
		}
	})
}

// TestStatus (task 11.7): the USSD setup's banner: the wallet's alert,
// tokens and level, the 7-day average, and whether auto-buy is on.
func TestStatus(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.apps.Ledger = h.ledger
	h.ledger.SetTokens(h.tenant, "12.5")
	h.ledger.SetAlert(h.tenant, "low_balance")
	h.ledger.SetAutoBuy(h.tenant, true)
	h.countDay(h.tenant, time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC), "SAFARICOM", 70, "70")
	if _, err := h.apps.SetLowBalanceLevels(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := h.apps.Status(ctx, h.manager(), h.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if st.Alert != "low_balance" || st.TokensAvailable.String() != "12.5" || st.Level == nil || st.Level.String() != "30" ||
		st.DailyAverage.String() != "10" || !st.AutoBuy || st.LowBalanceDays != 3 {
		t.Fatalf("%+v", st)
	}
	if got := h.ledger.WalletCurrencies(); len(got) != 1 || got[0] != "KES" {
		t.Fatalf("a user's status asked for %v", got)
	}
	if _, err := h.apps.Status(ctx, app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "sandbox"}, h.tenant); err != nil {
		t.Fatal(err)
	}
	if got := h.ledger.WalletCurrencies(); len(got) != 2 || got[1] != "XTS" {
		t.Fatalf("a sandbox client's status asked for %v", got)
	}
	if _, err := h.apps.Status(ctx, app.Caller{User: uuid.New()}, h.tenant); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	h.ledger.FailWith(errors.New("ledger down"))
	if _, err := h.apps.Status(ctx, h.manager(), h.tenant); err == nil {
		t.Fatal("the ledger down answered")
	}
}
