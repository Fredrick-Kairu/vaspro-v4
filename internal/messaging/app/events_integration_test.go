//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

type outboxEvent struct {
	Type string
	Env  platformevents.Envelope
	Data map[string]any
}

// outbox is every event written, oldest first.
func (h harness) outbox(t *testing.T) []outboxEvent {
	t.Helper()
	rows, err := h.super.Query(context.Background(), `SELECT event_type, payload FROM outbox_events ORDER BY occurred_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxEvent
	for rows.Next() {
		var e outboxEvent
		var payload []byte
		if err := rows.Scan(&e.Type, &payload); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &e.Env); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(e.Env.Data, &e.Data); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// eventsOf is the types of the events about a message (msg_…) or
// campaign, oldest first.
func (h harness) eventsOf(t *testing.T, id string) []string {
	t.Helper()
	var out []string
	for _, e := range h.outbox(t) {
		if e.Data["message_id"] == id || (e.Type == "campaign.completed" && e.Data["campaign_id"] == id) {
			out = append(out, e.Type)
		}
	}
	return out
}

func msgID(id uuid.UUID) string { return "msg_" + id.String() }

var schemas = map[string]*jsonschema.Schema{}

// validEvents checks every event in the outbox against its schema in
// docs/events, that the envelope's tenant is the data's, and that none
// carries a number or a message's text.
func (h harness) validEvents(t *testing.T, texts ...string) []outboxEvent {
	t.Helper()
	all := h.outbox(t)
	for _, e := range all {
		s, ok := schemas[e.Type]
		if !ok {
			raw, err := os.ReadFile("../../../docs/events/" + e.Type + ".schema.json") //nolint:gosec // a fixed folder
			if err != nil {
				t.Fatalf("%s has no schema: %v", e.Type, err)
			}
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			c := jsonschema.NewCompiler()
			if err := c.AddResource(e.Type, doc); err != nil {
				t.Fatal(err)
			}
			if s, err = c.Compile(e.Type); err != nil {
				t.Fatal(err)
			}
			schemas[e.Type] = s
		}
		var data any
		_ = json.Unmarshal(e.Env.Data, &data)
		if err := s.Validate(data); err != nil {
			t.Fatalf("%s doesn't match its schema: %v\n%s", e.Type, err, e.Env.Data)
		}
		if e.Data["tenant_id"] != e.Env.TenantID.String() || e.Env.Type != e.Type {
			t.Fatalf("%s: envelope %s/%s, data tenant %v", e.Type, e.Env.Type, e.Env.TenantID, e.Data["tenant_id"])
		}
		body := string(e.Env.Data)
		for _, bad := range append([]string{"+2547", "254700000"}, texts...) {
			if strings.Contains(body, bad) {
				t.Fatalf("%s carries %q: %s", e.Type, bad, body)
			}
		}
	}
	return all
}

// TestEvents_SingleSends: one event for each status a message reaches,
// once, in order, matching its schema and carrying no number or text.
func TestEvents_SingleSends(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	engine := messagingdeps.NewEngine()
	step := func() { h.clk.Advance(time.Second) }

	t.Run("accepted, sent, delivered; a repeat report sends nothing", func(t *testing.T) {
		id, corr := h.send(t, reserved(1))
		step()
		h.handOff(t, engine)
		step()
		h.report(t, dlr(corr, 8, "ACK/"))
		step()
		h.report(t, dlr(corr, 1, "stat:DELIVRD err:000"))
		step()
		h.report(t, dlr(corr, 1, "stat:DELIVRD err:000 again"))
		if got := fmt.Sprint(h.eventsOf(t, msgID(id))); got != "[message.accepted message.sent message.delivered]" {
			t.Fatalf("%s", got)
		}
	})
	t.Run("refused by the SMSC, resubmitted, then failed: no event for the resubmission", func(t *testing.T) {
		id, corr := h.send(t, reserved(2))
		step()
		h.handOff(t, engine)
		step()
		h.report(t, dlr(corr, 16, "stat:REJECTD err:088"))
		h.clk.Advance(time.Minute)
		h.handOff(t, engine)
		step()
		h.report(t, dlr(corr, 2, "stat:UNDELIV err:001"))
		if got := fmt.Sprint(h.eventsOf(t, msgID(id))); got != "[message.accepted message.sent message.failed]" {
			t.Fatalf("%s", got)
		}
	})
	t.Run("a report before the confirm is the sent event, once", func(t *testing.T) {
		id, corr := h.send(t, reserved(3))
		step()
		h.report(t, dlr(corr, 4, "buffered"))
		step()
		h.report(t, dlr(corr, 1, "stat:DELIVRD err:000"))
		if got := fmt.Sprint(h.eventsOf(t, msgID(id))); got != "[message.accepted message.sent message.delivered]" {
			t.Fatalf("%s", got)
		}
	})
	t.Run("a promotional message queued for the window is accepted, queued", func(t *testing.T) {
		req := sms(reserved(4))
		req.Purpose = domain.Promotional
		h.clk.Set(time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC)) // 22:00 in Nairobi
		m, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range h.outbox(t) {
			if e.Data["message_id"] == msgID(m.ID) && (e.Type != "message.accepted" || e.Data["status"] != "queued") {
				t.Fatalf("%s %v", e.Type, e.Data["status"])
			}
		}
		h.clk.Set(morning)
	})
	t.Run("a batch's refused message is rejected, not billable", func(t *testing.T) {
		res, err := h.svc.SendBatch(ctx, h.sender, h.tenant, app.BatchRequest{SenderID: "VASPRO", Purpose: domain.Transactional,
			Items: []app.BatchItem{{To: "12345", Text: "Karibu"}, {To: reserved(5), Text: "Karibu", ClientRef: "b-1"}}})
		if err != nil || res.Rejected != 1 {
			t.Fatalf("%+v %v", res, err)
		}
		for _, e := range h.outbox(t) {
			if e.Data["message_id"] == msgID(res.Messages[0].ID) {
				if e.Type != "message.rejected" || e.Data["reason_code"] != "VAL-4020" || e.Data["billable"] != false || e.Data["network"] != nil {
					t.Fatalf("%s %v", e.Type, e.Data)
				}
			}
			if e.Data["message_id"] == msgID(res.Messages[1].ID) && e.Data["client_ref"] != "b-1" {
				t.Fatalf("the client's reference: %v", e.Data)
			}
		}
	})
	t.Run("a hand-off that runs out of attempts fails RTE-6002", func(t *testing.T) {
		id, corr := h.send(t, reserved(6))
		engine.FailNext(corr, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked)
		for range 5 {
			step()
			h.handOff(t, engine)
		}
		evs := h.eventsOf(t, msgID(id))
		if fmt.Sprint(evs) != "[message.accepted message.failed]" {
			t.Fatalf("%v", evs)
		}
	})
	t.Run("expired, and never sent by its deadline", func(t *testing.T) {
		sent, _ := h.send(t, reserved(7))
		h.handOff(t, engine)
		never, corr := h.send(t, reserved(8))
		engine.FailNext(corr, adapters.ErrUnconfirmed)
		h.handOff(t, engine) // one attempt fails; it waits for the next
		h.clk.Set(h.expiresAt(t, never))
		h.expire(t)
		if got := fmt.Sprint(h.eventsOf(t, msgID(sent))); got != "[message.accepted message.sent message.expired]" {
			t.Fatalf("sent: %s", got)
		}
		if got := fmt.Sprint(h.eventsOf(t, msgID(never))); got != "[message.accepted message.failed]" {
			t.Fatalf("never sent: %s", got)
		}
	})

	all := h.validEvents(t, "Your order 4471", "Karibu")
	for _, e := range all {
		final := e.Type == "message.delivered" || e.Type == "message.failed" || e.Type == "message.expired" || e.Type == "message.rejected"
		if _, has := e.Data["billable"]; has != final {
			t.Fatalf("%s: billable %v", e.Type, e.Data["billable"])
		}
		if e.Type == "message.expired" && (e.Data["reason_code"] != "DLR-7010" || e.Data["billable"] != false) {
			t.Fatalf("%v", e.Data)
		}
	}
}

// TestEvents_Campaigns: a campaign's messages send the same events as a
// single send's, a page's and a batch's in their transactions, and the
// campaign sends campaign.completed with its counts once.
func TestEvents_Campaigns(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	group := uuid.New()
	airtel := "+254733000001" // a made-up number in Airtel's range: a placeholder route
	h.contacts.SetAudience(group, reserved(1), airtel, reserved(2), reserved(3))
	c := h.create(t, groupCampaign(group))
	h.drive(t)
	h.handOffBatches(t, messagingdeps.NewEngine())

	types := map[string]int{}
	for _, e := range h.outbox(t) {
		if e.Data["campaign_id"] == c.ID.String() {
			types[e.Type]++
		}
	}
	if types["message.accepted"] != 3 || types["message.rejected"] != 1 || types["message.sent"] != 3 {
		t.Fatalf("%v", types)
	}
	rows, err := h.super.Query(ctx, `SELECT correlator::text FROM messages WHERE campaign_id = $1 AND status = 'sent'`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	var corrs []string
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		corrs = append(corrs, k)
	}
	rows.Close()
	sort.Strings(corrs)
	h.report(t, dlr(corrs[0], 1, "stat:DELIVRD err:000"))
	h.report(t, dlr(corrs[1], 1, "stat:DELIVRD err:000"))
	h.report(t, dlr(corrs[2], 2, "stat:UNDELIV err:001"))
	for range 2 {
		if _, err := h.svc.CompleteCampaigns(ctx, 10); err != nil {
			t.Fatal(err)
		}
	}
	var done []outboxEvent
	for _, e := range h.validEvents(t, "Karibu") {
		if e.Type == "campaign.completed" {
			done = append(done, e)
		}
	}
	if len(done) != 1 {
		t.Fatalf("%d campaign.completed", len(done))
	}
	d := done[0].Data
	if d["campaign_id"] != c.ID.String() || d["accepted"] != float64(3) || d["rejected"] != float64(1) || d["delivered"] != float64(2) ||
		d["failed"] != float64(1) || d["recipients"] != float64(4) || d["planned"] != float64(4) {
		t.Fatalf("%v", d)
	}

	t.Run("a batch that runs out of attempts fails each message", func(t *testing.T) {
		h2 := campaignHarness(t)
		h2.contacts.SetAudience(group, reserved(1), reserved(2))
		c2 := h2.create(t, groupCampaign(group))
		h2.drive(t)
		e := messagingdeps.NewEngine()
		e.FailNextBatches(adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked)
		for range 5 {
			h2.handOffBatches(t, e)
		}
		n := 0
		for _, ev := range h2.validEvents(t, "Karibu") {
			if ev.Type == "message.failed" && ev.Data["campaign_id"] == c2.ID.String() && ev.Data["reason_code"] == "RTE-6002" {
				n++
			}
		}
		if n != 2 {
			t.Fatalf("%d failed events", n)
		}
	})
}

// TestEvents_LimitCrossed: a limit's warning, and a soft limit passed,
// each sent once per period as messaging_limit.crossed; tier caps never.
func TestEvents_LimitCrossed(t *testing.T) {
	h := newHarness(t)
	admin := app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(admin.User, h.tenant, app.PermManage)
	h.identity.StepUp(admin.User, admin.Session)
	soft, _, err := h.svc.SetLimit(context.Background(), admin, h.tenant, app.SetLimitRequest{
		Scope: "account", Metric: "messages", Period: "day", Value: "2", Hard: false, WarnPercent: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	crossed := func() []string {
		var out []string
		for _, e := range h.validEvents(t) {
			if e.Type == "messaging_limit.crossed" {
				out = append(out, fmt.Sprint(e.Data["level"], " ", e.Data["period_start"]))
				if e.Data["limit_id"] != soft.ID.String() || e.Data["metric"] != "messages" || e.Data["hard"] != false || e.Data["value"] != "2" {
					t.Fatalf("%v", e.Data)
				}
			}
		}
		return out
	}
	for i, want := range []string{
		"[warning 2026-11-24]",                     // 1 of 2: half
		"[warning 2026-11-24 exceeded 2026-11-24]", // 2 of 2: a soft limit's value reached (7.5's rule)
		"[warning 2026-11-24 exceeded 2026-11-24]", // 3: counted on past it, nothing again
		"[warning 2026-11-24 exceeded 2026-11-24]", // 4: once a period
	} {
		h.send(t, reserved(10+i))
		if got := fmt.Sprint(crossed()); got != want {
			t.Fatalf("send %d: %s, want %s", i+1, got, want)
		}
	}
	h.clk.Advance(24 * time.Hour)
	h.send(t, reserved(20))
	if got := crossed(); len(got) != 3 || got[2] != "warning 2026-11-25" {
		t.Fatalf("the next day: %v", got)
	}
}

// TestEvents_LimitRaisedMidPeriod: a limit raised after its warning has
// a new warning level, crossed later in the same period; the client was
// already warned this period, so nothing is sent again.
func TestEvents_LimitRaisedMidPeriod(t *testing.T) {
	h := newHarness(t)
	admin := app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(admin.User, h.tenant, app.PermManage)
	h.identity.StepUp(admin.User, admin.Session)
	set := func(value string) {
		t.Helper()
		if _, _, err := h.svc.SetLimit(context.Background(), admin, h.tenant, app.SetLimitRequest{
			Scope: "account", Metric: "messages", Period: "month", Value: value, Hard: true, WarnPercent: 50,
		}); err != nil {
			t.Fatal(err)
		}
	}
	warned := func() int {
		n := 0
		for _, e := range h.validEvents(t) {
			if e.Type == "messaging_limit.crossed" {
				n++
			}
		}
		return n
	}
	set("4")
	h.send(t, reserved(1))
	h.send(t, reserved(2)) // 2 of 4: warned
	if n := warned(); n != 1 {
		t.Fatalf("%d warnings", n)
	}
	set("10") // its warning is now 5
	for i := 3; i <= 6; i++ {
		h.send(t, reserved(i)) // 5 of 10 crossed at the fifth
	}
	if n := warned(); n != 1 {
		t.Fatalf("warned %d times in one period", n)
	}
}
