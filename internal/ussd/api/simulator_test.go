package api_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

var simUUID = uuid.MustParse("0193b1d2-4e5f-7a60-8b71-c2d3e4f5ab01")

type fakeSim struct {
	call   string
	tenant uuid.UUID
	id     uuid.UUID
	start  app.SimStart
	text   string
	err    error
}

func (f *fakeSim) screen() app.SimScreen {
	v := "published v2"
	return app.SimScreen{SessionID: simUUID, Screen: "[preview] calls https://client.example.com/b\n1. ok", Continue: true, Version: &v, Preview: true,
		Choices: []domain.PreviewChoice{{Input: "1", Branch: "ok"}}}
}

func (f *fakeSim) Start(_ context.Context, _ app.Caller, t uuid.UUID, in app.SimStart) (app.SimScreen, error) {
	f.call, f.tenant, f.start = "start", t, in
	return f.screen(), f.err
}

func (f *fakeSim) Input(_ context.Context, _ app.Caller, t, id uuid.UUID, text string) (app.SimScreen, error) {
	f.call, f.tenant, f.id, f.text = "input", t, id, text
	return f.screen(), f.err
}

func (f *fakeSim) Cancel(_ context.Context, _ app.Caller, t, id uuid.UUID) (app.SimScreen, error) {
	f.call, f.tenant, f.id = "cancel", t, id
	s := f.screen()
	r := "user_cancel"
	s.Continue, s.EndedReason, s.Choices = false, &r, nil
	return s, f.err
}

func simRouter(f *fakeSim) http.Handler {
	return api.Routes(api.Server{GatewayHandler: &api.GatewayHandler{}, AppsHandler: &api.AppsHandler{Apps: &fakeApps{}, Simulator: f}}, slog.Default(), newMemIdem())
}

const sims = "/v1/ussd/tenants/0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001/simulator/sessions"

// TestSimulatorAPI (task 11.8): each operation reaches its use case with
// what it was sent and answers the handset's screen; its IDs are usim_;
// a limit's Retry-After reaches the caller.
func TestSimulatorAPI(t *testing.T) {
	screen := map[string]any{"session_id": "usim_" + simUUID.String(), "screen": "[preview] calls https://client.example.com/b\n1. ok",
		"continue": true, "version": "published v2", "preview": true, "choices": []any{map[string]any{"input": "1", "branch": "ok"}}}

	f := &fakeSim{}
	w, out := send(simRouter(f), call{http.MethodPost, sims, `{"app_id":"uap_0193b1d2-4e5f-7a60-8b71-c2d3e4f5a801","version":"draft","network":"SAFARICOM"}`, asUser()})
	if w.Code != http.StatusCreated || f.call != "start" || f.tenant != tenant || f.start.AppID == nil || *f.start.AppID != appUUID ||
		f.start.Version != "draft" || f.start.Network != "SAFARICOM" || f.start.Code != "" || !sameJSON(out, screen) {
		t.Fatalf("start: %d %v; %+v", w.Code, out, f.start)
	}
	f = &fakeSim{}
	if w, _ := send(simRouter(f), call{http.MethodPost, sims, `{"code":"*999*12#","phone_number":"+254700000002"}`, asUser()}); w.Code != http.StatusCreated ||
		f.start.Code != "*999*12#" || f.start.PhoneNumber != "+254700000002" || f.start.AppID != nil {
		t.Fatalf("start by code: %d; %+v", w.Code, f.start)
	}
	f = &fakeSim{}
	w, out = send(simRouter(f), call{http.MethodPost, sims + "/usim_" + simUUID.String() + "/input", `{"text":"1"}`, asUser()})
	if w.Code != http.StatusOK || f.call != "input" || f.id != simUUID || f.text != "1" || !sameJSON(out, screen) {
		t.Fatalf("input: %d %v", w.Code, out)
	}
	f = &fakeSim{}
	w, out = send(simRouter(f), call{http.MethodPost, sims + "/usim_" + simUUID.String() + "/cancel", "", asUser()})
	if w.Code != http.StatusOK || f.call != "cancel" || out["ended_reason"] != "user_cancel" || out["choices"] != nil {
		t.Fatalf("cancel: %d %v", w.Code, out)
	}

	p := problem.New(problem.RATE4290, "slow down")
	p.RetryAfter = 30 * time.Second
	f = &fakeSim{err: p}
	if w, _ := send(simRouter(f), call{http.MethodPost, sims + "/usim_" + simUUID.String() + "/input", `{"text":"1"}`, asUser()}); w.Code != http.StatusTooManyRequests ||
		w.Header().Get("Retry-After") != "30" {
		t.Fatalf("a limit: %d %q", w.Code, w.Header().Get("Retry-After"))
	}
	for name, c := range map[string]call{
		"an app ID that isn't an app's": {http.MethodPost, sims, `{"app_id":"ucd_` + simUUID.String() + `"}`, asUser()},
		"a session ID without its prefix": {http.MethodPost, sims + "/" + simUUID.String() + "/input", `{"text":"1"}`, asUser()},
		"no text":                         {http.MethodPost, sims + "/usim_" + simUUID.String() + "/input", `{}`, asUser()},
		"an unknown field":                {http.MethodPost, sims, `{"code":"*999*12#","colour":"red"}`, asUser()},
	} {
		f := &fakeSim{}
		if w, _ := send(simRouter(f), c); w.Code < 400 || f.call != "" {
			t.Errorf("%s: %d, reached %q", name, w.Code, f.call)
		}
	}
}
