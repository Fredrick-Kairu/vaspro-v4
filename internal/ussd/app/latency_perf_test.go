//go:build integration && perf

package app_test

import (
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// TestStepLatency_WithinTheBudget: a step whose URLs miss is answered
// within the network's budget (the test pack's 600ms): the primary's
// share then the failover's answer; both missing, the default message; a
// menu's api_call missing, its on_error screen. Run alone by make
// test-perf; the integration tests check only that each deadline cuts
// its call.
func TestStepLatency_WithinTheBudget(t *testing.T) {
	h := newHarness(t)
	const budget = 600 * time.Millisecond
	within := func(name string, step func()) {
		t.Helper()
		began := time.Now()
		step()
		if took := time.Since(began); took > budget {
			t.Errorf("%s took %v, more than the network's %v budget", name, took, budget)
		}
	}

	primary := newClientApp(t, script("MISS", "MISS"))
	failover := newClientApp(t, script("CON From failover", "MISS"))
	h.seed(appSpec{mode: store.UssdAppModeCallback, url: primary.URL, failover: failover.URL,
		secret: []byte("test-callback-secret-0000000000000000")}, channel(13))
	within("the primary missing, the failover answering", func() {
		if got := h.step(form("gw-l1", "*309*13#", "")); got != cont("From failover") {
			t.Fatalf("%+v", got)
		}
	})
	within("both missing", func() {
		if got := h.step(form("gw-l1", "*309*13#", "1")); got != end("Try again later") {
			t.Fatalf("%+v", got)
		}
	})

	api := newClientApp(t, script("MISS"))
	h.menuOn(14, `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bal"}]},
	  "bal":{"kind":"api_call","url":"`+api.URL+`","branches":{"ok":"done"},"on_error":"sorry"},
	  "done":{"kind":"end","text":"Done"},
	  "sorry":{"kind":"end","text":"Try later"}}}`)
	h.step(form("gw-l2", "*309*14#", ""))
	within("an api_call missing", func() {
		if got := h.step(form("gw-l2", "*309*14#", "1")); got != end("Try later") {
			t.Fatalf("%+v", got)
		}
	})
}
