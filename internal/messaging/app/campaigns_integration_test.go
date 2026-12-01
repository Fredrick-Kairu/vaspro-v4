//go:build integration

package app_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

// business is a Kenyan account on business: SMS enabled, no tier caps.
func business() adapters.TenantProfile {
	p := messagingdeps.Starter()
	p.Tier, p.TierCaps = "business", nil
	return p
}

// reserved is KE's reserved test number i (1 to 99).
func reserved(i int) string { return fmt.Sprintf("+2547000000%02d", i) }

func reservedRange(from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, reserved(i))
	}
	return out
}

// campaignHarness pages 3 recipients at a time and never waits inline,
// so each RunCampaigns expands at most one paced page.
func campaignHarness(t *testing.T, opts ...func(*app.Deps)) harness {
	t.Helper()
	opts = append([]func(*app.Deps){func(d *app.Deps) {
		d.Campaigns = app.CampaignConfig{MaxPace: 6000, PageSize: 3, InlineWait: -1}
	}}, opts...)
	h := newHarness(t, opts...)
	h.accounts.Set(h.tenant, business())
	h.access.Grant(h.sender.User, h.tenant, app.PermSend, app.PermRead, app.PermManage)
	return h
}

func groupCampaign(group uuid.UUID) app.CampaignRequest {
	return app.CampaignRequest{
		Name: "November launch", SenderID: "vaspro", Text: "Karibu! Your account is ready.", Purpose: domain.Transactional,
		Audience: domain.AudienceGroup, AudienceID: group,
	}
}

func (h harness) create(t *testing.T, req app.CampaignRequest) app.Campaign {
	t.Helper()
	c, err := h.svc.CreateCampaign(context.Background(), h.sender, h.tenant, req)
	if err != nil {
		t.Fatalf("creating the campaign: %v", err)
	}
	return c
}

func (h harness) campaign(t *testing.T, id uuid.UUID) app.Campaign {
	t.Helper()
	c, err := h.svc.GetCampaign(context.Background(), h.sender, h.tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (h harness) runCampaigns(t *testing.T) int {
	t.Helper()
	n, err := h.svc.RunCampaigns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// drive runs campaigns a minute apart (past any pace) until two runs in a
// row move none.
func (h harness) drive(t *testing.T) {
	t.Helper()
	idle := 0
	for range 1000 {
		n := h.runCampaigns(t)
		h.clk.Advance(time.Minute)
		if idle = idle + 1; n > 0 {
			idle = 0
		}
		if idle == 2 {
			return
		}
	}
	t.Fatal("campaigns never settled")
}

func (h harness) handOffBatches(t *testing.T, e adapters.SMSEngine) app.HandOffResult {
	t.Helper()
	res, err := h.svc.HandOffBatches(context.Background(), e, app.EnvLive, 50, 5)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// campaignMessages is a campaign's messages: number (or "-") → status and
// reason, and their batches' IDs.
func (h harness) campaignMessages(t *testing.T, id uuid.UUID) map[string]string {
	t.Helper()
	rows, err := h.super.Query(context.Background(),
		`SELECT coalesce(recipient, '-'), status::text, coalesce(reason_code, '') FROM messages WHERE campaign_id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var n, st, r string
		if err := rows.Scan(&n, &st, &r); err != nil {
			t.Fatal(err)
		}
		if _, dup := out[n]; dup && n != "-" {
			t.Fatalf("%s twice in the campaign", n)
		}
		out[n] = strings.TrimSuffix(st+" "+r, " ")
	}
	return out
}

type batchRow struct {
	ID       uuid.UUID
	Messages int
	Tokens   string
	Status   string
}

func (h harness) batches(t *testing.T, campaign uuid.UUID) []batchRow {
	t.Helper()
	rows, err := h.super.Query(context.Background(),
		`SELECT id, messages, tokens::text, status FROM handoff_batches WHERE campaign_id = $1 ORDER BY created_at, id`, campaign)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []batchRow
	for rows.Next() {
		var b batchRow
		if err := rows.Scan(&b.ID, &b.Messages, &b.Tokens, &b.Status); err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func batchHold(id uuid.UUID) adapters.HoldRef {
	return adapters.HoldRef{Type: adapters.HoldBatch, ID: id}
}

// TestCampaign_GroupEndToEnd: a group expanded a page at a time at its
// pace, each page a batch and its hold, handed off to VASPRO_OUTBOX_API
// whole, its reports settling each batch's hold once, then completed.
func TestCampaign_GroupEndToEnd(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 7)...)
	h.contacts.Block(reserved(4), "opted_out")

	c := h.create(t, groupCampaign(group))
	if c.Status != "scheduled" || c.Encoding != domain.EncodingGSM7 || c.Segments != 1 || c.SenderID != "VASPRO" || !c.ScheduledAt.Equal(morning) {
		t.Fatalf("created %+v", c)
	}

	// The first run checks up front (6 may be sent) and expands one page.
	if n := h.runCampaigns(t); n != 1 {
		t.Fatalf("moved %d", n)
	}
	c = h.campaign(t, c.ID)
	if c.Status != "expanding" || c.Planned == nil || *c.Planned != 6 || c.Accepted != 3 || !c.NextBatchAt.Equal(morning.Add(time.Second)) {
		t.Fatalf("after one page %+v", c)
	}
	b := h.batches(t, c.ID)
	if len(b) != 1 || b[0].Messages != 3 || b[0].Tokens != "3.000000" || b[0].Status != "held" {
		t.Fatalf("batches %+v", b)
	}
	hold, ok := h.ledger.Holds()[batchHold(b[0].ID)]
	if !ok || !hold.Tokens.Equal(decimal.NewFromInt(3)) || !hold.ExpiresAt.Equal(morning.Add(49*time.Hour)) {
		t.Fatalf("hold %+v", hold)
	}

	t.Run("nothing a second before its pace allows", func(t *testing.T) {
		h.clk.Advance(999 * time.Millisecond)
		if n := h.runCampaigns(t); n != 0 {
			t.Fatalf("moved %d", n)
		}
		h.clk.Advance(time.Millisecond)
		if n := h.runCampaigns(t); n != 1 {
			t.Fatalf("at its pace, moved %d", n)
		}
	})
	h.drive(t)
	c = h.campaign(t, c.ID)
	if c.Status != "sending" || c.ExpandedAt.IsZero() || c.Recipients != 7 || c.Accepted != 6 || c.Rejected != 1 || c.ReasonCode != "" {
		t.Fatalf("expanded %+v", c)
	}
	msgs := h.campaignMessages(t, c.ID)
	if len(msgs) != 6 || msgs[reserved(1)] != "accepted" || msgs[reserved(7)] != "accepted" {
		t.Fatalf("messages %v", msgs)
	}

	t.Run("each batch handed off whole, with the campaign's engine ID", func(t *testing.T) {
		engine := messagingdeps.NewEngine()
		if res := h.handOffBatches(t, engine); res.Sent != 3 {
			t.Fatalf("%+v", res)
		}
		var engineID int64
		if err := h.super.QueryRow(ctx, `SELECT engine_id FROM campaigns WHERE id = $1`, c.ID).Scan(&engineID); err != nil {
			t.Fatal(err)
		}
		got := engine.Batches()
		if len(got) != 3 || got[0].CampaignID != engineID || engineID < 9_000_000_000 || len(got[0].Items) != 3 || len(got[1].Items) != 2 || len(got[2].Items) != 1 {
			t.Fatalf("batches %+v (engine ID %d)", got, engineID)
		}
		if it := got[0].Items[0]; it.Text != "Karibu! Your account is ready." || it.SenderID != "VASPRO" || it.Network != "SAFARICOM" {
			t.Fatalf("item %+v", it)
		}
		for n, st := range h.campaignMessages(t, c.ID) {
			if st != "sent" {
				t.Errorf("%s is %s", n, st)
			}
		}
		if res := h.handOffBatches(t, engine); res.Claimed != 0 || len(engine.Batches()) != 3 {
			t.Fatalf("a second pass: %+v", res)
		}
		if n := h.count(t, `SELECT count(*) FROM handoffs WHERE batch_id IS NOT NULL AND outcome = 'confirmed' AND queue = 'VASPRO_OUTBOX_API'`); n != 3 {
			t.Fatalf("%d logged", n)
		}
	})

	t.Run("reports settle each batch once all its messages are final", func(t *testing.T) {
		corr := map[string]string{}
		rows, err := h.super.Query(ctx, `SELECT recipient, correlator::text FROM messages WHERE campaign_id = $1`, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var n, k string
			_ = rows.Scan(&n, &k)
			corr[n] = k
		}
		rows.Close()
		for _, i := range []int{1, 2, 3, 5, 6} {
			h.report(t, dlr(corr[reserved(i)], 1, "stat:DELIVRD err:000"))
		}
		if n, err := h.svc.SettleBatches(ctx, 10); err != nil || n != 2 {
			t.Fatalf("settled %d, %v (the third batch has a message open)", n, err)
		}
		h.report(t, dlr(corr[reserved(7)], 2, "stat:UNDELIV err:001"))
		if n, err := h.svc.SettleBatches(ctx, 10); err != nil || n != 1 {
			t.Fatalf("settled %d, %v", n, err)
		}
		b := h.batches(t, c.ID)
		first, _ := h.ledger.SettledAs(batchHold(b[0].ID))
		second, _ := h.ledger.SettledAs(batchHold(b[1].ID))
		if !first.Tokens.Equal(decimal.NewFromInt(3)) || first.Events != 3 || !second.Tokens.Equal(decimal.NewFromInt(2)) || second.Events != 2 {
			t.Fatalf("captured %+v and %+v", first, second)
		}
		if !h.ledger.Released(batchHold(b[2].ID)) {
			t.Fatal("the third batch's only message failed DLR-7099 never accepted by the SMSC, so its hold is released")
		}
		if n, _ := h.svc.SettleBatches(ctx, 10); n != 0 || h.ledger.SettleCalls(batchHold(b[0].ID)) != 1 {
			t.Fatal("settled twice")
		}
		if n := h.count(t, `SELECT count(*) FROM messages WHERE campaign_id = $1 AND hold_settled_at IS NULL AND status <> 'rejected'`, c.ID); n != 0 {
			t.Fatalf("%d messages not marked settled", n)
		}
		if n, err := h.svc.SettleHolds(ctx, 10); err != nil || n != 0 {
			t.Fatalf("the single-send sweep settled %d campaign messages", n)
		}
	})

	t.Run("completed once nothing is open, with its counts", func(t *testing.T) {
		if n, err := h.svc.CompleteCampaigns(ctx, 10); err != nil || n != 1 {
			t.Fatalf("%d, %v", n, err)
		}
		c := h.campaign(t, c.ID)
		if c.Status != "completed" || c.Delivered != 5 || c.Failed != 1 || c.FinishedAt.IsZero() {
			t.Fatalf("%+v", c)
		}
	})

	if logs := h.logs.String(); strings.Contains(logs, "2547000000") || strings.Contains(logs, "Karibu") {
		t.Fatal("a number or the text reached the logs")
	}
}

// TestCampaign_Upfront: the one up-front check against the balance, the
// limits and the tier's caps, cancelled or sent to as many as fit.
func TestCampaign_Upfront(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T, h harness, req app.CampaignRequest, after func(harness)) app.Campaign {
		t.Helper()
		c := h.create(t, req)
		if after != nil {
			after(h)
		}
		h.drive(t)
		return h.campaign(t, c.ID)
	}
	group := uuid.New()
	ten := reservedRange(1, 10)

	cases := []struct {
		name     string
		setup    func(h harness)
		shortfal domain.ShortfallPolicy
		status   string
		reason   problem.Code
		accepted int
		after    bool // set up once the campaign exists
	}{
		{"enough for all", func(h harness) { h.ledger.Fund(h.tenant, decimal.NewFromInt(10)) }, "", "sending", "", 10, false},
		{"a token short, cancelled", func(h harness) { h.ledger.Fund(h.tenant, decimal.NewFromInt(9)) }, domain.ShortfallCancel, "failed", problem.BAL4002, 0, false},
		{"a token short, sent to 9", func(h harness) { h.ledger.Fund(h.tenant, decimal.NewFromInt(9)) }, domain.ShortfallSendPartial, "sending", "", 9, false},
		{"a day's limit of 4, cancelled", func(h harness) { h.ledger.Fund(h.tenant, decimal.NewFromInt(50)); h.setLimit(t, "messages", "day", 4) }, domain.ShortfallCancel, "failed", problem.LIM4501, 0, false},
		{"a day's limit of 4, sent to 4", func(h harness) { h.ledger.Fund(h.tenant, decimal.NewFromInt(50)); h.setLimit(t, "messages", "day", 4) }, domain.ShortfallSendPartial, "sending", "", 4, false},
		{"the tier's cap of 6, cancelled", func(h harness) {
			p := messagingdeps.Starter()
			p.TierCaps = []adapters.TierCap{{Metric: "sms_messages", Period: "day", Value: 6}}
			h.accounts.Set(h.tenant, p)
			h.ledger.Fund(h.tenant, decimal.NewFromInt(50))
		}, domain.ShortfallCancel, "failed", problem.LIM4506, 0, false},
		{"no rate", func(h harness) { h.ledger.RemoveRate("KE") }, "", "failed", problem.BAL4008, 0, false},
		{"SMS not enabled", func(h harness) {
			p := business()
			p.Services = map[string]string{"sms": "selected"}
			h.accounts.Set(h.tenant, p)
		}, "", "failed", problem.KYC4020, 0, true},
		{"the group gone", func(h harness) { h.contacts.RemoveAudience(group) }, "", "failed", problem.VAL4003, 0, false},
		{"the segment broken", func(h harness) { h.contacts.BreakAudience(group) }, "", "failed", problem.VAL4025, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := campaignHarness(t)
			h.ledger.Fund(h.tenant, decimal.Zero.Sub(decimal.NewFromInt(100))) // the harness's 100 back off
			h.contacts.SetAudience(group, ten...)
			req := groupCampaign(group)
			req.OnShortfall = tc.shortfal
			var after func(harness)
			if tc.after {
				after, tc.setup = tc.setup, func(harness) {}
			}
			tc.setup(h)
			c := start(t, h, req, after)
			if c.Status != tc.status || problem.Code(c.ReasonCode) != tc.reason || c.Accepted != tc.accepted {
				t.Fatalf("got %s %q with %d accepted", c.Status, c.ReasonCode, c.Accepted)
			}
			if tc.status == "failed" {
				if n := h.count(t, `SELECT count(*) FROM messages`); n != 0 || len(h.ledger.Holds()) != 0 || c.FinishedAt.IsZero() {
					t.Fatalf("a failed campaign left %d messages and %d holds", n, len(h.ledger.Holds()))
				}
			}
		})
	}

	t.Run("a hold refused mid-way stops the campaign there", func(t *testing.T) {
		h := campaignHarness(t)
		h.contacts.SetAudience(group, ten...)
		c := h.create(t, groupCampaign(group))
		h.runCampaigns(t) // the check passes and page one is held
		h.ledger.Fund(h.tenant, decimal.NewFromInt(-95))
		h.drive(t)
		c = h.campaign(t, c.ID)
		if c.Status != "sending" || c.ReasonCode != string(problem.BAL4002) || c.Accepted != 3 || len(h.campaignMessages(t, c.ID)) != 3 {
			t.Fatalf("%+v", c)
		}
		if _, err := h.svc.CancelCampaign(ctx, h.sender, h.tenant, c.ID); !errors.Is(err, app.ErrConflict) {
			t.Fatalf("cancelling a sending campaign: %v", err)
		}
	})
}

func (h harness) setLimit(t *testing.T, metric, period string, value int64) {
	t.Helper()
	admin := app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(admin.User, h.tenant, app.PermManage)
	h.identity.StepUp(admin.User, admin.Session)
	if _, _, err := h.svc.SetLimit(context.Background(), admin, h.tenant, app.SetLimitRequest{
		Scope: "account", Metric: metric, Period: period, Value: decimal.NewFromInt(value).String(), Hard: true,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCampaign_Rejections: each recipient checked as a batch's are, a
// refused one stored rejected with its code, nothing held for it, and a
// number named twice sent once.
func TestCampaign_Rejections(t *testing.T) {
	h := campaignHarness(t)
	group := uuid.New()
	airtel := "+254733000001" // a made-up number in Airtel's range: a placeholder route
	h.contacts.SetAudience(group, reserved(1), airtel, reserved(2), reserved(3))
	c := h.create(t, groupCampaign(group))
	h.drive(t)
	msgs := h.campaignMessages(t, c.ID)
	if len(msgs) != 4 || msgs[airtel] != "rejected RTE-6001" || msgs[reserved(3)] != "accepted" {
		t.Fatalf("%v", msgs)
	}
	b := h.batches(t, c.ID)
	if len(b) != 2 || b[0].Messages != 2 || b[1].Messages != 1 {
		t.Fatalf("batches %+v", b)
	}
	if c = h.campaign(t, c.ID); c.Accepted != 3 || c.Rejected != 1 || c.Recipients != 4 {
		t.Fatalf("%+v", c)
	}
}

// TestCampaign_Pacing: pace 1 is a batch a minute.
func TestCampaign_Pacing(t *testing.T) {
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 9)...)
	req := groupCampaign(group)
	req.Pace = 1
	c := h.create(t, req)
	h.runCampaigns(t)
	for i, step := range []struct {
		advance  time.Duration
		accepted int
	}{{59 * time.Second, 3}, {time.Second, 6}, {59 * time.Second, 6}, {time.Second, 9}} {
		h.clk.Advance(step.advance)
		h.runCampaigns(t)
		if got := h.campaign(t, c.ID).Accepted; got != step.accepted {
			t.Fatalf("step %d: %d accepted, want %d", i, got, step.accepted)
		}
	}
	if st := h.campaign(t, c.ID).Status; st != "sending" {
		t.Fatalf("status %s", st)
	}
}

// TestCampaign_SendWindow: a promotional campaign expands only inside
// the country's window, pausing at its close; one that refuses to wait
// can't be scheduled outside it.
func TestCampaign_SendWindow(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 6)...)
	req := groupCampaign(group)
	req.Purpose, req.Pace = domain.Promotional, 1
	evening := time.Date(2026, 11, 24, 16, 59, 0, 0, time.UTC) // 19:59 in Nairobi
	h.clk.Set(evening)
	c := h.create(t, req)
	h.runCampaigns(t)
	if got := h.campaign(t, c.ID).Accepted; got != 3 {
		t.Fatalf("at 19:59, %d accepted", got)
	}
	h.clk.Advance(time.Minute) // 20:00: closed
	h.runCampaigns(t)
	c = h.campaign(t, c.ID)
	opening := time.Date(2026, 11, 25, 5, 0, 0, 0, time.UTC) // 08:00 in Nairobi
	if c.Accepted != 3 || c.Status != "expanding" || !c.NextBatchAt.Equal(opening) {
		t.Fatalf("at 20:00: %+v", c)
	}
	h.clk.Set(opening.Add(-time.Second))
	if n := h.runCampaigns(t); n != 0 {
		t.Fatal("expanded before the window opened")
	}
	h.clk.Set(opening)
	h.runCampaigns(t)
	if got := h.campaign(t, c.ID).Accepted; got != 6 {
		t.Fatalf("at 08:00, %d accepted", got)
	}

	req.OutsideWindow = domain.OutsideReject
	_, err := h.svc.CreateCampaign(ctx, h.sender, h.tenant, withSchedule(req, time.Date(2026, 11, 25, 19, 0, 0, 0, time.UTC)))
	wantRefused(t, err, problem.CMP4030)
	if _, err := h.svc.CreateCampaign(ctx, h.sender, h.tenant, withSchedule(req, opening.Add(time.Hour))); err != nil {
		t.Fatalf("inside the window: %v", err)
	}
}

func withSchedule(r app.CampaignRequest, at time.Time) app.CampaignRequest {
	r.ScheduledAt = at
	return r
}

// TestCampaign_ScheduledAndCancelled: a scheduled campaign waits for its
// time; cancelling stops expansion, and what was handed off carries on.
func TestCampaign_ScheduledAndCancelled(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 9)...)
	later := h.create(t, withSchedule(groupCampaign(group), morning.Add(2*time.Hour)))
	h.clk.Advance(2*time.Hour - time.Second)
	if n := h.runCampaigns(t); n != 0 {
		t.Fatal("started a second early")
	}
	h.clk.Advance(time.Second)
	if n := h.runCampaigns(t); n != 1 || h.campaign(t, later.ID).Accepted != 3 {
		t.Fatal("not started at its time")
	}
	c, err := h.svc.CancelCampaign(ctx, h.sender, h.tenant, later.ID)
	if err != nil || c.Status != "cancelled" || c.FinishedAt.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
	h.drive(t)
	if got := h.campaign(t, later.ID); got.Accepted != 3 || got.Status != "cancelled" {
		t.Fatalf("expanded after cancelling: %+v", got)
	}
	if res := h.handOffBatches(t, messagingdeps.NewEngine()); res.Sent != 1 {
		t.Fatalf("the batch already held wasn't handed off: %+v", res)
	}
	if _, err := h.svc.CancelCampaign(ctx, h.sender, h.tenant, later.ID); !errors.Is(err, app.ErrConflict) {
		t.Fatalf("again: %v", err)
	}
	waiting := h.create(t, withSchedule(groupCampaign(group), morning.Add(5*time.Hour)))
	if c, err := h.svc.CancelCampaign(ctx, h.sender, h.tenant, waiting.ID); err != nil || c.Status != "cancelled" {
		t.Fatalf("a scheduled one: %+v %v", c, err)
	}
	h.clk.Advance(5 * time.Hour)
	h.drive(t)
	if n := h.count(t, `SELECT count(*) FROM messages WHERE campaign_id = $1`, waiting.ID); n != 0 {
		t.Fatalf("a cancelled campaign expanded %d", n)
	}
}

// TestCampaign_PageFailuresGiveBack: a page whose hold fails stores
// nothing and keeps nothing counted; the next run carries on from it.
func TestCampaign_PageFailuresGiveBack(t *testing.T) {
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 6)...)
	h.setLimit(t, "messages", "day", 6)
	c := h.create(t, groupCampaign(group))
	h.runCampaigns(t)
	h.ledger.FailHolds()
	h.clk.Advance(time.Minute)
	h.runCampaigns(t)
	if got := h.campaign(t, c.ID); got.Accepted != 3 || got.Status != "expanding" {
		t.Fatalf("%+v", got)
	}
	h.ledger.Recover()
	h.drive(t)
	if got := h.campaign(t, c.ID); got.Accepted != 6 || got.Status != "sending" || got.ReasonCode != "" {
		t.Fatalf("the limit of 6 was counted for the failed page: %+v", got)
	}
}

// TestCampaign_ConcurrentRunners: runners on several replicas never
// expand a recipient twice.
func TestCampaign_ConcurrentRunners(t *testing.T) {
	h := campaignHarness(t, func(d *app.Deps) {
		d.Campaigns = app.CampaignConfig{MaxPace: 6000, PageSize: 4, InlineWait: time.Second, Runners: 2}
	})
	h.ledger.Fund(h.tenant, decimal.NewFromInt(1000))
	var ids []uuid.UUID
	for range 3 {
		group := uuid.New()
		h.contacts.SetAudience(group, reservedRange(1, 30)...)
		req := groupCampaign(group)
		req.Pace = 6000
		ids = append(ids, h.create(t, req).ID)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := h.svc.RunCampaigns(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if msgs := h.campaignMessages(t, id); len(msgs) != 30 {
			t.Fatalf("campaign %s: %d messages", id, len(msgs))
		}
		if c := h.campaign(t, id); c.Accepted != 30 || c.Status != "sending" {
			t.Fatalf("%+v", c)
		}
	}
	if n := h.count(t, `SELECT count(DISTINCT correlator) FROM messages`); n != 90 {
		t.Fatalf("%d correlators", n)
	}
	// One runner a campaign: no page was built twice and thrown away.
	if logs := h.logs.String(); strings.Contains(logs, "running a campaign") {
		t.Fatalf("a runner's page failed: %s", logs)
	}
	for ref := range h.ledger.Holds() {
		if h.ledger.Released(ref) {
			t.Fatalf("hold %v released", ref)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM handoff_batches`); n != 3*8 {
		t.Fatalf("%d batches, want 8 a campaign", n)
	}
}

// TestCampaign_CancelledDuringAPage: a cancellation that lands while a
// page is being held stores nothing of it and gives back its hold and
// counts.
func TestCampaign_CancelledDuringAPage(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 6)...)
	h.setLimit(t, "messages", "day", 3)
	req := groupCampaign(group)
	req.OnShortfall = domain.ShortfallSendPartial // planned for 3: one page
	c := h.create(t, req)
	var once sync.Once
	h.ledger.OnHold(func(adapters.TokenHold) {
		once.Do(func() {
			if _, err := h.svc.CancelCampaign(ctx, h.sender, h.tenant, c.ID); err != nil {
				t.Error(err)
			}
		})
	})
	h.drive(t)
	got := h.campaign(t, c.ID)
	if got.Status != "cancelled" || got.Accepted != 0 || len(h.campaignMessages(t, c.ID)) != 0 || len(h.batches(t, c.ID)) != 0 {
		t.Fatalf("%+v", got)
	}
	if len(h.ledger.Holds()) != 0 {
		t.Fatal("the page's hold was kept")
	}
	if _, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms(reserved(9))); err != nil {
		t.Fatalf("the page's count of 3 was kept against a limit of 3: %v", err)
	}
}

// TestBatchHandOff_RetriesAndFailures: a batch retried whole with the
// same correlators, then failed RTE-6002 and its hold released; the
// broker down counts against no batch.
func TestBatchHandOff_RetriesAndFailures(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 3)...)
	c := h.create(t, groupCampaign(group))
	h.drive(t)
	engine := messagingdeps.NewEngine()

	engine.FailNextBatches(adapters.ErrBrokerUnavailable)
	if res := h.handOffBatches(t, engine); !res.BrokerDown || res.Retrying != 0 {
		t.Fatalf("%+v", res)
	}
	if n := h.count(t, `SELECT handoff_attempts FROM handoff_batches WHERE campaign_id = $1`, c.ID); n != 0 {
		t.Fatalf("the broker down counted %d attempts", n)
	}
	if !strings.Contains(h.logs.String(), "sms_engine_unreachable") {
		t.Fatal("no alert")
	}
	engine.FailNextBatches(adapters.ErrUnconfirmed, adapters.ErrNotRouted)
	h.handOffBatches(t, engine)
	h.handOffBatches(t, engine)
	if res := h.handOffBatches(t, engine); res.Sent != 1 {
		t.Fatalf("third attempt %+v", res)
	}
	if got := h.campaignMessages(t, c.ID); got[reserved(1)] != "sent" {
		t.Fatalf("%v", got)
	}
	rows, _ := h.super.Query(ctx, `SELECT outcome FROM handoffs WHERE batch_id IS NOT NULL ORDER BY attempt`)
	var log []string
	for rows.Next() {
		var o string
		_ = rows.Scan(&o)
		log = append(log, o)
	}
	rows.Close()
	if fmt.Sprint(log) != "[unconfirmed not_routed confirmed]" {
		t.Fatalf("log %v", log)
	}

	h2 := campaignHarness(t)
	h2.contacts.SetAudience(group, reservedRange(1, 3)...)
	c2 := h2.create(t, groupCampaign(group))
	h2.drive(t)
	e2 := messagingdeps.NewEngine()
	e2.FailNextBatches(adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked)
	for range 5 {
		h2.handOffBatches(t, e2)
	}
	if res := h2.handOffBatches(t, e2); res.Claimed != 0 || e2.BatchTries() != 5 {
		t.Fatalf("tried %d times, %+v", e2.BatchTries(), res)
	}
	for n, st := range h2.campaignMessages(t, c2.ID) {
		if st != "failed RTE-6002" {
			t.Fatalf("%s %s", n, st)
		}
	}
	if n, err := h2.svc.SettleBatches(ctx, 10); err != nil || n != 1 || !h2.ledger.Released(batchHold(h2.batches(t, c2.ID)[0].ID)) {
		t.Fatalf("settled %d, %v", n, err)
	}
	if b := h2.batches(t, c2.ID); b[0].Status != "settled" {
		t.Fatalf("%+v", b)
	}
}

// TestCampaign_ResubmissionAndExpiry: a campaign message the SMSC refuses
// is handed off again alone through VASPRO_QUICK with the campaign's
// engine ID; one that expires settles its batch with the rest.
func TestCampaign_ResubmissionAndExpiry(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reservedRange(1, 2)...)
	c := h.create(t, groupCampaign(group))
	h.drive(t)
	engine := messagingdeps.NewEngine()
	h.handOffBatches(t, engine)
	var corr1, corr2 string
	var engineID int64
	_ = h.super.QueryRow(ctx, `SELECT correlator::text FROM messages WHERE recipient = $1`, reserved(1)).Scan(&corr1)
	_ = h.super.QueryRow(ctx, `SELECT correlator::text FROM messages WHERE recipient = $1`, reserved(2)).Scan(&corr2)
	_ = h.super.QueryRow(ctx, `SELECT engine_id FROM campaigns WHERE id = $1`, c.ID).Scan(&engineID)

	h.report(t, dlr(corr1, 16, "stat:REJECTD err:088"))
	h.clk.Advance(time.Minute)
	h.handOff(t, engine)
	sent := engine.Sent()
	if len(sent) != 1 || sent[0].Correlator.String() != corr1 || sent[0].CampaignID != engineID {
		t.Fatalf("resubmitted %+v", sent)
	}
	if h.handOffBatches(t, engine).Claimed != 0 {
		t.Fatal("the batch was handed off again")
	}
	h.report(t, dlr(corr1, 1, "stat:DELIVRD err:000"))
	if n, _ := h.svc.SettleBatches(ctx, 10); n != 0 {
		t.Fatal("settled with a message open")
	}
	h.clk.Advance(48 * time.Hour)
	if n := h.expire(t); n != 1 {
		t.Fatalf("expired %d", n)
	}
	if n, _ := h.svc.SettleBatches(ctx, 10); n != 1 {
		t.Fatal("not settled after expiry")
	}
	got, _ := h.ledger.SettledAs(batchHold(h.batches(t, c.ID)[0].ID))
	if !got.Tokens.Equal(decimal.NewFromInt(1)) || got.Events != 1 {
		t.Fatalf("captured %+v (one delivered, one expired and not billable in KE)", got)
	}
	_ = corr2
}

// TestCampaign_Who: who may create, read and cancel, and what's refused
// before anything is stored.
func TestCampaign_Who(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	h.contacts.SetAudience(group, reserved(1))
	reader := app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(reader.User, h.tenant, app.PermRead, app.PermSend)
	c := h.create(t, groupCampaign(group))

	if _, err := h.svc.CreateCampaign(ctx, reader, h.tenant, groupCampaign(group)); !errors.Is(err, app.ErrPermissionDenied) {
		t.Errorf("a sender without messaging:manage created one: %v", err)
	}
	if _, err := h.svc.CancelCampaign(ctx, reader, h.tenant, c.ID); !errors.Is(err, app.ErrPermissionDenied) {
		t.Errorf("cancelled: %v", err)
	}
	if _, err := h.svc.GetCampaign(ctx, reader, h.tenant, c.ID); err != nil {
		t.Errorf("a reader: %v", err)
	}
	if _, err := h.svc.CreateCampaign(ctx, h.client(), h.tenant, groupCampaign(group)); err != nil {
		t.Errorf("a live API client: %v", err)
	}
	sandbox := h.client()
	sandbox.Environment = "sandbox"
	if _, err := h.svc.GetCampaign(ctx, sandbox, h.tenant, c.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a sandbox client reading a live campaign: %v", err)
	}
	other := app.Caller{Client: uuid.New(), ClientTenant: uuid.New(), Environment: "live"}
	if _, err := h.svc.GetCampaign(ctx, other, h.tenant, c.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another account's client: %v", err)
	}
	if _, err := h.svc.GetCampaign(ctx, h.sender, h.tenant, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	page, err := h.svc.ListCampaigns(ctx, reader, h.tenant, "", "", "", 1)
	if err != nil || len(page.Campaigns) != 1 || page.Next == "" {
		t.Fatalf("%+v %v", page, err)
	}
	if next, err := h.svc.ListCampaigns(ctx, reader, h.tenant, "", "", page.Next, 1); err != nil || len(next.Campaigns) != 1 || next.Campaigns[0].ID == page.Campaigns[0].ID {
		t.Fatalf("second page %+v %v", next, err)
	}

	before := h.count(t, `SELECT count(*) FROM campaigns`)
	for name, change := range map[string]func(*app.CampaignRequest){
		"no name":           func(r *app.CampaignRequest) { r.Name = "" },
		"a pace too fast":   func(r *app.CampaignRequest) { r.Pace = 6001 },
		"another purpose":   func(r *app.CampaignRequest) { r.Purpose = "both" },
		"no audience":       func(r *app.CampaignRequest) { r.AudienceID = uuid.Nil },
		"another shortfall": func(r *app.CampaignRequest) { r.OnShortfall = "wait" },
	} {
		r := groupCampaign(group)
		change(&r)
		if _, err := h.svc.CreateCampaign(ctx, h.sender, h.tenant, r); !errors.Is(err, app.ErrValidation) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r := groupCampaign(group)
	r.SenderID = "OTHER"
	_, err = h.svc.CreateCampaign(ctx, h.sender, h.tenant, r)
	wantRefused(t, err, problem.RTE6020)
	r = groupCampaign(group)
	r.Text = ""
	_, err = h.svc.CreateCampaign(ctx, h.sender, h.tenant, r)
	wantRefused(t, err, problem.VAL4027)
	r = groupCampaign(group)
	r.Audience, r.AudienceID = domain.AudienceUpload, uuid.New()
	if _, err := h.svc.CreateCampaign(ctx, h.sender, h.tenant, r); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown upload: %v", err)
	}
	if n := h.count(t, `SELECT count(*) FROM campaigns`); n != before {
		t.Fatalf("refusals stored %d campaigns", n-before)
	}
}
