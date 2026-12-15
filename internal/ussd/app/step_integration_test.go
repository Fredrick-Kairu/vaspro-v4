//go:build integration

package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/signing"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

func cont(s string) app.Result { return app.Result{Answer: adapters.Answer{Continue: true, Screen: s}} }
func end(s string) app.Result  { return app.Result{Answer: adapters.Answer{Screen: s}} }

// TestHandle_CallbackApp: a developer callback (task 11.5): v4's fields,
// signed with the app's secret; the session's steps; its end recorded
// once, the number hashed; a repeated step answered again without the
// app.
func TestHandle_CallbackApp(t *testing.T) {
	h := newHarness(t)
	secret := []byte("test-callback-secret-0000000000000000")
	client := newClientApp(t, script("CON Menu\n1. Balance", "END Your balance is 250"))
	h.seed(appSpec{mode: store.UssdAppModeCallback, url: client.URL, secret: secret}, channel(12))

	if got := h.step(form("gw-1", "*309*12#", "")); got != cont("Menu\n1. Balance") {
		t.Fatalf("start: %+v", got)
	}
	if got := h.step(form("gw-1", "*309*12#", "1")); got != end("Your balance is 250") {
		t.Fatalf("input: %+v", got)
	}
	if got := h.step(form("gw-1", "*309*12#", "1")); got != end("Your balance is 250") || client.calls() != 2 {
		t.Fatalf("the gateway's retry: %+v, the app called %d times", got, client.calls())
	}

	first, second := client.call(0), client.call(1)
	if err := signing.VerifyV1(secret, first.header.Get(adapters.HeaderUSSDTimestamp), first.header.Get(adapters.HeaderUSSDSignature), first.body, t0, time.Minute); err != nil {
		t.Errorf("the callback's signature: %v", err)
	}
	if _, err := uuid.Parse(first.form.Get("sessionId")); err != nil || first.form.Get("phoneNumber") != "+254700000001" ||
		first.form.Get("networkCode") != "SAFARICOM" || first.form.Get("serviceCode") != "*309*12#" || first.form.Get("text") != "" {
		t.Errorf("the start's fields: %v", first.form)
	}
	if second.form.Get("text") != "1" || second.form.Get("sessionId") != first.form.Get("sessionId") {
		t.Errorf("the input's fields: %v", second.form)
	}

	events := h.ended()
	if len(events) != 1 {
		t.Fatalf("%d ended events, want 1", len(events))
	}
	e := events[0]
	if e["reason"] != "app_end" || e["steps"] != float64(2) || e["msisdn_hash"] != numberHash() || e["network"] != "SAFARICOM" ||
		e["code"] != "*309*12#" || e["environment"] != "live" || e["tenant_id"] != h.tenant.String() || e["session_id"] != first.form.Get("sessionId") {
		t.Errorf("the event: %v", e)
	}
	if h.dailySessions() != 1 || h.ledger.Holds() != 1 {
		t.Errorf("counted %d sessions, %d holds; want 1 and 1", h.dailySessions(), h.ledger.Holds())
	}
	if h.metrics.ended["live/app_end"] != 1 {
		t.Errorf("metrics: %v", h.metrics.ended)
	}
}

// TestHandle_ExternalApp: v3's parity: the gateway's own request passed
// through unchanged, unsigned, and the answer relayed.
func TestHandle_ExternalApp(t *testing.T) {
	h := newHarness(t)
	client := newClientApp(t, script("CON Hello", "END Bye"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, store.CreateCodeParams{
		Kind: store.UssdCodeKindUssdCode, Status: store.UssdCodeStatusActive, Code: pgtype.Text{String: "*483*77#", Valid: true},
		Network: pgtype.Text{String: "SAFARICOM", Valid: true}, Source: "application_item", SourceRef: pgtype.Text{String: uuid.NewString(), Valid: true}})

	start := form("gw-2", "*483*77#", "")
	if got := h.step(start); got != cont("Hello") {
		t.Fatalf("start: %+v", got)
	}
	input := form("gw-2", "*483*77#", "2")
	if got := h.step(input); got != end("Bye") {
		t.Fatalf("input: %+v", got)
	}
	for i, want := range []string{start.Encode(), input.Encode()} {
		c := client.call(i)
		if string(c.body) != want || c.header.Get("Content-Type") != "application/x-www-form-urlencoded" || c.header.Get(adapters.HeaderUSSDSignature) != "" {
			t.Errorf("call %d: %q %v; want the gateway's body, unsigned", i, c.body, c.header)
		}
	}
}

// TestHandle_Failover: the roadmap's test: a URL missing its share of the
// budget goes to the failover URL, then to the default message; the next
// step tries the client's URL first again.
func TestHandle_Failover(t *testing.T) {
	h := newHarness(t)
	primary := newClientApp(t, script("MISS", "CON From primary", "MISS"))
	failover := newClientApp(t, script("CON From failover", "MISS"))
	h.seed(appSpec{mode: store.UssdAppModeCallback, url: primary.URL, failover: failover.URL, secret: []byte("test-callback-secret-0000000000000000")}, channel(13))

	began := time.Now()
	if got := h.step(form("gw-3", "*309*13#", "")); got != cont("From failover") {
		t.Fatalf("the primary missed: %+v", got)
	}
	if took := time.Since(began); took > deadlineCut {
		t.Errorf("the step took %v: the primary's deadline didn't cut its call (the 600ms budget itself: TestStepLatency_WithinTheBudget, make test-perf)", took)
	}
	if got := h.step(form("gw-3", "*309*13#", "1")); got != cont("From primary") || failover.calls() != 1 {
		t.Fatalf("the next step: %+v (failover called %d times)", got, failover.calls())
	}
	began = time.Now()
	if got := h.step(form("gw-3", "*309*13#", "1*2")); got != end("Try again later") {
		t.Fatalf("both missed: %+v", got)
	}
	if took := time.Since(began); took > deadlineCut {
		t.Errorf("both missing took %v: a deadline didn't cut its call", took)
	}
	// Steps count the app's screens (task 11.3): the default message isn't one.
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "app_failed" || e[0]["steps"] != float64(2) {
		t.Fatalf("the event: %v", e)
	}
}

func TestHandle_NoFailover(t *testing.T) {
	h := newHarness(t)
	for i, bad := range []string{"MISS", "no marker", "CON"} {
		client := newClientApp(t, script(bad))
		ext := int32(14 + i)
		h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(ext))
		code := "*309*" + string(rune('0'+ext/10)) + string(rune('0'+ext%10)) + "#"
		if got := h.step(form("gw-4-"+string(rune('a'+i)), code, "")); got != end("Try again later") {
			t.Errorf("%q: %+v, want the default message", bad, got)
		}
	}
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: "https://app.example.com/ussd"}, channel(17))
	if got := h.step(form("gw-4-500", "*309*17#", "")); got != end("Try again later") {
		t.Errorf("an unreachable URL: %+v", got)
	}
}

// TestHandle_ChargingNotEnabled: live before 11.7: no session runs
// uncharged; its own reason, never a low-balance alert, counted apart.
func TestHandle_ChargingNotEnabled(t *testing.T) {
	h := newHarness(t)
	h.svc.Charger = app.ChargingNotEnabled{}
	client := newClientApp(t, script("CON never"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, unavailable: "Service closed"}, channel(20))

	if got := h.step(form("gw-5", "*309*20#", "")); got != end("Service closed") || client.calls() != 0 {
		t.Fatalf("got %+v, the app called %d times", got, client.calls())
	}
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "charging_not_enabled" || e[0]["tokens_charged"] != "0" {
		t.Fatalf("the event: %v", e)
	}
	if h.dailySessions() != 0 || h.metrics.ended["live/charging_not_enabled"] != 1 || h.metrics.ended["live/no_funds"] != 0 {
		t.Fatalf("counted %d sessions; metrics %v", h.dailySessions(), h.metrics.ended)
	}
	h.ledger.SetTokens(h.tenant, "0") // an empty wallet
	h.svc.Charger = h.charger
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(21))
	if got := h.step(form("gw-5b", "*309*21#", "")); got != end(h.svc.Pack.USSD.UnavailableMessage) {
		t.Fatalf("no funds: %+v", got)
	}
	if h.metrics.ended["live/no_funds"] != 1 {
		t.Fatalf("metrics %v", h.metrics.ended)
	}
}

// TestHandle_Unavailable: no code, a suspended one, a menu app with no
// published version: the unavailable message, the app's else the pack's.
func TestHandle_Unavailable(t *testing.T) {
	h := newHarness(t)
	pack := h.svc.Pack.USSD.UnavailableMessage
	if got := h.step(form("gw-6", "*309*99#", "")); got != end(pack) {
		t.Fatalf("no code: %+v", got)
	}
	if got := h.step(form("gw-6b", "*555#", "")); got != end(pack) {
		t.Fatalf("a parent that isn't VASPRO's: %+v", got)
	}
	foreign := channel(30)
	foreign.Parent = pgtype.Text{String: "555", Valid: true}
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: "https://app.example.com/ussd"}, foreign)
	if got := h.step(form("gw-6e", "*555*30#", "")); got != end(pack) {
		t.Fatalf("a channel on a parent that isn't VASPRO's: %+v", got)
	}
	if len(h.ended()) != 0 {
		t.Fatal("a session with no code was recorded")
	}
	client := newClientApp(t, script("CON never"))
	suspended := channel(22)
	suspended.Status = store.UssdCodeStatusSuspended
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, unavailable: "Paused"}, suspended)
	if got := h.step(form("gw-6c", "*309*22#", "")); got != end("Paused") {
		t.Fatalf("suspended: %+v", got)
	}
	h.seed(appSpec{mode: store.UssdAppModeMenu, secret: []byte("test-app-signing-secret-000000000000")}, channel(23))
	if got := h.step(form("gw-6d", "*309*23#", "")); got != end(pack) {
		t.Fatalf("a menu app with nothing published: %+v", got)
	}
	if e := h.ended(); len(e) != 2 || e[0]["reason"] != "unavailable" || e[1]["reason"] != "unavailable" || client.calls() != 0 || h.ledger.Holds() != 0 {
		t.Fatalf("events %v, app calls %d, holds %d", e, client.calls(), h.ledger.Holds())
	}
}

// TestHandle_UnknownNetwork: never an error to the gateway: END with the
// code's unavailable message (else the pack's), counted for an alert.
func TestHandle_UnknownNetwork(t *testing.T) {
	h := newHarness(t)
	client := newClientApp(t, script("CON never"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, unavailable: "Not on your network yet"}, channel(24))
	f := form("gw-7", "*309*24#", "")
	f.Set("networkCode", "63905")
	if got := h.step(f); got != end("Not on your network yet") {
		t.Fatalf("got %+v", got)
	}
	f = form("gw-7b", "*309*98#", "")
	f.Set("networkCode", "63905")
	if got := h.step(f); got != end(h.svc.Pack.USSD.UnavailableMessage) {
		t.Fatalf("no code: %+v", got)
	}
	if len(h.metrics.unknown) != 2 || h.metrics.unknown[0] != "vaspro/63905" || client.calls() != 0 || len(h.ended()) != 0 {
		t.Fatalf("unknown %v, calls %d", h.metrics.unknown, client.calls())
	}
}

// TestHandle_EndNotice: the gateway's notice ends a live session with its
// reason; a notice for a session v4 doesn't have is acknowledged.
func TestHandle_EndNotice(t *testing.T) {
	h := newHarness(t)
	client := newClientApp(t, script("CON Enter amount"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(25))
	h.step(form("gw-8", "*309*25#", ""))

	notice := form("gw-8", "*309*25#", "")
	notice.Del("text")
	notice.Set("status", "Incomplete")
	if got := h.step(notice); !got.Ack {
		t.Fatalf("notice: %+v", got)
	}
	if got := h.step(notice); !got.Ack {
		t.Fatalf("a repeated notice: %+v", got)
	}
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "user_cancel" {
		t.Fatalf("events %v", e)
	}
	notice.Set("sessionId", "gw-unknown")
	if got := h.step(notice); !got.Ack {
		t.Fatalf("an unknown session's notice: %+v", got)
	}
	if got := h.step(form("gw-8", "*309*25#", "5")); got != end("") || client.calls() != 1 {
		t.Fatalf("a step after the end: %+v", got)
	}
}

// TestHandle_SuccessNoticeOnALiveSession: the gateway says Success, though
// v4 hadn't ended the session: ended as the network's end.
func TestHandle_SuccessNoticeOnALiveSession(t *testing.T) {
	h := newHarness(t)
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: newClientApp(t, script("CON Waiting")).URL}, channel(31))
	h.step(form("gw-11", "*309*31#", ""))
	notice := form("gw-11", "*309*31#", "")
	notice.Del("text")
	notice.Set("status", "Success")
	if got := h.step(notice); !got.Ack {
		t.Fatalf("notice: %+v", got)
	}
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "network_end" {
		t.Fatalf("events %v", e)
	}
}

// TestHandle_StepAfterTheTimeout: a step that arrives after the network's
// timeout, before any sweep, ends the session as timed out, without
// asking the app.
func TestHandle_StepAfterTheTimeout(t *testing.T) {
	h := newHarness(t)
	client := newClientApp(t, script("CON Waiting", "END too late"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(32))
	h.step(form("gw-12", "*309*32#", ""))
	h.clk.Advance(h.svc.Pack.USSD.Networks["SAFARICOM"].SessionTimeout)
	if got := h.step(form("gw-12", "*309*32#", "1")); got != end("") || client.calls() != 1 {
		t.Fatalf("got %+v, the app called %d times", got, client.calls())
	}
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "timeout" {
		t.Fatalf("events %v", e)
	}
}

// TestSweep_Timeout: a session with no step within the network's timeout
// is ended by the sweep and recorded; an ended one whose record failed
// is recorded by the next sweep.
func TestSweep_Timeout(t *testing.T) {
	h := newHarness(t)
	client := newClientApp(t, script("CON Waiting"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(26))
	h.step(form("gw-9", "*309*26#", ""))

	if n, err := h.svc.Sweep(context.Background()); err != nil || n != 0 || len(h.ended()) != 0 {
		t.Fatalf("before the timeout: %d swept, %v", n, err)
	}
	timeout := h.svc.Pack.USSD.Networks["SAFARICOM"].SessionTimeout
	h.clk.Advance(timeout)
	if n, err := h.svc.Sweep(context.Background()); err != nil || n != 1 {
		t.Fatalf("at the timeout: %d swept, %v", n, err)
	}
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "timeout" {
		t.Fatalf("events %v", e)
	}
	if n, _ := h.svc.Sweep(context.Background()); n != 0 || len(h.ended()) != 1 {
		t.Fatalf("a second sweep: %d swept, %d events", n, len(h.ended()))
	}
	if got := h.step(form("gw-9", "*309*26#", "1")); got != end("") {
		t.Fatalf("a step after the timeout: %+v", got)
	}

	// The record fails (the service can't write the outbox for the
	// moment): the step is still answered, and the next sweep records the
	// session, once.
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: newClientApp(t, script("END Done")).URL}, channel(27))
	ctx := context.Background()
	if _, err := h.super.Exec(ctx, `REVOKE INSERT ON ussd.outbox_events FROM ussd_service`); err != nil {
		t.Fatal(err)
	}
	if got := h.step(form("gw-9b", "*309*27#", "")); got != end("Done") {
		t.Fatalf("answered while the record fails: %+v", got)
	}
	if n, err := h.svc.Sweep(ctx); n != 0 || err == nil || len(h.ended()) != 1 {
		t.Fatalf("a sweep while it still fails: %d recorded, %v, %d events", n, err, len(h.ended()))
	}
	if _, err := h.super.Exec(ctx, `GRANT INSERT ON ussd.outbox_events TO ussd_service`); err != nil {
		t.Fatal(err)
	}
	if n, err := h.svc.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("the sweep after: %d, %v", n, err)
	}
	if e := h.ended(); len(e) != 2 || e[1]["reason"] != "app_end" {
		t.Fatalf("events %v", e)
	}
	if n, _ := h.svc.Sweep(ctx); n != 0 || len(h.ended()) != 2 {
		t.Fatal("recorded twice")
	}
}

// TestHandle_LongScreens: passed through (v3's behaviour), counted by
// encoding against the pack's lengths.
func TestHandle_LongScreens(t *testing.T) {
	h := newHarness(t)
	gsm := strings.Repeat("a", 182)
	client := newClientApp(t, script("CON "+gsm, "CON "+gsm+"€", "CON "+strings.Repeat("✓", 80), "END "+strings.Repeat("✓", 81)))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(28))
	for i, want := range []app.Result{cont(gsm), cont(gsm + "€"), cont(strings.Repeat("✓", 80)), end(strings.Repeat("✓", 81))} {
		text := strings.TrimPrefix(strings.Repeat("*1", i), "*")
		if got := h.step(form("gw-10", "*309*28#", text)); got != want {
			t.Fatalf("step %d: %+v", i, got)
		}
	}
	if len(h.metrics.long) != 2 || h.metrics.long[0] != "gsm7/184/182" || h.metrics.long[1] != "ucs2/81/80" {
		t.Fatalf("long screens: %v", h.metrics.long)
	}
}
