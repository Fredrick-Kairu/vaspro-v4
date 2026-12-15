//go:build integration && perf

package app_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

// TestStepLatency_TenThousandConcurrentSessions is Phase 11's load test
// (ROADMAP: "10,000 concurrent sessions within the latency budget"):
// 10,000 live sessions on one menu app, all started and alive at once
// (the due index holds every one), then each answered twice to its end,
// with 500 steps in flight at a time. Every step is answered within KE's
// response budget for its network (not the integration tests' 600ms),
// and every session is held, captured and recorded once. The ledger is
// the fake: this measures ussd, Redis and PostgreSQL. Run alone by make
// test-perf.
func TestStepLatency_TenThousandConcurrentSessions(t *testing.T) {
	const sessions, inFlight = 10_000, 500
	ctx := context.Background()
	h := newHarness(t)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	h.svc.Pack.USSD.Networks, h.svc.Pack.USSD.BudgetMargin = ke.USSD.Networks, ke.USSD.BudgetMargin
	budget := ke.USSD.Networks["SAFARICOM"].ResponseBudget
	h.menuOn(15, `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bal"},{"label":"Top up","next":"amount"}]},
	  "bal":{"kind":"end","text":"Your balance is 120"},
	  "amount":{"kind":"input","text":"Amount?","next":"thanks","error":"Enter 10 to 1000","validation":{"type":"number","max_len":4,"min":10,"max":1000}},
	  "thanks":{"kind":"end","text":"Thank you"}}}`)

	var mu sync.Mutex
	var took []time.Duration
	var failures atomic.Int64
	step := func(session, text string, want app.Result) {
		f := form(session, "*309*15#", text)
		r := httptest.NewRequest(http.MethodPost, "/v1/ussd/gateway/vaspro", strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		began := time.Now()
		req, err := h.gw.Parse(r)
		if err == nil {
			var got app.Result
			got, err = h.svc.Handle(ctx, app.Step{Gateway: h.gw, Request: req, Body: []byte(f.Encode()), ContentType: "application/x-www-form-urlencoded"})
			if err == nil && got != want {
				err = fmt.Errorf("got %+v, want %+v", got, want)
			}
		}
		d := time.Since(began)
		if err != nil {
			if failures.Add(1) <= 5 {
				t.Errorf("%s %q: %v", session, text, err)
			}
			return
		}
		mu.Lock()
		took = append(took, d)
		mu.Unlock()
	}
	run := func(phase string, each func(i int)) {
		sem := make(chan struct{}, inFlight)
		var wg sync.WaitGroup
		began := time.Now()
		for i := range sessions {
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() { <-sem; wg.Done() }()
				each(i)
			}()
		}
		wg.Wait()
		t.Logf("%s: %d steps in %v", phase, sessions, time.Since(began).Round(time.Millisecond))
	}
	id := func(i int) string { return fmt.Sprintf("gw-load-%05d", i) }

	run("start", func(i int) { step(id(i), "", cont("Welcome\n1. Balance\n2. Top up")) })
	alive, err := h.redis.ZCard(ctx, "ussd:sessions:due:{vaspro}").Result()
	if err != nil || alive != sessions {
		t.Fatalf("%d sessions alive at once, want %d (%v)", alive, sessions, err)
	}
	run("input", func(i int) { step(id(i), "2", cont("Amount?")) })
	run("end", func(i int) { step(id(i), "2*500", end("Thank you")) })

	if n := failures.Load(); n > 0 {
		t.Fatalf("%d steps failed", n)
	}
	slices.Sort(took)
	pct := func(p float64) time.Duration { return took[int(float64(len(took)-1)*p)] }
	t.Logf("%d steps: p50 %v, p95 %v, p99 %v, max %v (budget %v)", len(took), pct(0.50), pct(0.95), pct(0.99), took[len(took)-1], budget)
	if worst := took[len(took)-1]; worst > budget {
		t.Fatalf("the slowest step took %v, more than the network's %v budget", worst, budget)
	}
	if h.ledger.Holds() != sessions {
		t.Fatalf("%d holds, want %d", h.ledger.Holds(), sessions)
	}
	if n := h.dailySessions(); n != sessions {
		t.Fatalf("%d sessions recorded, want %d", n, sessions)
	}
}
