//go:build integration && perf

package app_test

import (
	"context"
	"fmt"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/smsengine"
)

// A million recipients, expanded and handed off within the target with
// flat memory (ROADMAP Phase 7's load test; OQ-30's target: under 10
// minutes on the reference machine, peak heap growth under 64 MB).
const (
	loadRecipients = 1_000_000
	loadTarget     = 10 * time.Minute
	loadHeap       = 64 << 20
)

// TestCampaign_MillionRecipients runs the runner and the batch hand-off
// together against the real broker, as the service's loops do, with the
// pace at its ceiling. The numbers are made up from +254700000000
// upwards, a block around KE's reserved one (data model §11's test
// numbers note): they never leave the test's broker and database.
func TestCampaign_MillionRecipients(t *testing.T) {
	if testing.Short() {
		t.Skip("a load test")
	}
	ctx := context.Background()
	h := campaignHarness(t, func(d *app.Deps) {
		d.Campaigns = app.CampaignConfig{MaxPace: 6000, PageSize: 500, InlineWait: time.Second, Runners: 1}
	})
	h.ledger.Fund(h.tenant, decimal.NewFromInt(loadRecipients))
	engine, fake := countingEngine(t)
	group := uuid.New()
	h.contacts.SetGeneratedAudience(group, loadRecipients, func(i int) string { return fmt.Sprintf("+254700%06d", i) })
	req := groupCampaign(group)
	req.Pace = 6000

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Add(1)
	go func() {
		defer sampler.Done()
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
		}
	}()

	began := time.Now()
	c := h.create(t, req)
	runCtx, cancel := context.WithTimeout(ctx, loadTarget)
	defer cancel()
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { // the runner, as Run's campaign loop
		defer loops.Done()
		for runCtx.Err() == nil {
			if h.campaignStatus(t, c.ID) == "sending" {
				return
			}
			if _, err := h.svc.RunCampaigns(runCtx); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() { // the batch hand-off, as Run's hand-off loop
		defer loops.Done()
		for runCtx.Err() == nil {
			res, err := h.svc.HandOffBatches(runCtx, engine, app.EnvLive, 20, 5)
			if err != nil {
				t.Error(err)
				return
			}
			if res.Claimed == 0 && h.campaignStatus(t, c.ID) == "sending" && h.count(t, `SELECT count(*) FROM handoff_batches WHERE status = 'held'`) == 0 {
				return
			}
		}
	}()
	loops.Wait()
	for runCtx.Err() == nil {
		if _, items := fake.Counted(); items == loadRecipients {
			break
		}
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // polling the broker's consumer, with the deadline above
	}
	took := time.Since(began)
	close(stop)
	sampler.Wait()

	messages, items := fake.Counted()
	growth := int64(peak.Load()) - int64(base.HeapAlloc)
	t.Logf("%d recipients expanded and handed off in %s as %d batches; peak heap growth %.1f MB",
		items, took.Round(time.Second), messages, float64(growth)/(1<<20))
	if items != loadRecipients || messages != loadRecipients/500 {
		t.Fatalf("the engine got %d items in %d messages", items, messages)
	}
	if took > loadTarget {
		t.Fatalf("took %s, target %s", took, loadTarget)
	}
	if growth > loadHeap {
		t.Fatalf("peak heap growth %d MB, limit %d MB", growth>>20, loadHeap>>20)
	}
	got := h.campaign(t, c.ID)
	if got.Status != "sending" || got.Accepted != loadRecipients || got.Recipients != loadRecipients {
		t.Fatalf("%+v", got)
	}
	if n := h.count(t, `SELECT count(*) FROM messages WHERE campaign_id = $1 AND status = 'sent'`, c.ID); n != loadRecipients {
		t.Fatalf("%d sent", n)
	}
	if n := len(h.ledger.Holds()); n != loadRecipients/500 {
		t.Fatalf("%d holds, want one per batch", n)
	}
}

func (h harness) campaignStatus(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	if err := h.super.QueryRow(context.Background(), `SELECT status FROM campaigns WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// countingEngine is the real adapter on a real broker, consumed by the
// fake engine counting what arrives.
func countingEngine(t *testing.T) (*adapters.Engine, *smsengine.Engine) {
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
	fake, err := smsengine.Start(conn, bases, smsengine.CountOnly())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fake.Close() })
	if _, err := url.Parse(raw); err != nil {
		t.Fatal(err)
	}
	cfg := adapters.DefaultEngineConfig()
	cfg.URL, cfg.DLRURL, cfg.PublishTimeout = raw, "https://api.example.test/v1/messaging/dlr/token", 10*time.Second
	if cfg.TimeZone, err = time.LoadLocation("Africa/Nairobi"); err != nil {
		t.Fatal(err)
	}
	e, err := adapters.NewEngine(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, fake
}
