//go:build integration

package app_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

const validity = 48 * time.Hour

func (h harness) expiresAt(t *testing.T, id uuid.UUID) time.Time {
	t.Helper()
	var at time.Time
	if err := h.super.QueryRow(context.Background(), `SELECT expires_at FROM messages WHERE id = $1`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at.UTC()
}

func (h harness) expire(t *testing.T) int {
	t.Helper()
	n, err := h.svc.ExpireMessages(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestExpiry (task 7.10, OQ-29): a message that reached the engine and
// had no final report by its deadline expires with DLR-7010, not charged
// in KE; one that never left v4 fails RTE-6002; the deadline counts from
// when it could first go, and its hold outlives it by an hour.
func TestExpiry(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	t0 := h.clk.Now()
	sent, c := h.sentMessage(t, "0700000001")
	delivered, dc := h.sentMessage(t, "0700000002")
	h.report(t, dlr(dc, 1, "stat:DELIVRD"))
	if got := h.expiresAt(t, sent); !got.Equal(t0.Add(validity).UTC()) {
		t.Fatalf("deadline %s, want %s", got, t0.Add(validity))
	}
	if hold := h.ledger.Holds()[holdOf(sent)]; !hold.ExpiresAt.Equal(t0.Add(validity + time.Hour)) {
		t.Fatalf("the hold expires at %s, not an hour after the message", hold.ExpiresAt)
	}

	// Sent 10 hours late: its deadline still counts from acceptance.
	late, _ := h.send(t, "0700000003")
	acceptedLate := h.clk.Now()
	h.clk.Advance(10 * time.Hour)
	if _, err := h.svc.HandOff(ctx, messagingdeps.NewEngine(), handOffCfg); err != nil {
		t.Fatal(err)
	}
	if got := h.expiresAt(t, late); !got.Equal(acceptedLate.Add(validity).UTC()) {
		t.Fatalf("a late send's deadline %s", got)
	}

	// Never handed off: the broker down until the deadline.
	stuck, sc := h.send(t, "0700000004")
	stuckAt := h.clk.Now()

	h.clk.Set(t0.Add(validity - time.Second))
	if n := h.expire(t); n != 0 {
		t.Fatalf("a second early: %d", n)
	}
	h.clk.Set(t0.Add(validity))
	if n := h.expire(t); n != 2 { // sent and late (accepted at the same instant)
		t.Fatalf("at the deadline: %d, want 2", n)
	}
	for _, id := range []uuid.UUID{sent, late} {
		s := h.reportState(t, id)
		if s.status != "expired" || s.reason != "DLR-7010" || yes(s.billable) || !s.settled || !h.ledger.Released(holdOf(id)) {
			t.Fatalf("expired: %+v", s)
		}
	}
	if s := h.reportState(t, delivered); s.status != "delivered" {
		t.Fatalf("a delivered message changed: %+v", s)
	}

	t.Run("a report after expiry changes nothing", func(t *testing.T) {
		h.report(t, dlr(c, 1, "stat:DELIVRD late"))
		if s := h.reportState(t, sent); s.status != "expired" {
			t.Fatalf("%+v", s)
		}
		if n := h.ledger.SettleCalls(holdOf(sent)); n != 1 {
			t.Fatalf("settled %d times", n)
		}
	})
	t.Run("never handed off: failed RTE-6002, released, never handed off after", func(t *testing.T) {
		h.clk.Set(stuckAt.Add(validity))
		e := messagingdeps.NewEngine()
		if r, err := h.svc.HandOff(ctx, e, handOffCfg); err != nil || e.Attempts(sc) != 0 {
			t.Fatalf("handed off at its deadline: %+v, %v", r, err)
		}
		if n := h.expire(t); n != 1 {
			t.Fatalf("expired %d", n)
		}
		s := h.reportState(t, stuck)
		if s.status != "failed" || s.reason != "RTE-6002" || yes(s.billable) || !h.ledger.Released(holdOf(stuck)) {
			t.Fatalf("%+v", s)
		}
		if n := h.expire(t); n != 0 {
			t.Fatalf("a second sweep: %d", n)
		}
	})
}

// TestExpiry_WindowAndResubmission: a queued promotional message's
// deadline counts from its window; one waiting to be handed off again
// after a refusal expires like a sent one.
func TestExpiry_WindowAndResubmission(t *testing.T) {
	h := newHarness(t)
	h.clk.Set(time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC)) // 22:00 Nairobi
	promo := sms("0700000010")
	promo.Purpose = "promotional"
	m, err := h.svc.SendMessage(context.Background(), h.sender, h.tenant, promo)
	if err != nil || m.Status != "queued" {
		t.Fatalf("%+v, %v", m, err)
	}
	window := time.Date(2026, 11, 25, 5, 0, 0, 0, time.UTC)
	if got := h.expiresAt(t, m.ID); !got.Equal(window.Add(validity)) {
		t.Fatalf("a queued message's deadline %s, want %s", got, window.Add(validity))
	}

	waiting, c := h.sentMessage(t, "0700000011")
	h.report(t, dlr(c, 16, "NACK/REJECTED"))
	h.clk.Set(h.expiresAt(t, waiting))
	if n := h.expire(t); n != 1 {
		t.Fatalf("expired %d", n)
	}
	if s := h.reportState(t, waiting); s.status != "expired" || s.reason != "DLR-7010" || !s.waitUntil.IsZero() {
		t.Fatalf("%+v", s)
	}
}

// TestExpiry_Charged: a pack that charges expiry captures the tokens.
func TestExpiry_Charged(t *testing.T) {
	h := newHarness(t, func(d *app.Deps) { d.Reports.Rules.ExpiredBillable = true })
	id, _ := h.sentMessage(t, "0700000020")
	h.clk.Set(h.expiresAt(t, id))
	if n := h.expire(t); n != 1 {
		t.Fatalf("expired %d", n)
	}
	got, ok := h.ledger.SettledAs(holdOf(id))
	if s := h.reportState(t, id); s.status != "expired" || !yes(s.billable) || !ok || !got.Tokens.Equal(decimal.NewFromInt(1)) || got.Events != 1 {
		t.Fatalf("%+v, captured %+v %v", s, got, ok)
	}
}

// TestExpiry_Concurrent: sweeps at once expire each message once.
func TestExpiry_Concurrent(t *testing.T) {
	h := newHarness(t)
	var ids []uuid.UUID
	for i := 0; i < 20; i++ {
		id, _ := h.send(t, "0700000030")
		ids = append(ids, id)
	}
	if _, err := h.svc.HandOff(context.Background(), messagingdeps.NewEngine(), handOffCfg); err != nil {
		t.Fatal(err)
	}
	h.clk.Set(h.expiresAt(t, ids[0]))
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n, err := h.svc.ExpireMessages(context.Background(), 3)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				total += n
				mu.Unlock()
				if n == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	if total != 20 {
		t.Fatalf("expired %d, want 20", total)
	}
	for _, id := range ids {
		if n := h.ledger.SettleCalls(holdOf(id)); n != 1 {
			t.Fatalf("settled %d times", n)
		}
	}
}
