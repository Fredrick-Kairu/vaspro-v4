//go:build integration

package app_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

// describe is a timeline as one line per entry.
func describe(entries []app.TimelineEntry) string {
	var out []string
	for _, e := range entries {
		switch e.Kind {
		case app.TimelineStatus:
			out = append(out, join("status", string(e.Status), e.ReasonCode))
		case app.TimelineHandOff:
			out = append(out, join("handoff", e.Queue, fmt.Sprint(e.Attempt), e.Outcome))
		case app.TimelineReport:
			out = append(out, join("report", fmt.Sprint(e.ReportType), e.Outcome, e.Stat, e.Err, e.Effect, e.ReasonCode))
		}
	}
	return strings.Join(out, "; ")
}

func join(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

// TestTimeline: a message's statuses, hand-offs and reports in the order
// they happened; a campaign message's hand-offs are its batch's; only in
// its own account, and never the raw report.
func TestTimeline(t *testing.T) {
	ctx := context.Background()
	h := campaignHarness(t)
	engine := messagingdeps.NewEngine()
	tick := func() { h.clk.Advance(time.Second) }

	id, corr := h.send(t, reserved(1))
	engine.FailNext(corr, adapters.ErrUnconfirmed)
	tick()
	h.handOff(t, engine)
	tick()
	h.handOff(t, engine)
	tick()
	h.report(t, dlr(corr, 8, "ACK/"))
	tick()
	h.report(t, dlr(corr, 16, "stat:REJECTD err:088"))
	h.clk.Advance(5 * time.Minute) // KE's backoff after a second attempt
	h.handOff(t, engine)
	tick()
	h.report(t, dlr(corr, 2, "stat:UNDELIV err:001"))
	tick()
	h.report(t, dlr(corr, 1, "stat:DELIVRD err:000"))

	got, err := h.svc.MessageTimeline(ctx, h.sender, h.tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	queue := got[1].Queue
	want := "status accepted; " +
		"handoff " + queue + " 1 unconfirmed; " +
		"handoff " + queue + " 2 confirmed; status sent; " +
		"report 8 accepted smsc_accepted; " +
		"report 16 failed REJECTD 088 resubmitted; " +
		"handoff " + queue + " 3 confirmed; " +
		"report 2 failed UNDELIV 001 failed DLR-7099; status failed DLR-7099; " +
		"report 1 delivered DELIVRD 000 none"
	if d := describe(got); d != want {
		t.Fatalf("got  %s\nwant %s", d, want)
	}
	for i := 1; i < len(got); i++ {
		if got[i].At.Before(got[i-1].At) {
			t.Fatalf("entry %d is before entry %d", i, i-1)
		}
	}

	t.Run("a campaign message's hand-offs are its batch's", func(t *testing.T) {
		group := uuid.New()
		h.contacts.SetAudience(group, reserved(2))
		h.create(t, groupCampaign(group))
		h.drive(t)
		e := messagingdeps.NewEngine()
		e.FailNextBatches(adapters.ErrNacked)
		h.handOffBatches(t, e)
		tick()
		h.handOffBatches(t, e)
		var mid uuid.UUID
		if err := h.super.QueryRow(ctx, `SELECT id FROM messages WHERE recipient = $1 AND campaign_id IS NOT NULL`, reserved(2)).Scan(&mid); err != nil {
			t.Fatal(err)
		}
		got, err := h.svc.MessageTimeline(ctx, h.sender, h.tenant, mid)
		if err != nil {
			t.Fatal(err)
		}
		if d := describe(got); d != "status accepted; handoff VASPRO_OUTBOX_API 1 nacked; handoff VASPRO_OUTBOX_API 2 confirmed; status sent" {
			t.Fatalf("%s", d)
		}
	})
	t.Run("a rejected message is one entry with its reason", func(t *testing.T) {
		res, err := h.svc.SendBatch(ctx, h.sender, h.tenant, app.BatchRequest{SenderID: "VASPRO", Purpose: "transactional",
			Items: []app.BatchItem{{To: "+254733000001", Text: "Karibu"}}}) // a made-up Airtel number: a placeholder route
		if err != nil {
			t.Fatal(err)
		}
		got, err := h.svc.MessageTimeline(ctx, h.sender, h.tenant, res.Messages[0].ID)
		if err != nil || describe(got) != "status rejected RTE-6001" {
			t.Fatalf("%s %v", describe(got), err)
		}
	})
	t.Run("who", func(t *testing.T) {
		reader := app.Caller{User: uuid.New(), Session: uuid.New()}
		h.access.Grant(reader.User, h.tenant, app.PermRead)
		if _, err := h.svc.MessageTimeline(ctx, reader, h.tenant, id); err != nil {
			t.Fatalf("a reader: %v", err)
		}
		other := uuid.New()
		h.accounts.Set(other, business())
		stranger := app.Caller{User: uuid.New(), Session: uuid.New()}
		h.access.Grant(stranger.User, other, app.PermRead)
		if _, err := h.svc.MessageTimeline(ctx, stranger, other, id); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("another account's message: %v", err)
		}
		if _, err := h.svc.MessageTimeline(ctx, stranger, h.tenant, id); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
		if _, err := h.svc.MessageTimeline(ctx, h.sender, h.tenant, uuid.New()); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("unknown: %v", err)
		}
	})
}
