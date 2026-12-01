//go:build integration

package app_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/smsengine"
)

var handOffCfg = app.HandOffConfig{BatchSize: 100, MaxAttempts: 5}

// send accepts a message to number and returns its ID and correlator.
func (h harness) send(t *testing.T, number string) (uuid.UUID, string) {
	t.Helper()
	m, err := h.svc.SendMessage(context.Background(), h.sender, h.tenant, sms(number))
	if err != nil {
		t.Fatal(err)
	}
	return m.ID, h.correlatorOf(t, m.ID)
}

func (h harness) correlatorOf(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var c string
	if err := h.super.QueryRow(context.Background(), `SELECT correlator::text FROM messages WHERE id = $1`, id).Scan(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

type handOffState struct {
	status, reason string
	attempts       int
	sent, final    bool
	billable       *bool
}

func (h harness) handOffState(t *testing.T, id uuid.UUID) handOffState {
	t.Helper()
	var s handOffState
	err := h.super.QueryRow(context.Background(), `SELECT status::text, coalesce(reason_code, ''), handoff_attempts,
		sent_at IS NOT NULL, final_at IS NOT NULL, billable FROM messages WHERE id = $1`, id).
		Scan(&s.status, &s.reason, &s.attempts, &s.sent, &s.final, &s.billable)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (h harness) outcomes(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	if err := h.super.QueryRow(context.Background(), `SELECT coalesce(string_agg(outcome, ',' ORDER BY attempt), '')
		FROM handoffs WHERE message_id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (h harness) handOff(t *testing.T, e adapters.SMSEngine) app.HandOffResult {
	t.Helper()
	r, err := h.svc.HandOff(context.Background(), e, handOffCfg)
	if err != nil {
		t.Fatalf("HandOff: %v", err)
	}
	return r
}

func holdOf(id uuid.UUID) adapters.HoldRef {
	return adapters.HoldRef{Type: adapters.HoldMessage, ID: id}
}

// TestHandOff_ThroughTheBroker: an accepted message goes to the engine's
// queue through the real adapter and RabbitMQ: sent, logged, its hold
// kept for the report (7.9), and never handed off twice.
func TestHandOff_ThroughTheBroker(t *testing.T) {
	h := newHarness(t)
	e, fake, _ := realEngine(t)
	id, corr := h.send(t, "0700000001")

	r := h.handOff(t, e)
	if r.Claimed != 1 || r.Sent != 1 || r.BrokerDown {
		t.Fatalf("pass = %+v", r)
	}
	d := waitDeliveries(t, fake, 1)
	body := string(d[0].Body)
	for _, want := range []string{corr, "254700000001", "VASPRO", "Your order 4471 is on its way."} {
		if !strings.Contains(body, want) {
			t.Errorf("the published body lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "+254") {
		t.Errorf("the number went with its +: %s", body)
	}
	if s := h.handOffState(t, id); s.status != "sent" || !s.sent || s.attempts != 1 || s.final {
		t.Fatalf("message = %+v", s)
	}
	if o := h.outcomes(t, id); o != "confirmed" {
		t.Fatalf("log = %q", o)
	}
	var queue string
	if err := h.super.QueryRow(context.Background(), `SELECT queue FROM handoffs WHERE message_id = $1`, id).Scan(&queue); err != nil || !strings.HasPrefix(queue, "VASPRO_QUICK") {
		t.Fatalf("queue = %q, %v", queue, err)
	}
	if _, held := h.ledger.Holds()[holdOf(id)]; !held {
		t.Fatal("the hold went before the report")
	}
	if r := h.handOff(t, e); r.Claimed != 0 {
		t.Fatalf("a second pass claimed %d", r.Claimed)
	}
	if n := len(fake.Deliveries()); n != 1 {
		t.Fatalf("%d deliveries, want 1", n)
	}
	if strings.Contains(h.logs.String(), "700000001") || strings.Contains(h.logs.String(), "4471 is on") {
		t.Fatal("a number or text reached the logs")
	}
}

// TestHandOff_WhatIsClaimed: accepted messages and queued ones whose
// window has opened, never a queued one early or a refused one.
func TestHandOff_WhatIsClaimed(t *testing.T) {
	h := newHarness(t)
	e := messagingdeps.NewEngine()
	h.clk.Set(time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC)) // 22:00 in Nairobi
	promo := sms("0700000002")
	promo.Purpose = "promotional"
	queued, err := h.svc.SendMessage(context.Background(), h.sender, h.tenant, promo)
	if err != nil || queued.Status != "queued" {
		t.Fatalf("%+v, %v", queued, err)
	}
	now, _ := h.send(t, "0700000003") // transactional: at once
	if _, err := h.svc.SendBatch(context.Background(), h.sender, h.tenant, app.BatchRequest{
		SenderID: "VASPRO", Purpose: "transactional", Items: []app.BatchItem{{To: "07120", Text: "x"}},
	}); err != nil {
		t.Fatal(err)
	}

	if r := h.handOff(t, e); r.Claimed != 1 || h.handOffState(t, now).status != "sent" || h.handOffState(t, queued.ID).status != "queued" {
		t.Fatalf("at 22:00: %+v", r)
	}
	h.clk.Set(time.Date(2026, 11, 25, 4, 59, 59, 0, time.UTC)) // a second before 08:00
	if r := h.handOff(t, e); r.Claimed != 0 {
		t.Fatalf("a second early: %+v", r)
	}
	h.clk.Set(time.Date(2026, 11, 25, 5, 0, 0, 0, time.UTC))
	if r := h.handOff(t, e); r.Claimed != 1 || h.handOffState(t, queued.ID).status != "sent" {
		t.Fatalf("at 08:00: %+v", r)
	}
	if n := len(e.Sent()); n != 2 {
		t.Fatalf("%d handed off, want 2 (the rejected one never)", n)
	}
}

// TestHandOff_RetriesThenFails: a refused, unrouted or unconfirmed
// hand-off is retried with the same correlator; after the pack's 5
// attempts the message fails RTE-6002, not billable, and its hold is
// released once. One that succeeds on a retry is sent.
func TestHandOff_RetriesThenFails(t *testing.T) {
	h := newHarness(t)
	e := messagingdeps.NewEngine()
	recovers, rc := h.send(t, "0700000004")
	gives, gc := h.send(t, "0700000005")
	e.FailNext(rc, adapters.ErrNotRouted, adapters.ErrUnconfirmed)
	e.FailNext(gc, adapters.ErrNacked, adapters.ErrNotRouted, adapters.ErrUnconfirmed, adapters.ErrNacked, adapters.ErrNacked, adapters.ErrNacked)

	for pass := 1; pass <= 4; pass++ {
		r := h.handOff(t, e)
		if r.BrokerDown || r.Failed != 0 {
			t.Fatalf("pass %d: %+v", pass, r)
		}
		if s := h.handOffState(t, gives); s.status != "accepted" || s.attempts != pass {
			t.Fatalf("pass %d: %+v", pass, s)
		}
	}
	if s := h.handOffState(t, recovers); s.status != "sent" || s.attempts != 3 {
		t.Fatalf("the recovering message: %+v", s)
	}
	if o := h.outcomes(t, recovers); o != "not_routed,unconfirmed,confirmed" {
		t.Fatalf("its log = %q", o)
	}
	if e.Attempts(rc) != 3 {
		t.Fatalf("it was handed off %d times", e.Attempts(rc))
	}

	if r := h.handOff(t, e); r.Failed != 1 {
		t.Fatalf("the fifth pass: %+v", r)
	}
	s := h.handOffState(t, gives)
	if s.status != "failed" || s.reason != "RTE-6002" || s.attempts != 5 || !s.final || s.billable == nil || *s.billable {
		t.Fatalf("after 5 attempts: %+v", s)
	}
	if o := h.outcomes(t, gives); o != "nacked,not_routed,unconfirmed,nacked,nacked" {
		t.Fatalf("its log = %q", o)
	}
	if !h.ledger.Released(holdOf(gives)) {
		t.Fatal("its hold wasn't released")
	}
	if r := h.handOff(t, e); r.Claimed != 0 || e.Attempts(gc) != 5 {
		t.Fatalf("a failed message claimed again: %+v, %d attempts", r, e.Attempts(gc))
	}
	if _, held := h.ledger.Holds()[holdOf(recovers)]; !held {
		t.Fatal("the sent message's hold went")
	}
}

// TestHandOff_RefusedOutright: a hand-off the adapter can never send
// fails at once, without retries.
func TestHandOff_RefusedOutright(t *testing.T) {
	h := newHarness(t)
	e := messagingdeps.NewEngine()
	id, c := h.send(t, "0700000006")
	e.FailNext(c, fmt.Errorf("%w: a field v3 can't take", adapters.ErrInvalidHandOff))
	if r := h.handOff(t, e); r.Failed != 1 {
		t.Fatalf("%+v", r)
	}
	if s := h.handOffState(t, id); s.status != "failed" || s.reason != "RTE-6002" || s.attempts != 1 {
		t.Fatalf("%+v", s)
	}
	if o := h.outcomes(t, id); o != "refused" {
		t.Fatalf("log = %q", o)
	}
	if !h.ledger.Released(holdOf(id)) {
		t.Fatal("hold not released")
	}
}

// TestHandOff_BrokerDown is the phase's resilience test: with the
// engine's broker unreachable, messages stay accepted with no attempt
// counted, an alert is logged once, and when it returns each goes out
// exactly once with its one hold untouched.
func TestHandOff_BrokerDown(t *testing.T) {
	h := newHarness(t)
	e, fake, proxy := realEngine(t)
	var ids []uuid.UUID
	for i := 1; i <= 3; i++ {
		id, _ := h.send(t, fmt.Sprintf("07000000%02d", 10+i))
		ids = append(ids, id)
	}

	proxy.Cut()
	for pass := 0; pass < 3; pass++ {
		r := h.handOff(t, e)
		if !r.BrokerDown || r.Sent != 0 || r.Failed != 0 {
			t.Fatalf("pass %d while down: %+v", pass, r)
		}
	}
	for _, id := range ids {
		if s := h.handOffState(t, id); s.status != "accepted" || s.attempts != 0 {
			t.Fatalf("while down: %+v", s)
		}
		if o := h.outcomes(t, id); o != "" {
			t.Fatalf("logged while down: %q", o)
		}
	}
	if n := strings.Count(h.logs.String(), "alert=sms_engine_unreachable"); n != 1 {
		t.Fatalf("%d alerts, want 1:\n%s", n, h.logs.String())
	}

	proxy.Restore()
	r := h.handOff(t, e)
	if r.BrokerDown || r.Sent != 3 {
		t.Fatalf("after it returned: %+v", r)
	}
	waitDeliveries(t, fake, 3)
	if r := h.handOff(t, e); r.Claimed != 0 {
		t.Fatalf("claimed again: %+v", r)
	}
	if n := len(fake.Deliveries()); n != 3 {
		t.Fatalf("%d deliveries, want 3", n)
	}
	if !strings.Contains(h.logs.String(), "SMS engine reachable again") {
		t.Fatal("no recovery logged")
	}
	holds := h.ledger.Holds()
	for _, id := range ids {
		if s := h.handOffState(t, id); s.status != "sent" || s.attempts != 1 {
			t.Fatalf("after: %+v", s)
		}
		if _, held := holds[holdOf(id)]; !held || h.ledger.Released(holdOf(id)) {
			t.Fatal("a hold was settled or released")
		}
	}
	if len(holds) != 3 {
		t.Fatalf("%d holds, want 3", len(holds))
	}
}

// TestHandOff_TwoWorkers: passes running at once hand each message off
// exactly once.
func TestHandOff_TwoWorkers(t *testing.T) {
	h := newHarness(t)
	e := messagingdeps.NewEngine()
	var corrs []string
	for i := 0; i < 40; i++ {
		_, c := h.send(t, fmt.Sprintf("07000000%02d", 20+i))
		corrs = append(corrs, c)
	}
	cfg := app.HandOffConfig{BatchSize: 7, MaxAttempts: 5}
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				r, err := h.svc.HandOff(context.Background(), e, cfg)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				total += r.Sent
				mu.Unlock()
				if r.Claimed == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	if total != 40 {
		t.Fatalf("%d sent, want 40", total)
	}
	for _, c := range corrs {
		if n := e.Attempts(c); n != 1 {
			t.Fatalf("%s handed off %d times", c, n)
		}
	}
}

// TestHandOff_AStalledPassDoesNotHoldUpAnother: while one pass waits on
// the engine, holding its messages, another takes the next ones.
func TestHandOff_AStalledPassDoesNotHoldUpAnother(t *testing.T) {
	h := newHarness(t)
	e := messagingdeps.NewEngine()
	var corrs []string
	for i := 0; i < 4; i++ {
		_, c := h.send(t, fmt.Sprintf("07000000%02d", 70+i))
		corrs = append(corrs, c)
	}
	release := e.Stall(corrs[0])
	defer release()
	cfg := app.HandOffConfig{BatchSize: 2, MaxAttempts: 5}
	first := make(chan app.HandOffResult, 1)
	go func() {
		r, err := h.svc.HandOff(context.Background(), e, cfg)
		if err != nil {
			t.Error(err)
		}
		first <- r
	}()
	deadline := time.Now().Add(10 * time.Second)
	for e.Attempts(corrs[0]) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first pass never reached the engine")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := h.svc.HandOff(ctx, e, cfg)
	if err != nil || r.Sent != 2 {
		t.Fatalf("the second pass: %+v, %v (it waited on the first's messages)", r, err)
	}
	release()
	if r := <-first; r.Sent != 2 {
		t.Fatalf("the first pass: %+v", r)
	}
	for _, c := range corrs {
		if n := e.Attempts(c); n != 1 {
			t.Fatalf("%s handed off %d times", c, n)
		}
	}
}

// realEngine is the adapter on RabbitMQ through a proxy the test can cut,
// with the fake engine consuming v3's queues.
func realEngine(t *testing.T) (*adapters.Engine, *smsengine.Engine, *testkit.Proxy) {
	t.Helper()
	raw := testkit.StartRabbitMQURL(t)
	conn, err := amqp.Dial(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var bases []string
	for _, q := range adapters.AllowedQueues() {
		bases = append(bases, string(q))
	}
	fake, err := smsengine.Start(conn, bases)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fake.Close() })
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	proxy := testkit.NewProxy(t, u.Host)
	u.Host = proxy.Addr()
	cfg := adapters.DefaultEngineConfig()
	cfg.URL, cfg.DLRURL, cfg.PublishTimeout = u.String(), "https://api.example.test/v1/messaging/dlr/token", 5*time.Second
	cfg.TimeZone, err = time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	e, err := adapters.NewEngine(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, fake, proxy
}

func waitDeliveries(t *testing.T, fake *smsengine.Engine, n int) []smsengine.Delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := fake.WaitFor(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
