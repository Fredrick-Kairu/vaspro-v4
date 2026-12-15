//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

const simMenu = `{"start":"main","nodes":{
  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bal"},{"label":"Top up","next":"amount"}]},
  "bal":{"kind":"end","text":"Your balance is 120"},
  "amount":{"kind":"input","text":"Amount?","next":"thanks","error":"Enter 10 to 1000","validation":{"type":"number","max_len":4,"min":10,"max":1000}},
  "thanks":{"kind":"end","text":"Thank you"}}}`

// simulator is the harness's simulator, with KE's reserved numbers and
// Redis for its limits.
func (h *harness) simulator() *app.Simulator {
	h.t.Helper()
	sb, err := packs.LoadSandbox("../../../packs/sandbox.schema.json", "../../../packs/ke/sandbox.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	return &app.Simulator{Service: h.svc, Apps: h.apps, Limits: adapters.NewRedisSimLimits(h.redis), Sandbox: sb}
}

// simApp makes a menu app of env with the graph published.
func (h *harness) simApp(env, graph string) app.App {
	h.t.Helper()
	a, _, err := h.apps.Create(context.Background(), h.manager(), h.tenant, app.NewApp{Environment: env, Name: "Menu", Mode: "menu",
		DefaultMessage: "Try again later"})
	if err != nil {
		h.t.Fatal(err)
	}
	h.publish(a.ID, graph)
	return a
}

// sandboxCode puts a sandbox channel *999*<ext># on the app.
func (h *harness) sandboxCode(ext int32, appID uuid.UUID) string {
	h.t.Helper()
	c := channel(ext)
	c.ID, c.TenantID, c.AppID, c.At, c.Environment = uuid.New(), h.tenant, pgtype.UUID{Bytes: appID, Valid: true}, t0, "sandbox"
	c.Parent = pgtype.Text{String: "999", Valid: true}
	if err := h.super.WithTenantTx(context.Background(), h.tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).CreateCode(ctx, c)
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
	return "*999*" + itoa(ext) + "#"
}

func simProblem(t *testing.T, err error, code problem.Code) *problem.Problem {
	t.Helper()
	var p *problem.Problem
	if !errors.As(err, &p) || p.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	return p
}

func label(v *string) string {
	if v == nil {
		return "<nil>"
	}
	return *v
}

// TestSimulator_WalksAMenu (task 11.8): a sandbox menu app walked start
// to end through the use cases alone, its published version and then its
// draft, each answer naming the version; one sandbox event, counted,
// never held.
func TestSimulator_WalksAMenu(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	sim := h.simulator()
	a := h.simApp("sandbox", simMenu)
	code := h.sandboxCode(12, a.ID)

	first, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{Code: code})
	if err != nil {
		t.Fatal(err)
	}
	if first.Screen != "Welcome\n1. Balance\n2. Top up" || !first.Continue || label(first.Version) != "published v1" || first.Preview || first.EndedReason != nil {
		t.Fatalf("the start: %+v", first)
	}
	if got, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "2"); err != nil || got.Screen != "Amount?" {
		t.Fatalf("%+v, %v", got, err)
	}
	if got, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "5"); err != nil || got.Screen != "Enter 10 to 1000" {
		t.Fatalf("an invalid amount: %+v, %v", got, err)
	}
	last, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "500")
	if err != nil || last.Screen != "Thank you" || last.Continue || label(last.EndedReason) != "app_end" {
		t.Fatalf("the end: %+v, %v", last, err)
	}
	if again, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "1"); err != nil || again.Screen != "Thank you" {
		t.Fatalf("after the end: %+v, %v", again, err)
	}
	e := h.ended()
	if len(e) != 1 || e[0]["environment"] != "sandbox" || e[0]["simulator"] != true || e[0]["charge"] != "none" || e[0]["code"] != code || e[0]["version"] != float64(1) {
		t.Fatalf("the event: %v", e)
	}
	if h.dailySessions() != 1 || h.ledger.Holds() != 0 {
		t.Fatalf("counted %d, held %d", h.dailySessions(), h.ledger.Holds())
	}

	// The draft, opened by its app: a sandbox session with no code.
	if _, err := h.apps.SaveDraft(ctx, h.manager(), h.tenant, a.ID, []byte(`{"start":"m","nodes":{"m":{"kind":"end","text":"Hello from the draft"}}}`), false); err != nil {
		t.Fatal(err)
	}
	draft, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID, Version: "draft"})
	if err != nil || draft.Screen != "Hello from the draft" || label(draft.Version) != "draft" || draft.Continue {
		t.Fatalf("the draft: %+v, %v", draft, err)
	}
	if e := h.ended(); len(e) != 2 || e[1]["code"] != nil || e[1]["code_id"] != nil || e[1]["version"] != nil {
		t.Fatalf("the draft's event: %v", e[len(e)-1])
	}
	if pub, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID}); err != nil || label(pub.Version) != "published v1" {
		t.Fatalf("the published version by its app: %+v, %v", pub, err)
	}
}

// TestSimulator_SandboxAppsForReal: a sandbox external app receives what
// the gateway would send, and its answers come back.
func TestSimulator_SandboxAppsForReal(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	sim := h.simulator()
	client := newClientApp(t, script("CON Hi\n1. Go", "END Bye"))
	sandboxChannel := channel(13)
	sandboxChannel.Environment, sandboxChannel.Parent = "sandbox", pgtype.Text{String: "999", Valid: true}
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, environment: "sandbox"}, sandboxChannel)
	code := "*999*13#"

	first, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{Code: code, Network: "SAFARICOM", PhoneNumber: "+254700000007"})
	if err != nil || first.Screen != "Hi\n1. Go" || !first.Continue || first.Version != nil {
		t.Fatalf("%+v, %v", first, err)
	}
	last, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "1")
	if err != nil || last.Screen != "Bye" || last.Continue {
		t.Fatalf("%+v, %v", last, err)
	}
	got := client.call(0).form
	if got.Get("serviceCode") != code || got.Get("phoneNumber") != "+254700000007" || got.Get("networkCode") != "63902" ||
		got.Get("text") != "" || got.Get("sessionId") != first.SessionID.String() || client.call(1).form.Get("text") != "1" {
		t.Fatalf("what the app received: %v, then %v", got, client.call(1).form)
	}
}

// TestSimulator_PreviewOfALiveMenu: a live menu runs as a preview: its
// api_call's branches picked on the handset, its forward and a draft's
// checkout on placeholders; no URL called, no record, no hold.
func TestSimulator_PreviewOfALiveMenu(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	sim := h.simulator()
	client := newClientApp(t, script("CON never"))
	a := h.simApp("live", `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bal"},{"label":"Agent","next":"fwd"}]},
	  "bal":{"kind":"api_call","url":"`+client.URL+`","branches":{"ok":"done","low":"topup"},"on_error":"sorry"},
	  "done":{"kind":"end","text":"Balance sent"},
	  "topup":{"kind":"end","text":"Please top up"},
	  "sorry":{"kind":"end","text":"Try later"},
	  "fwd":{"kind":"forward","url":"`+client.URL+`"}}}`)

	first, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID})
	if err != nil || !first.Preview || label(first.Version) != "published v1" {
		t.Fatalf("%+v, %v", first, err)
	}
	call, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "1")
	want := []domain.PreviewChoice{{Input: "1", Branch: "low"}, {Input: "2", Branch: "ok"}, {Input: "3", Branch: "on_error"}}
	if err != nil || call.Screen != "[preview] calls "+client.URL+"\n1. low\n2. ok\n3. on_error" || !call.Continue || len(call.Choices) != 3 || call.Choices[2] != want[2] {
		t.Fatalf("the api_call: %+v, %v", call, err)
	}
	if again, _ := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "9"); again.Screen != call.Screen {
		t.Fatalf("not a choice: %+v", again)
	}
	if end, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "1"); err != nil || end.Screen != "Please top up" || end.Continue {
		t.Fatalf("the low branch: %+v, %v", end, err)
	}

	fwd, _ := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID})
	if got, err := sim.Input(ctx, h.manager(), h.tenant, fwd.SessionID, "2"); err != nil || got.Screen != "[preview] forwards to "+client.URL || got.Continue {
		t.Fatalf("the forward: %+v, %v", got, err)
	}

	if _, err := h.apps.SaveDraft(ctx, h.manager(), h.tenant, a.ID, []byte(`{"start":"pay","nodes":{
	  "pay":{"kind":"checkout","next":"done","text":"Pay"},"done":{"kind":"end","text":"Paid"}}}`), false); err != nil {
		t.Fatal(err)
	}
	if got, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID, Version: "draft"}); err != nil ||
		got.Screen != "[preview] checkout isn't available yet" || label(got.Version) != "draft" {
		t.Fatalf("a draft's checkout: %+v, %v", got, err)
	}

	if client.calls() != 0 {
		t.Fatalf("a preview called the URL %d times", client.calls())
	}
	if e := h.ended(); len(e) != 0 || h.dailySessions() != 0 || h.ledger.Holds() != 0 {
		t.Fatalf("a preview left %d events, %d counted, %d holds", len(e), h.dailySessions(), h.ledger.Holds())
	}

	t.Run("only a menu app is previewed", func(t *testing.T) {
		ext, _ := h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, channel(71))
		_, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &ext.ID})
		simProblem(t, err, problem.VAL4000)
	})
}

// TestSimulator_Limits: the day's sessions (LIM-4507, reset the next
// day in the country) and the minute's steps (RATE-4290 with
// Retry-After); Redis down refuses.
func TestSimulator_Limits(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.svc.Pack.USSD.SandboxSessionsPerDay, h.svc.Pack.USSD.SandboxStepsPerMinute = 2, 100
	sim := h.simulator()
	a := h.simApp("sandbox", simMenu)
	start := func() error {
		_, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID})
		return err
	}
	first0, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 { // inputs count against the minute, never the day
		if _, err := sim.Input(ctx, h.manager(), h.tenant, first0.SessionID, "2"); err != nil {
			t.Fatal(err)
		}
	}
	if err := start(); err != nil {
		t.Fatalf("the day's second session: %v", err)
	}
	simProblem(t, start(), problem.LIM4507)
	h.clk.Advance(24 * time.Hour)
	if err := start(); err != nil {
		t.Fatalf("the next day: %v", err)
	}

	h.svc.Pack.USSD.SandboxSessionsPerDay, h.svc.Pack.USSD.SandboxStepsPerMinute = 100, 3
	h.clk.Advance(time.Minute)
	first, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID}) // 1
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // 2, 3
		if _, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "2"); err != nil {
			t.Fatal(err)
		}
	}
	_, err = sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "500")
	if p := simProblem(t, err, problem.RATE4290); p.RetryAfter <= 0 || p.RetryAfter > time.Minute {
		t.Fatalf("retry after %s", p.RetryAfter)
	}
	h.clk.Advance(time.Minute)
	if got, err := sim.Input(ctx, h.manager(), h.tenant, first.SessionID, "500"); err != nil || got.Screen != "Thank you" {
		t.Fatalf("the next minute: %+v, %v", got, err)
	}

	t.Run("Redis down refuses", func(t *testing.T) {
		dead := cache.New(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
		t.Cleanup(func() { _ = dead.Close() })
		down := *sim
		down.Limits = adapters.NewRedisSimLimits(dead)
		if _, err := down.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID}); err == nil {
			t.Fatal("started with no limits to check")
		}
	})
}

// TestSimulator_Callers: who may simulate what.
func TestSimulator_Callers(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	sim := h.simulator()
	live := h.simApp("live", simMenu)
	sandbox := h.simApp("sandbox", simMenu)
	sandboxClient := app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "sandbox"}

	if got, err := sim.Start(ctx, sandboxClient, h.tenant, app.SimStart{AppID: &sandbox.ID}); err != nil || got.Preview {
		t.Fatalf("a sandbox client, its app: %+v, %v", got, err)
	}
	if _, err := sim.Start(ctx, sandboxClient, h.tenant, app.SimStart{AppID: &live.ID}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a sandbox client, a live app: %v", err)
	}
	_, err := sim.Start(ctx, app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "live"}, h.tenant, app.SimStart{AppID: &live.ID})
	simProblem(t, err, problem.AUTH4016)
	reader := uuid.New()
	h.accounts.AddMember(h.tenant, reader, app.PermRead)
	if _, err := sim.Start(ctx, app.Caller{User: reader}, h.tenant, app.SimStart{AppID: &sandbox.ID}); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("ussd:read only: %v", err)
	}
	if _, err := sim.Start(ctx, app.Caller{User: uuid.New()}, h.tenant, app.SimStart{AppID: &sandbox.ID}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	for name, c := range map[string]struct {
		in   app.SimStart
		code problem.Code
	}{
		"a number not reserved": {app.SimStart{AppID: &sandbox.ID, PhoneNumber: "+254711000001"}, problem.VAL4029},
		"a network not served":  {app.SimStart{AppID: &sandbox.ID, Network: "VODACOM"}, problem.VAL4000},
		"both a code and an app": {app.SimStart{AppID: &sandbox.ID, Code: "*999*12#"}, problem.VAL4000},
		"neither":                {app.SimStart{}, problem.VAL4000},
		"a version unknown":      {app.SimStart{AppID: &sandbox.ID, Version: "latest"}, problem.VAL4000},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := sim.Start(ctx, h.manager(), h.tenant, c.in)
			simProblem(t, err, c.code)
		})
	}
	t.Run("a live code isn't dialled in the simulator", func(t *testing.T) {
		live2, _ := h.menuOn(73, simMenu)
		_ = live2
		got, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{Code: "*309*73#"})
		if err != nil || got.Continue || got.Screen != h.svc.Pack.USSD.UnavailableMessage {
			t.Fatalf("%+v, %v", got, err)
		}
	})
	t.Run("another account's session isn't found", func(t *testing.T) {
		mine, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &sandbox.ID})
		if err != nil {
			t.Fatal(err)
		}
		other := uuid.New()
		h.accounts.AddMember(other, h.user, app.PermRead, app.PermManage)
		if _, err := sim.Input(ctx, h.manager(), other, mine.SessionID, "1"); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if _, err := sim.Cancel(ctx, h.manager(), other, mine.SessionID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if got, err := sim.Cancel(ctx, h.manager(), h.tenant, mine.SessionID); err != nil || label(got.EndedReason) != "user_cancel" {
			t.Fatalf("the cancel: %+v, %v", got, err)
		}
	})
}

// TestSimulator_Swept: a simulator session left waiting is ended at its
// network's timeout by the sweep, and recorded once, as the gateway's are.
func TestSimulator_Swept(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	sim := h.simulator()
	a := h.simApp("sandbox", simMenu)
	if _, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &a.ID}); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(h.svc.Pack.USSD.Networks["AIRTEL_KE"].SessionTimeout + time.Second)
	if n, err := h.svc.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}
	if e := h.ended(); len(e) != 1 || e[0]["reason"] != "timeout" || e[0]["simulator"] != true {
		t.Fatalf("%v", e)
	}
}
