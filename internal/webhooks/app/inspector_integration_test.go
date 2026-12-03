//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/domain"
)

// The webhook inspector's API (task 8.4, OQ-41): the delivery log by
// environment, each row with its latest attempt, a change feed the
// portal polls, and retention.

func TestDeliveryLog_ByEnvironment(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	m := admin(h, uuid.New())
	live := createIn(t, h, m, domain.EnvLive, "*")
	sandbox := createIn(t, h, m, domain.EnvSandbox, "*")
	publishIn(t, h, "wallet.credited", m.tenant, domain.EnvLive)
	publishIn(t, h, "wallet.credited", m.tenant, domain.EnvSandbox)
	publishIn(t, h, "tokens.purchased", m.tenant, domain.EnvSandbox)

	list := func(env string) []app.Delivery {
		t.Helper()
		page, err := h.svc.ListDeliveries(ctx, m.user, m.tenant, app.DeliveryFilter{Environment: env}, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		return page.Deliveries
	}
	got := list(domain.EnvSandbox)
	if len(got) != 2 {
		t.Fatalf("%d sandbox deliveries, want 2", len(got))
	}
	for _, d := range got {
		if d.Environment != domain.EnvSandbox || d.EndpointID != sandbox.ID {
			t.Fatalf("a sandbox delivery %+v", d)
		}
	}
	if got := list(domain.EnvLive); len(got) != 1 || got[0].Environment != domain.EnvLive || got[0].EndpointID != live.ID {
		t.Fatalf("live %+v", got)
	}
	all := list("")
	if len(all) != 3 {
		t.Fatalf("%d in both, want 3", len(all))
	}
	for _, d := range all {
		want := domain.EnvLive
		if d.EndpointID == sandbox.ID {
			want = domain.EnvSandbox
		}
		if d.Environment != want {
			t.Fatalf("%+v says %q", d, d.Environment)
		}
	}
	if _, err := h.svc.ListDeliveries(ctx, m.user, m.tenant, app.DeliveryFilter{Environment: "test"}, "", 10); !isValidation(err) {
		t.Fatalf("an unknown environment: %v", err)
	}
	t.Run("a delivery's detail and its replay say it too", func(t *testing.T) {
		deliverDue(t, h)
		detail, err := h.svc.GetDelivery(ctx, m.user, m.tenant, got[0].ID)
		if err != nil || detail.Environment != domain.EnvSandbox {
			t.Fatalf("detail %q %v", detail.Environment, err)
		}
		replay, err := h.svc.ReplayDelivery(ctx, m.user, m.tenant, got[0].ID)
		if err != nil || replay.Environment != domain.EnvSandbox {
			t.Fatalf("replay %q %v", replay.Environment, err)
		}
	})
}

func TestDeliveryLog_LatestAttempt(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	m := admin(h, uuid.New())
	activeEndpoint(t, h, m, h.recv, "*")
	h.recv.then(fail500)
	retried := publish(t, h, "wallet.credited", m.tenant)
	deliverDue(t, h)
	h.clk.Advance(30 * time.Second)
	deliverDue(t, h) // 500, then 200
	waiting := publish(t, h, "tokens.purchased", m.tenant)

	page, err := h.svc.ListDeliveries(ctx, m.user, m.tenant, app.DeliveryFilter{}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	byEvent := map[uuid.UUID]app.Delivery{}
	for _, d := range page.Deliveries {
		byEvent[d.EventID] = d
	}
	la := byEvent[retried.ID].LastAttempt
	if la == nil || la.Attempt != 2 || la.Outcome != "succeeded" || la.ResponseStatus == nil || *la.ResponseStatus != 200 ||
		!la.StartedAt.Equal(h.clk.Now()) {
		t.Fatalf("the retried delivery's latest attempt %+v", la)
	}
	if byEvent[waiting.ID].LastAttempt != nil {
		t.Fatalf("a delivery not yet attempted shows %+v", byEvent[waiting.ID].LastAttempt)
	}
}

func TestDeliveryChanges(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	m := admin(h, uuid.New())
	activeEndpoint(t, h, m, h.recv, "*")
	sandbox := createIn(t, h, m, domain.EnvSandbox, "*")
	publish(t, h, "wallet.credited", m.tenant)
	other := admin(h, uuid.New())
	activeEndpoint(t, h, other, h.recv, "*")

	page, err := h.svc.ListDeliveries(ctx, m.user, m.tenant, app.DeliveryFilter{}, "", 10)
	if err != nil || page.Changes == "" {
		t.Fatalf("the log gives a changes cursor: %q %v", page.Changes, err)
	}
	poll := func(t *testing.T, f app.DeliveryFilter, cursor string, limit int) app.DeliveryFeed {
		t.Helper()
		feed, err := h.svc.DeliveryChanges(ctx, m.user, m.tenant, f, cursor, limit)
		if err != nil {
			t.Fatal(err)
		}
		if feed.Cursor == "" {
			t.Fatal("no cursor to poll with next")
		}
		return feed
	}
	cursor := page.Changes

	t.Run("nothing new, nothing back", func(t *testing.T) {
		if feed := poll(t, app.DeliveryFilter{}, cursor, 10); len(feed.Deliveries) != 0 || feed.More {
			t.Fatalf("%+v", feed)
		}
	})
	t.Run("a new delivery, then its move", func(t *testing.T) {
		ev := publish(t, h, "tokens.purchased", m.tenant)
		publish(t, h, "tokens.purchased", other.tenant) // another account's never shows
		feed := poll(t, app.DeliveryFilter{}, cursor, 10)
		if len(feed.Deliveries) != 1 || feed.Deliveries[0].EventID != ev.ID || feed.Deliveries[0].Status != "pending" {
			t.Fatalf("the new delivery %+v", feed.Deliveries)
		}
		cursor = feed.Cursor
		if again := poll(t, app.DeliveryFilter{}, cursor, 10); len(again.Deliveries) != 0 {
			t.Fatalf("polled again %+v", again.Deliveries)
		}
		deliverDue(t, h)
		feed = poll(t, app.DeliveryFilter{}, cursor, 10)
		var moved *app.Delivery
		for i, d := range feed.Deliveries {
			if d.EventID == ev.ID {
				moved = &feed.Deliveries[i]
			}
		}
		if moved == nil || moved.Status != "succeeded" || moved.LastAttempt == nil || moved.LastAttempt.Outcome != "succeeded" {
			t.Fatalf("the delivery's move %+v", feed.Deliveries)
		}
		cursor = feed.Cursor
	})
	t.Run("filtered by environment", func(t *testing.T) {
		publishIn(t, h, "wallet.credited", m.tenant, domain.EnvSandbox)
		publish(t, h, "usage.posted", m.tenant)
		feed := poll(t, app.DeliveryFilter{Environment: domain.EnvSandbox}, cursor, 10)
		if len(feed.Deliveries) != 1 || feed.Deliveries[0].EndpointID != sandbox.ID || feed.Deliveries[0].Environment != domain.EnvSandbox {
			t.Fatalf("sandbox changes %+v", feed.Deliveries)
		}
		cursor = poll(t, app.DeliveryFilter{}, cursor, 10).Cursor
	})
	t.Run("in pages", func(t *testing.T) {
		want := map[uuid.UUID]bool{}
		for range 5 {
			want[publish(t, h, "wallet.credited", m.tenant).ID] = true
		}
		seen := map[uuid.UUID]bool{}
		for i, wantMore := range []bool{true, true, false} {
			feed := poll(t, app.DeliveryFilter{}, cursor, 2)
			if feed.More != wantMore {
				t.Fatalf("page %d: more %v, want %v (%d rows)", i, feed.More, wantMore, len(feed.Deliveries))
			}
			for _, d := range feed.Deliveries {
				if seen[d.EventID] {
					t.Fatalf("page %d repeats %v", i, d.EventID)
				}
				seen[d.EventID] = true
			}
			cursor = feed.Cursor
		}
		if len(seen) != len(want) {
			t.Fatalf("%d of %d changes seen", len(seen), len(want))
		}
	})
	t.Run("a write still open when it polled comes in the next poll", func(t *testing.T) {
		waiting := publish(t, h, "wallet.credited", m.tenant)
		cursor = poll(t, app.DeliveryFilter{}, cursor, 10).Cursor
		// A transaction that writes the delivery and hasn't committed yet,
		// so its stamp is older than the next write's.
		slow, err := h.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = slow.Rollback(ctx) }()
		if _, err := slow.Exec(ctx, `UPDATE deliveries SET attempts = attempts WHERE event_id = $1`, waiting.ID); err != nil {
			t.Fatal(err)
		}
		later := publish(t, h, "tokens.purchased", m.tenant)
		feed := poll(t, app.DeliveryFilter{}, cursor, 10)
		if len(feed.Deliveries) != 1 || feed.Deliveries[0].EventID != later.ID {
			t.Fatalf("before the slow commit %+v", feed.Deliveries)
		}
		if err := slow.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		feed = poll(t, app.DeliveryFilter{}, feed.Cursor, 10)
		found := false
		for _, d := range feed.Deliveries {
			found = found || d.EventID == waiting.ID
		}
		if !found {
			t.Fatalf("the slow write never came: %+v", feed.Deliveries)
		}
	})
	t.Run("a write committed while a poll is reading comes in that poll or the next", func(t *testing.T) {
		waiting := publish(t, h, "wallet.credited", m.tenant)
		cursor = poll(t, app.DeliveryFilter{}, cursor, 10).Cursor
		slow, err := h.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = slow.Rollback(ctx) }()
		if _, err := slow.Exec(ctx, `UPDATE deliveries SET attempts = attempts WHERE event_id = $1`, waiting.ID); err != nil {
			t.Fatal(err)
		}
		app.SetFeedHook(h.svc, func() {
			if err := slow.Commit(ctx); err != nil {
				t.Error(err)
			}
		})
		first := poll(t, app.DeliveryFilter{}, cursor, 10)
		app.SetFeedHook(h.svc, nil)
		second := poll(t, app.DeliveryFilter{}, first.Cursor, 10)
		found := false
		for _, d := range append(first.Deliveries, second.Deliveries...) {
			found = found || d.EventID == waiting.ID
		}
		if !found {
			t.Fatalf("missed: %+v then %+v", first.Deliveries, second.Deliveries)
		}
		cursor = second.Cursor
	})
	t.Run("refusals", func(t *testing.T) {
		if _, err := h.svc.DeliveryChanges(ctx, m.user, m.tenant, app.DeliveryFilter{}, "not-a-cursor", 10); !isValidation(err) {
			t.Fatalf("a bad cursor: %v", err)
		}
		if _, err := h.svc.DeliveryChanges(ctx, m.user, m.tenant, app.DeliveryFilter{}, page.Next+"x", 10); !isValidation(err) {
			t.Fatalf("a page cursor as a changes cursor: %v", err)
		}
		if _, err := h.svc.DeliveryChanges(ctx, m.user, m.tenant, app.DeliveryFilter{}, cursor, 101); !isValidation(err) {
			t.Fatalf("101 rows: %v", err)
		}
		if _, err := h.svc.DeliveryChanges(ctx, uuid.New(), m.tenant, app.DeliveryFilter{}, cursor, 10); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
		v := viewer(h, m.tenant)
		if _, err := h.svc.DeliveryChanges(ctx, v.user, v.tenant, app.DeliveryFilter{}, cursor, 10); err != nil {
			t.Fatalf("a reader: %v", err)
		}
	})
}

func TestDeliveryLogRetention(t *testing.T) {
	const day = 24 * time.Hour
	h := newHarness(t, func(d *app.Deps, _ *adapters.SenderConfig) {
		d.AttemptBodyRetention, d.DeliveryRetention = 30*day, 90*day
	})
	ctx := context.Background()
	m := admin(h, uuid.New())
	activeEndpoint(t, h, m, h.recv, "*")
	done := publish(t, h, "wallet.credited", m.tenant)
	deliverDue(t, h) // succeeded at t0, its attempt started at t0
	start := h.clk.Now()
	sweep := func() app.RetentionResult {
		t.Helper()
		r, err := h.svc.SweepDeliveryLog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	doneID := deliveriesFor(t, h, done.ID)[0].id

	h.clk.Set(start.Add(30*day - time.Second))
	if r := sweep(); r.Trimmed != 0 || r.Deleted != 0 {
		t.Fatalf("a second early: %+v", r)
	}
	h.clk.Set(start.Add(30 * day))
	if r := sweep(); r.Trimmed != 1 || r.Deleted != 0 {
		t.Fatalf("at 30 days: %+v", r)
	}
	detail, err := h.svc.GetDelivery(ctx, m.user, m.tenant, doneID)
	if err != nil {
		t.Fatal(err)
	}
	a := detail.AttemptLog[0]
	if a.ResponseBody != nil || a.ResponseHeaders != nil || a.ResponseTruncated || a.TrimmedAt == nil || !a.TrimmedAt.Equal(h.clk.Now()) ||
		a.Outcome != "succeeded" || a.ResponseStatus == nil || *a.ResponseStatus != 200 || len(a.RequestHeaders) == 0 {
		t.Fatalf("a trimmed attempt %+v", a)
	}
	if r := sweep(); r.Trimmed != 0 {
		t.Fatalf("trimmed again: %+v", r)
	}

	// A replay sent 60 days on keeps its original until it goes itself.
	h.clk.Set(start.Add(60 * day))
	replay, err := h.svc.ReplayDelivery(ctx, m.user, m.tenant, doneID)
	if err != nil {
		t.Fatal(err)
	}
	deliverDue(t, h)
	pending := publish(t, h, "tokens.purchased", m.tenant) // never sent: no deliverDue after this

	h.clk.Set(start.Add(90*day - time.Second))
	if r := sweep(); r.Deleted != 0 {
		t.Fatalf("a second early: %+v", r)
	}
	h.clk.Set(start.Add(90 * day))
	sweep()
	if n := count(t, h, `SELECT count(*) FROM deliveries WHERE id = $1`, doneID); n != 1 {
		t.Fatal("deleted while its replay refers to it")
	}
	if n := count(t, h, `SELECT count(*) FROM deliveries WHERE event_id = $1`, pending.ID); n != 1 {
		t.Fatal("a delivery that never finished was deleted")
	}

	h.clk.Set(start.Add(150 * day))
	r := sweep()
	if r.Deleted != 2 {
		t.Fatalf("the replay and then its original: %+v", r)
	}
	if n := count(t, h, `SELECT count(*) FROM deliveries WHERE id = ANY($1)`, []uuid.UUID{doneID, replay.ID}); n != 0 {
		t.Fatalf("%d left", n)
	}
	if n := count(t, h, `SELECT count(*) FROM delivery_attempts WHERE delivery_id = ANY($1)`, []uuid.UUID{doneID, replay.ID}); n != 0 {
		t.Fatalf("%d attempts left", n)
	}
	if n := count(t, h, `SELECT count(*) FROM deliveries WHERE event_id = $1`, pending.ID); n != 1 {
		t.Fatal("the pending delivery went too")
	}
	t.Run("the service itself can't delete or trim", func(t *testing.T) {
		if _, err := h.app.Exec(ctx, `DELETE FROM deliveries`); err == nil {
			t.Fatal("the service deleted deliveries")
		}
		if _, err := h.app.Exec(ctx, `UPDATE delivery_attempts SET response_body = NULL`); err == nil {
			t.Fatal("the service trimmed attempts")
		}
	})
}
