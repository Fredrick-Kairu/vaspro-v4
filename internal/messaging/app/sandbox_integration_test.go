//go:build integration

package app_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

// sandboxAccount is a new account still on the sandbox tier: no live SMS.
func sandboxAccount() adapters.TenantProfile {
	p := messagingdeps.Starter()
	p.Tier, p.TierCaps, p.Services = "sandbox", nil, map[string]string{}
	return p
}

// withSandboxCap gives KE's sandbox a daily cap of n.
func withSandboxCap(t *testing.T, n string) func(*app.Deps) {
	t.Helper()
	schema, err := os.ReadFile("../../../packs/sandbox.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../../packs/ke/sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := packs.ParseSandbox(schema, []byte(strings.Replace(string(doc), "daily_cap: 1000", "daily_cap: "+n, 1)))
	if err != nil {
		t.Fatal(err)
	}
	return func(d *app.Deps) { d.Sandboxes = map[string]*packs.Sandbox{"KE": sb} }
}

// simulate hands due sandbox messages and batches to the simulator, then
// delivers the reports due, as Run's sandbox loop does.
func (h harness) simulate(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sim := adapters.NewSimulator(h.svc.Sandboxes["KE"], h.clk, h.svc.ScheduleSandboxReports)
	if _, err := h.svc.HandOff(ctx, sim, app.HandOffConfig{BatchSize: 100, MaxAttempts: 5, Environment: app.EnvSandbox}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.HandOffBatches(ctx, sim, app.EnvSandbox, 50, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DeliverSandboxReports(ctx, 100); err != nil {
		t.Fatal(err)
	}
}

func (h harness) sandboxClient() app.Caller {
	return app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: app.EnvSandbox}
}

// status is a message's status and reason.
func (h harness) status(t *testing.T, id uuid.UUID) string {
	t.Helper()
	m, err := h.svc.GetMessage(context.Background(), h.sender, h.tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(m.Status + " " + m.ReasonCode)
}

// TestSandbox_Outcomes: a sandbox credential's messages go to the
// simulator, never the engine, and each reserved number's scripted
// reports come back through the report intake as the engine's would.
func TestSandbox_Outcomes(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.accounts.Set(h.tenant, sandboxAccount())
	client := h.sandboxClient()
	send := func(number string) uuid.UUID {
		t.Helper()
		m, err := h.svc.SendMessage(ctx, client, h.tenant, sms(number))
		if err != nil {
			t.Fatalf("%s: %v", number, err)
		}
		if m.Environment != app.EnvSandbox || m.Tokens.String() != "1" {
			t.Fatalf("%+v", m)
		}
		return m.ID
	}
	ids := map[string]uuid.UUID{}
	for _, n := range []string{"01", "50", "60", "70", "80", "90"} {
		ids[n] = send("+2547000000" + n)
	}
	// Each holds 1 token of sandbox money (XTS, task 8.2b); the first
	// one's hold bought the wallet's starting 1,000 tokens.
	holds := h.ledger.Holds()
	if len(holds) != 6 {
		t.Fatalf("%d holds, want one per message", len(holds))
	}
	for _, hd := range holds {
		if hd.Currency != "XTS" || !hd.Tokens.Equal(decimal.NewFromInt(1)) {
			t.Fatalf("a sandbox hold %+v", hd)
		}
	}
	if h.ledger.AutoBuys() != 1 {
		t.Fatalf("%d auto-buys", h.ledger.AutoBuys())
	}

	engine := messagingdeps.NewEngine()
	if res := h.handOff(t, engine); res.Claimed != 0 || len(engine.Sent()) != 0 {
		t.Fatalf("the live worker took a sandbox message: %+v", res)
	}
	h.simulate(t)
	for n, id := range ids {
		if st := h.status(t, id); st != "sent" {
			t.Fatalf("%s after the simulator took it: %s", n, st)
		}
	}
	h.clk.Advance(2 * time.Second)
	h.simulate(t)
	for n, want := range map[string]string{
		"01": "delivered", "50": "failed DLR-7003", "60": "failed DLR-7001",
		"70": "accepted", // refused by the SMSC: waiting to be handed off again
		"80": "sent", "90": "sent",
	} {
		if st := h.status(t, ids[n]); st != want {
			t.Errorf("%s: %s, want %s", n, st, want)
		}
	}
	h.clk.Advance(57 * time.Second) // 59s after the hand-off
	h.simulate(t)
	if st := h.status(t, ids["80"]); st != "sent" {
		t.Fatalf("the delayed number a second early: %s", st)
	}
	h.clk.Advance(time.Second)
	h.simulate(t)
	if st := h.status(t, ids["80"]); st != "delivered" {
		t.Fatalf("the delayed number at 60s: %s", st)
	}
	// Refused each time: handed off again on KE's backoff, then failed.
	for _, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 45 * time.Minute} {
		h.clk.Advance(wait)
		h.simulate(t)
		h.clk.Advance(time.Second)
		h.simulate(t)
	}
	if st := h.status(t, ids["70"]); st != "failed DLR-7099" {
		tl, _ := h.svc.MessageTimeline(ctx, h.sender, h.tenant, ids["70"])
		for _, e := range tl {
			t.Logf("%s %s", e.At.Format("15:04:05"), join(string(e.Kind), string(e.Status), e.Queue, e.Outcome, e.Effect, e.ReasonCode))
		}
		t.Fatalf("refused every time: %s", st)
	}
	if n := h.count(t, `SELECT count(*) FROM handoffs WHERE message_id = $1 AND queue = 'SANDBOX'`, ids["70"]); n != 5 {
		t.Fatalf("handed to the simulator %d times", n)
	}
	h.clk.Set(h.expiresAt(t, ids["90"]))
	h.expire(t)
	if st := h.status(t, ids["90"]); st != "expired DLR-7010" {
		t.Fatalf("no report: %s", st)
	}
	if len(engine.Sent()) != 0 {
		t.Fatal("the engine was handed a sandbox message")
	}

	t.Run("settled through the ledger, as live messages are", func(t *testing.T) {
		// Each was settled as it became final; the sweep finds none left.
		if n, err := h.svc.SettleHolds(ctx, 100); err != nil || n != 0 {
			t.Fatalf("the sweep settled %d, %v", n, err)
		}
		if n := h.count(t, `SELECT count(*) FROM messages WHERE environment = 'sandbox' AND hold_settled_at IS NULL`); n != 0 {
			t.Fatalf("%d not marked settled", n)
		}
		// Delivered messages charged their token; failures and the expiry
		// released (KE: expired not billable).
		for n, want := range map[string]string{"01": "1", "80": "1", "50": "0", "60": "0", "70": "0", "90": "0"} {
			got, ok := h.ledger.SettledAs(holdOf(ids[n]))
			if !ok || got.Tokens.String() != want {
				t.Errorf("%s settled %+v (%v), want %s tokens", n, got, ok, want)
			}
		}
	})
	t.Run("events say sandbox", func(t *testing.T) {
		for _, e := range h.validEvents(t) {
			if e.Data["environment"] != app.EnvSandbox {
				t.Fatalf("%s: %v", e.Type, e.Data["environment"])
			}
		}
	})
	t.Run("the other environment's reports are kept unmatched", func(t *testing.T) {
		h2 := newHarness(t)
		h2.accounts.Set(h2.tenant, sandboxAccount())
		m, err := h2.svc.SendMessage(ctx, h2.sandboxClient(), h2.tenant, sms(reserved(1)))
		if err != nil {
			t.Fatal(err)
		}
		corr := h2.correlatorOf(t, m.ID)
		h2.report(t, dlr(corr, 1, "stat:DELIVRD err:000")) // as if from the engine
		if st := h2.status(t, m.ID); st != "accepted" {
			t.Fatalf("an engine report moved a sandbox message: %s", st)
		}
		if n := h2.count(t, `SELECT count(*) FROM unmatched_reports WHERE reason = 'unknown' AND correlator = $1`, corr); n != 1 {
			t.Fatalf("%d unmatched", n)
		}
		h2.accounts.Set(h2.tenant, messagingdeps.Starter())
		live, liveCorr := h2.send(t, reserved(2))
		c, _ := domainCorrelator(liveCorr)
		if err := h2.svc.ScheduleSandboxReports(ctx, []adapters.SandboxReport{{Correlator: c, Type: 1, Value: "x", Due: h2.clk.Now()}}); err == nil {
			t.Fatal("a sandbox report was scheduled for a live message")
		}
		if st := h2.status(t, live); st != "accepted" {
			t.Fatalf("%s", st)
		}
	})
}

// TestSandbox_Rules: who may send in sandbox, to which numbers, against
// which cap, and what each environment sees.
func TestSandbox_Rules(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, withSandboxCap(t, "3"))
	h.accounts.Set(h.tenant, sandboxAccount())
	sbx := h.sandboxClient()

	t.Run("a sandbox-tier account sends in sandbox, not live", func(t *testing.T) {
		if _, err := h.svc.SendMessage(ctx, sbx, h.tenant, sms(reserved(1))); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.SendMessage(ctx, h.client(), h.tenant, sms(reserved(1)))
		wantRefused(t, err, problem.KYC4020)
	})
	t.Run("only reserved numbers", func(t *testing.T) {
		before := h.count(t, `SELECT count(*) FROM messages`)
		_, err := h.svc.SendMessage(ctx, sbx, h.tenant, sms("0712000001")) // a made-up Safaricom number outside the block
		wantRefused(t, err, problem.VAL4029)
		res, err := h.svc.SendBatch(ctx, sbx, h.tenant, app.BatchRequest{SenderID: "VASPRO", Purpose: "transactional",
			Items: []app.BatchItem{{To: "0712000001", Text: "Karibu"}, {To: reserved(2), Text: "Karibu"}}})
		if err != nil || res.Rejected != 1 || res.Messages[0].ReasonCode != "VAL-4029" || res.Messages[0].Environment != app.EnvSandbox {
			t.Fatalf("%+v %v", res, err)
		}
		if n := h.count(t, `SELECT count(*) FROM messages`); n != before+2 {
			t.Fatalf("%d stored", n-before)
		}
	})
	t.Run("the sandbox's own cap, not the account's limits", func(t *testing.T) {
		// Two sent so far today; the cap is 3.
		if _, err := h.svc.SendMessage(ctx, sbx, h.tenant, sms(reserved(3))); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.SendMessage(ctx, sbx, h.tenant, sms(reserved(4)))
		wantRefused(t, err, problem.LIM4501)
		h.clk.Advance(24 * time.Hour)
		if _, err := h.svc.SendMessage(ctx, sbx, h.tenant, sms(reserved(4))); err != nil {
			t.Fatalf("the next day: %v", err)
		}
		// Live sends count none of them: a live limit of 1 still lets one through.
		h.accounts.Set(h.tenant, messagingdeps.Starter())
		h.setLimit(t, "messages", "day", 1)
		if _, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms(reserved(5))); err != nil {
			t.Fatalf("live after sandbox sends: %v", err)
		}
	})
	t.Run("each credential sees its own environment; the dashboard both", func(t *testing.T) {
		live, err := h.svc.ListMessages(ctx, h.client(), h.tenant, app.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		sandbox, err := h.svc.ListMessages(ctx, sbx, h.tenant, app.ListFilter{Environment: "live"}) // a client's filter is its own
		if err != nil {
			t.Fatal(err)
		}
		all, err := h.svc.ListMessages(ctx, h.sender, h.tenant, app.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		onlySandbox, err := h.svc.ListMessages(ctx, h.sender, h.tenant, app.ListFilter{Environment: "sandbox"})
		if err != nil {
			t.Fatal(err)
		}
		if len(live.Messages) != 1 || len(sandbox.Messages) != 5 || len(all.Messages) != 6 || len(onlySandbox.Messages) != 5 {
			t.Fatalf("live %d, sandbox %d, all %d, sandbox filter %d", len(live.Messages), len(sandbox.Messages), len(all.Messages), len(onlySandbox.Messages))
		}
		if _, err := h.svc.GetMessage(ctx, h.client(), h.tenant, sandbox.Messages[0].ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a live client read a sandbox message: %v", err)
		}
		if _, err := h.svc.MessageTimeline(ctx, sbx, h.tenant, live.Messages[0].ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a sandbox client read a live timeline: %v", err)
		}
		if _, err := h.svc.ListMessages(ctx, h.sender, h.tenant, app.ListFilter{Environment: "staging"}); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("an unknown environment: %v", err)
		}
	})
	t.Run("no reserved numbers for the country, no sandbox", func(t *testing.T) {
		h2 := newHarness(t, func(d *app.Deps) { d.Sandboxes = nil })
		_, err := h2.svc.SendMessage(ctx, h2.sandboxClient(), h2.tenant, sms(reserved(1)))
		wantRefused(t, err, problem.KYC4020)
	})
}

// TestSandbox_Campaign: a sandbox credential's campaign is checked
// against the sandbox cap, holds sandbox money (XTS) per batch, refuses
// numbers outside the block, goes to the simulator and settles through
// the ledger (task 8.2b).
func TestSandbox_Campaign(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	h.accounts.Set(h.tenant, sandboxAccount())
	group := uuid.New()
	h.contacts.SetAudience(group, reserved(1), "+254712000001", reserved(50)) // the middle is a made-up number outside the block
	c, err := h.svc.CreateCampaign(ctx, h.sandboxClient(), h.tenant, groupCampaign(group))
	if err != nil || c.Environment != app.EnvSandbox {
		t.Fatalf("%+v %v", c, err)
	}
	h.drive(t)
	msgs := h.campaignMessages(t, c.ID)
	if msgs["+254712000001"] != "rejected VAL-4029" || msgs[reserved(1)] != "accepted" {
		t.Fatalf("%v", msgs)
	}
	holds := h.ledger.Holds()
	if len(holds) != 1 {
		t.Fatalf("%d holds, want the one batch's", len(holds))
	}
	for _, hd := range holds {
		if hd.Currency != "XTS" || hd.Ref.Type != "message_batch" || !hd.Tokens.Equal(decimal.NewFromInt(2)) {
			t.Fatalf("the batch's hold %+v", hd)
		}
	}
	t.Run("each message of the batch shows the batch's auto-buy", func(t *testing.T) {
		var id uuid.UUID
		if err := h.super.QueryRow(ctx, `SELECT id FROM messages WHERE campaign_id = $1 AND recipient = $2`, c.ID, reserved(1)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		m, err := h.svc.GetMessage(ctx, h.sandboxClient(), h.tenant, id)
		if err != nil || m.AutoBuy == nil || !m.AutoBuy.Tokens.Equal(decimal.NewFromInt(1000)) || m.AutoBuy.Currency != "XTS" {
			t.Fatalf("%+v, %v", m.AutoBuy, err)
		}
		tl, err := h.svc.MessageTimeline(ctx, h.sandboxClient(), h.tenant, id)
		if err != nil || len(tl) == 0 || tl[0].Kind != app.TimelineAutoBuy {
			t.Fatalf("the timeline %+v, %v", tl, err)
		}
	})
	if res := h.handOffBatches(t, messagingdeps.NewEngine()); res.Claimed != 0 {
		t.Fatal("the live hand-off took a sandbox batch")
	}
	h.simulate(t)
	h.clk.Advance(2 * time.Second)
	h.simulate(t)
	msgs = h.campaignMessages(t, c.ID)
	if msgs[reserved(1)] != "delivered" || msgs[reserved(50)] != "failed DLR-7003" {
		t.Fatalf("%v", msgs)
	}
	if n, err := h.svc.SettleBatches(ctx, 10); err != nil || n != 1 {
		t.Fatalf("settled %d, %v", n, err)
	}
	for _, b := range h.batches(t, c.ID) {
		got, ok := h.ledger.SettledAs(batchHold(b.ID))
		if !ok || got.Tokens.String() != "1" || got.Events != 1 || b.Status != "settled" {
			t.Fatalf("batch %+v settled %+v (%v): one delivered, one failed", b, got, ok)
		}
	}
	if _, err := h.svc.GetCampaign(ctx, h.client(), h.tenant, c.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a live client read a sandbox campaign: %v", err)
	}
}

func domainCorrelator(s string) (domain.Correlator, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return domain.Correlator{}, err
	}
	return domain.NewCorrelator(n)
}

// TestSandbox_AutoBuyIsShown: the sandbox wallet's starting auto-buy
// pays for the first send, and the message says so, on the send's
// answer and in its timeline, never silently (task 8.2b, OQ-36).
func TestSandbox_AutoBuyIsShown(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.accounts.Set(h.tenant, sandboxAccount())
	client := h.sandboxClient()

	first, err := h.svc.SendMessage(ctx, client, h.tenant, sms(reserved(1)))
	if err != nil {
		t.Fatal(err)
	}
	b := first.AutoBuy
	if b == nil || !b.Tokens.Equal(decimal.NewFromInt(1000)) || b.CostMinor != 80000 || b.Currency != "XTS" || b.TransactionID == uuid.Nil {
		t.Fatalf("the first send's auto-buy %+v", b)
	}
	read, err := h.svc.GetMessage(ctx, client, h.tenant, first.ID)
	if err != nil || read.AutoBuy == nil || read.AutoBuy.TransactionID != b.TransactionID {
		t.Fatalf("read back %+v, %v", read.AutoBuy, err)
	}
	tl, err := h.svc.MessageTimeline(ctx, client, h.tenant, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl) < 2 || tl[0].Kind != app.TimelineAutoBuy || !tl[0].Tokens.Equal(decimal.NewFromInt(1000)) || tl[0].CostMinor != 80000 || tl[1].Status != "accepted" {
		t.Fatalf("the timeline starts %+v", tl)
	}

	second, err := h.svc.SendMessage(ctx, client, h.tenant, sms(reserved(2)))
	if err != nil || second.AutoBuy != nil {
		t.Fatalf("a send the wallet already covers shows a purchase: %+v, %v", second.AutoBuy, err)
	}
	if tl, _ := h.svc.MessageTimeline(ctx, client, h.tenant, second.ID); len(tl) == 0 || tl[0].Kind == app.TimelineAutoBuy {
		t.Fatalf("the second's timeline %+v", tl)
	}

	t.Run("with the rule turned off, the first send is BAL-4002", func(t *testing.T) {
		h2 := newHarness(t)
		h2.accounts.Set(h2.tenant, sandboxAccount())
		h2.ledger.NoSandboxAutoBuy()
		_, err := h2.svc.SendMessage(ctx, h2.sandboxClient(), h2.tenant, sms(reserved(1)))
		wantRefused(t, err, problem.BAL4002)
	})
}
