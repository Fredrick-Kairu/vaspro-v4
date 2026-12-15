//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// TestClientURLs_EnvironmentScoped is the isolation contract's proof for
// clienturl.go (test/contract/isolation_test.go): a session calls only
// URLs of an app in its own environment. A code pointed at an app of the
// other environment is refused by the database, both ways, and by the
// lookup behind it; and at every call
// site (an external app, a callback app, an api_call node, a forward
// node), a session whose app isn't of its environment calls nothing, both
// ways.
func TestClientURLs_EnvironmentScoped(t *testing.T) {
	h := newHarness(t)
	pack := h.svc.Pack.USSD.UnavailableMessage
	secret := []byte("test-app-signing-secret-000000000000")

	// A code pointed at an app of the other environment: the database
	// refuses it both ways (task 11.6's foreign key on the environment).
	sandboxParent := channel(41)
	sandboxParent.Parent, sandboxParent.Environment = pgtype.Text{String: "999", Valid: true}, "sandbox"
	for name, c := range map[string]struct {
		app  appSpec
		code store.CreateCodeParams
	}{
		"a live code pointed at a sandbox app": {appSpec{mode: store.UssdAppModeExternal, url: "https://client.example.com/u", environment: "sandbox"}, channel(40)},
		"a sandbox code pointed at a live app": {appSpec{mode: store.UssdAppModeExternal, url: "https://client.example.com/u"}, sandboxParent},
	} {
		if _, _, err := h.trySeed(c.app, c.code, false); err == nil || !strings.Contains(err.Error(), "23503") {
			t.Errorf("%s: %v, want the foreign key's refusal", name, err)
		}
	}
	// Behind it, the lookup refuses such a row all the same: planted as
	// corruption would leave it, it's unavailable and calls nothing.
	t.Run("a live code's sandbox app, planted", func(t *testing.T) {
		client := newClientApp(t, script("CON never"))
		if _, _, err := h.trySeed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, environment: "sandbox"}, channel(42), true); err != nil {
			t.Fatal(err)
		}
		if got := h.step(form("gw-e1", "*309*42#", "")); got != end(pack) || client.calls() != 0 {
			t.Fatalf("%+v, %d calls", got, client.calls())
		}
	})

	// Each call site: a session started properly, then its environment or
	// its app's made to disagree, as a corrupt or tampered session would.
	mismatches := map[string]func(ls *adapters.LiveSession){
		"a live session, a sandbox app": func(ls *adapters.LiveSession) { ls.App.Environment = "sandbox" },
		"a sandbox session, a live app": func(ls *adapters.LiveSession) { ls.Environment = "sandbox" },
	}
	type site struct {
		name  string
		start func(ext int32, client *clientApp) // seeds the app on *309*<ext>#
		first int                                // the client's calls by the first answer
	}
	sites := []site{
		{"an external app", func(ext int32, c *clientApp) {
			h.seed(appSpec{mode: store.UssdAppModeExternal, url: c.URL}, channel(ext))
		}, 1},
		{"a callback app", func(ext int32, c *clientApp) {
			h.seed(appSpec{mode: store.UssdAppModeCallback, url: c.URL, secret: secret}, channel(ext))
		}, 1},
		{"an api_call node", func(ext int32, c *clientApp) {
			h.menuOn(ext, `{"start":"main","nodes":{
			  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bal"}]},
			  "bal":{"kind":"api_call","url":"`+c.URL+`","branches":{"ok":"done"}},
			  "done":{"kind":"end","text":"Done"}}}`)
		}, 0},
		{"a forward node", func(ext int32, c *clientApp) {
			h.menuOn(ext, `{"start":"main","nodes":{
			  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Agent","next":"fwd"}]},
			  "fwd":{"kind":"forward","url":"`+c.URL+`"}}}`)
		}, 0},
	}
	ext := int32(50)
	for _, s := range sites {
		for name, mismatch := range mismatches {
			ext++
			code, session := "*309*"+itoa(ext)+"#", "gw-site-"+itoa(ext)
			t.Run(s.name+": "+name, func(t *testing.T) {
				client := newClientApp(t, script("CON Menu\n1. Next", "CON again", "CON again"))
				s.start(ext, client)
				if got := h.step(form(session, code, "")); !got.Answer.Continue || client.calls() != s.first {
					t.Fatalf("the start: %+v, %d calls", got, client.calls())
				}
				ls, err := h.sessions.Get(context.Background(), "vaspro", session)
				if err != nil {
					t.Fatal(err)
				}
				mismatch(&ls)
				if err := h.sessions.Save(context.Background(), ls, h.svc.Grace, h.clk.Now()); err != nil {
					t.Fatal(err)
				}
				if got := h.step(form(session, code, "1")); got.Answer.Continue || client.calls() != s.first {
					t.Fatalf("after the mismatch: %+v, %d calls (want %d)", got, client.calls(), s.first)
				}
			})
		}
	}
	if !strings.Contains(pack, "not available") {
		t.Fatalf("the pack's message: %q", pack)
	}
}

func itoa(n int32) string {
	const digits = "0123456789"
	if n < 10 {
		return digits[n : n+1]
	}
	return itoa(n/10) + digits[n%10:n%10+1]
}

// TestClientURLs_EnvironmentScoped_Simulator is the simulator's entry
// (task 11.8): its sessions are sandbox ones and call only a sandbox
// app's URLs. A live menu is a preview, calling nothing at its api_call
// and forward nodes; a live external or callback app isn't run; a
// sandbox client can't open a live app; a sandbox code planted on a
// live app, as corruption would leave it, is unavailable.
func TestClientURLs_EnvironmentScoped_Simulator(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	sim := h.simulator()
	client := newClientApp(t, script("CON never", "CON never"))
	secret := []byte("test-app-signing-secret-000000000000")

	menu := h.simApp("live", `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Call","next":"bal"},{"label":"Agent","next":"fwd"}]},
	  "bal":{"kind":"api_call","url":"`+client.URL+`","branches":{"ok":"done"},"on_error":"done"},
	  "done":{"kind":"end","text":"Done"},
	  "fwd":{"kind":"forward","url":"`+client.URL+`"}}}`)
	for _, pick := range []string{"1", "2"} {
		s, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &menu.ID})
		if err != nil || !s.Preview {
			t.Fatalf("%+v, %v", s, err)
		}
		if _, err := sim.Input(ctx, h.manager(), h.tenant, s.SessionID, pick); err != nil {
			t.Fatal(err)
		}
		if _, err := sim.Input(ctx, h.manager(), h.tenant, s.SessionID, "1"); err != nil {
			t.Fatal(err)
		}
	}
	for i, spec := range []appSpec{
		{mode: store.UssdAppModeExternal, url: client.URL},
		{mode: store.UssdAppModeCallback, url: client.URL, secret: secret},
	} {
		ap, _ := h.seed(spec, channel(int32(81+i)))
		if _, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{AppID: &ap.ID}); err == nil {
			t.Fatalf("a live %s app ran in the simulator", spec.mode)
		}
	}
	sandboxClient := app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "sandbox"}
	if _, err := sim.Start(ctx, sandboxClient, h.tenant, app.SimStart{AppID: &menu.ID}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a sandbox client, a live app: %v", err)
	}

	planted := channel(90)
	planted.Environment, planted.Parent = "sandbox", pgtype.Text{String: "999", Valid: true}
	if _, _, err := h.trySeed(appSpec{mode: store.UssdAppModeExternal, url: client.URL}, planted, true); err != nil {
		t.Fatal(err)
	}
	if s, err := sim.Start(ctx, h.manager(), h.tenant, app.SimStart{Code: "*999*90#"}); err != nil || s.Continue || s.Screen != h.svc.Pack.USSD.UnavailableMessage {
		t.Fatalf("a sandbox code on a live app: %+v, %v", s, err)
	}
	if client.calls() != 0 {
		t.Fatalf("the simulator called a live app's URL %d times", client.calls())
	}
}
