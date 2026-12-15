//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/signing"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// menuOn makes a menu app with graph published, on the shared channel
// *309*<ext>#; its signing secret too.
func (h *harness) menuOn(ext int32, graph string) (app.App, []byte) {
	h.t.Helper()
	ctx := context.Background()
	a, secret, err := h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "live", Name: "Menu", Mode: "menu",
		DefaultMessage: "Try again later"})
	if err != nil {
		h.t.Fatal(err)
	}
	h.publish(a.ID, graph)
	code := channel(ext)
	code.ID, code.TenantID, code.AppID, code.At = uuid.New(), h.tenant, pgtype.UUID{Bytes: a.ID, Valid: true}, t0
	code.Environment = "live"
	if err := h.super.WithTenantTx(ctx, h.tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).CreateCode(ctx, code)
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
	return a, secret
}

func (h *harness) publish(appID uuid.UUID, graph string) {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.apps.SaveDraft(ctx, h.manager(), h.tenant, appID, []byte(graph), false); err != nil {
		h.t.Fatalf("saving: %v", err)
	}
	if _, err := h.apps.Publish(ctx, h.manager(), h.tenant, appID); err != nil {
		h.t.Fatalf("publishing: %v", err)
	}
}

func onlyEnd(text string) string {
	return `{"start":"main","nodes":{"main":{"kind":"menu","text":"` + text + `","options":[{"label":"Go","next":"bye"}]},
	  "bye":{"kind":"end","text":"` + strings.ToLower(text) + ` done"}}}`
}

// TestMenu_Walk: a menu, a choice not offered, an input refused then
// taken, an end; the session recorded with its version and nodes.
func TestMenu_Walk(t *testing.T) {
	h := newHarness(t)
	h.menuOn(12, `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Top up","next":"amount"}]},
	  "amount":{"kind":"input","text":"Amount?","error":"Enter 10 to 1000","next":"thanks",
	    "validation":{"type":"number","max_len":4,"min":10,"max":1000}},
	  "thanks":{"kind":"end","text":"Thank you"}}}`)
	for _, s := range []struct {
		text string
		want app.Result
	}{
		{"", cont("Welcome\n1. Top up")},
		{"9", cont("Welcome\n1. Top up")},
		{"9*1", cont("Amount?")},
		{"9*1*5", cont("Enter 10 to 1000")},
		{"9*1*5", cont("Enter 10 to 1000")}, // the gateway's retry: the same answer
		{"9*1*5*500", end("Thank you")},
		{"9*1*5*500*1", end("Thank you")}, // after the end: the ended answer
	} {
		if got := h.step(form("gw-m1", "*309*12#", s.text)); got != s.want {
			t.Fatalf("text %q: %+v, want %+v", s.text, got, s.want)
		}
	}
	e := h.ended()
	if len(e) != 1 || e[0]["reason"] != "app_end" || e[0]["version"] != float64(1) || e[0]["steps"] != float64(5) ||
		strings.Join(asStrings(e[0]["nodes"]), ",") != "main,amount,thanks" || h.ledger.Holds() != 1 {
		t.Fatalf("event %v, holds %d", e, h.ledger.Holds())
	}
}

// TestPublish_DoesNotChangeSessionsInProgress: a session runs the version
// it started on to its end; a session started after the publish runs the
// new one.
func TestPublish_DoesNotChangeSessionsInProgress(t *testing.T) {
	h := newHarness(t)
	a, _ := h.menuOn(12, onlyEnd("One"))
	if got := h.step(form("gw-p1", "*309*12#", "")); got != cont("One\n1. Go") {
		t.Fatalf("v1's start: %+v", got)
	}
	h.publish(a.ID, onlyEnd("Two"))
	if got := h.step(form("gw-p1", "*309*12#", "1")); got != end("one done") {
		t.Fatalf("the session in progress after the publish: %+v, want v1's end", got)
	}
	if got := h.step(form("gw-p2", "*309*12#", "")); got != cont("Two\n1. Go") {
		t.Fatalf("a new session: %+v, want v2", got)
	}
	if got := h.step(form("gw-p2", "*309*12#", "1")); got != end("two done") {
		t.Fatalf("a new session's end: %+v", got)
	}
	e := h.ended()
	if len(e) != 2 || e[0]["version"] != float64(1) || e[1]["version"] != float64(2) {
		t.Fatalf("events %v", e)
	}
}

// TestRollback_RestoresThePreviousVersion: after a rollback new sessions
// run the previous version; one in progress keeps its own.
func TestRollback_RestoresThePreviousVersion(t *testing.T) {
	h := newHarness(t)
	a, _ := h.menuOn(12, onlyEnd("One"))
	h.publish(a.ID, onlyEnd("Two"))
	if got := h.step(form("gw-r1", "*309*12#", "")); got != cont("Two\n1. Go") {
		t.Fatalf("v2's start: %+v", got)
	}
	if _, err := h.apps.Rollback(context.Background(), h.manager(), h.tenant, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.step(form("gw-r2", "*309*12#", "")); got != cont("One\n1. Go") {
		t.Fatalf("a new session after the rollback: %+v, want v1", got)
	}
	if got := h.step(form("gw-r1", "*309*12#", "1")); got != end("two done") {
		t.Fatalf("the session in progress: %+v, want v2's end", got)
	}
	if got := h.step(form("gw-r2", "*309*12#", "1")); got != end("one done") {
		t.Fatalf("the new session's end: %+v", got)
	}
}

// TestMenu_APICall: the call is signed JSON with the session and the
// inputs; a screen keeps the session on the node and the reply goes in
// the next call; a branch goes on; an undeclared branch, or no answer,
// goes to on_error, else the default message.
func TestMenu_APICall(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("a", 200)
	client := newClientApp(t, script(
		`{"screen":"Your balance is 20\n1. Statement","end":false}`, `{"branch":"ok"}`, // gw-a1
		`{"branch":"nope"}`,                // gw-a2: undeclared
		`{"screen":"`+long+`","end":true}`, // gw-a3: a long screen passes through
		"MISS",                             // gw-a4: no answer, on_error
	))
	graph := `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bal"}]},
	  "bal":{"kind":"api_call","url":"` + client.URL + `/balance","branches":{"ok":"done","retry":"main"},"on_error":"sorry"},
	  "done":{"kind":"end","text":"Done"},
	  "sorry":{"kind":"end","text":"Try later"}}}`
	_, secret := h.menuOn(12, graph)

	h.step(form("gw-a1", "*309*12#", ""))
	if got := h.step(form("gw-a1", "*309*12#", "1")); got != cont("Your balance is 20\n1. Statement") {
		t.Fatalf("a screen from the call: %+v", got)
	}
	if got := h.step(form("gw-a1", "*309*12#", "1*1")); got != end("Done") {
		t.Fatalf("a branch: %+v", got)
	}
	first, second := client.call(0), client.call(1)
	var body struct {
		SessionID   string            `json:"session_id"`
		PhoneNumber string            `json:"phone_number"`
		Network     string            `json:"network"`
		ServiceCode string            `json:"service_code"`
		StartedAt   time.Time         `json:"started_at"`
		SentAt      time.Time         `json:"sent_at"`
		Node        string            `json:"node"`
		Input       *string           `json:"input"`
		Inputs      map[string]string `json:"inputs"`
	}
	if err := json.Unmarshal(second.body, &body); err != nil {
		t.Fatal(err)
	}
	e := h.ended()
	if body.SessionID != e[0]["session_id"] || body.PhoneNumber != "+254700000001" || body.Network != "SAFARICOM" ||
		body.ServiceCode != "*309*12#" || !body.StartedAt.Equal(t0) || !body.SentAt.Equal(t0) || body.Node != "bal" ||
		body.Input == nil || *body.Input != "1" || body.Inputs["main"] != "1" || body.Inputs["bal"] != "1" {
		t.Fatalf("the second call's body: %s", second.body)
	}
	if !strings.Contains(string(first.body), `"input":null`) {
		t.Fatalf("the first call has no input yet: %s", first.body)
	}
	if ct := first.header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if err := signing.VerifyV1(secret, second.header.Get(adapters.HeaderUSSDTimestamp), second.header.Get(adapters.HeaderUSSDSignature),
		second.body, t0, 5*time.Minute); err != nil {
		t.Fatalf("the call isn't signed with the app's secret: %v", err)
	}

	logs := &syncLog{}
	h.svc.Log = slog.New(slog.NewTextHandler(logs, nil))
	h.step(form("gw-a2", "*309*12#", ""))
	if got := h.step(form("gw-a2", "*309*12#", "1")); got != end("Try later") {
		t.Fatalf("an undeclared branch: %+v", got)
	}
	if !strings.Contains(logs.String(), "doesn't declare") {
		t.Fatalf("an undeclared branch isn't logged: %s", logs.String())
	}
	h.step(form("gw-a3", "*309*12#", ""))
	if got := h.step(form("gw-a3", "*309*12#", "1")); got != end(long) {
		t.Fatalf("a long screen: %+v", got)
	}
	if len(h.metrics.long) != 1 || h.metrics.long[0] != "gsm7/200/182" {
		t.Fatalf("long screens counted: %v", h.metrics.long)
	}
	h.step(form("gw-a4", "*309*12#", ""))
	start := time.Now()
	if got := h.step(form("gw-a4", "*309*12#", "1")); got != end("Try later") {
		t.Fatalf("no answer: %+v", got)
	}
	if d := time.Since(start); d > deadlineCut {
		t.Fatalf("answered in %v: the api_call's deadline didn't cut its call", d)
	}

	// With no on_error, a failure is the default message (app_failed).
	bare := newClientApp(t, script("MISS"))
	h.menuOn(13, `{"start":"bal","nodes":{
	  "bal":{"kind":"api_call","url":"`+bare.URL+`","branches":{"ok":"done"}},
	  "done":{"kind":"end","text":"Done"}}}`)
	if got := h.step(form("gw-a5", "*309*13#", "")); got != end("Try again later") {
		t.Fatalf("no answer and no on_error: %+v", got)
	}
	e = h.ended()
	if last := e[len(e)-1]; last["reason"] != "app_failed" || strings.Join(asStrings(last["nodes"]), ",") != "bal" {
		t.Fatalf("event %v", last)
	}
	if e[0]["reason"] != "app_end" || strings.Join(asStrings(e[0]["nodes"]), ",") != "main,bal,done" {
		t.Fatalf("the first session's event %v", e[0])
	}
}

// TestMenu_Forward: from a forward node on, each step is the gateway's
// own request, unsigned, its text starting at the forward; the node's
// failover and the app's default message apply.
func TestMenu_Forward(t *testing.T) {
	h := newHarness(t)
	agent := newClientApp(t, script("CON Agent menu\n1. Call me", "MISS", "MISS"))
	backup := newClientApp(t, script("CON Backup here", "END Bye from backup"))
	h.menuOn(12, `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bye"},{"label":"Agent","next":"fwd"}]},
	  "bye":{"kind":"end","text":"Bye"},
	  "fwd":{"kind":"forward","url":"`+agent.URL+`","failover_url":"`+backup.URL+`"}}}`)

	h.step(form("gw-f1", "*309*12#", ""))
	if got := h.step(form("gw-f1", "*309*12#", "2")); got != cont("Agent menu\n1. Call me") {
		t.Fatalf("forwarded: %+v", got)
	}
	if got := h.step(form("gw-f1", "*309*12#", "2*5")); got != cont("Backup here") {
		t.Fatalf("the agent missed; the failover: %+v", got)
	}
	if got := h.step(form("gw-f1", "*309*12#", "2*5*7")); got != end("Bye from backup") {
		t.Fatalf("the agent missed again: %+v", got)
	}
	want := []string{"", "5", "5*7"}
	for i, text := range want {
		r := agent.call(i)
		if r.form.Get("text") != text || r.form.Get("sessionId") != "gw-f1" || r.form.Get("serviceCode") != "*309*12#" ||
			r.form.Get("phoneNumber") != "+254700000001" || r.form.Get("networkCode") != "63902" ||
			r.header.Get(adapters.HeaderUSSDSignature) != "" || r.header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Fatalf("the agent's call %d: %v %v", i, r.form, r.header)
		}
	}
	if b := backup.call(1); b.form.Get("text") != "5*7" {
		t.Fatalf("the backup's call: %v", b.form)
	}
	e := h.ended()
	if len(e) != 1 || e[0]["reason"] != "app_end" || strings.Join(asStrings(e[0]["nodes"]), ",") != "main,fwd" {
		t.Fatalf("event %v", e)
	}

	// The forward's URL and failover both missing: the default message.
	gone := newClientApp(t, script("MISS"))
	h.menuOn(13, `{"start":"fwd","nodes":{"fwd":{"kind":"forward","url":"`+gone.URL+`"}}}`)
	if got := h.step(form("gw-f3", "*309*13#", "")); got != end("Try again later") {
		t.Fatalf("a forward with no answer: %+v", got)
	}
}

// syncLog is a log the service writes to while a test reads it.
type syncLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func asStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}
