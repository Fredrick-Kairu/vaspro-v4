//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

func wantProblem(t *testing.T, err error, code problem.Code, detail string) {
	t.Helper()
	var p *problem.Problem
	if !errors.As(err, &p) || p.Code != code || !strings.Contains(p.Detail, detail) {
		t.Fatalf("%v, want %s containing %q", err, code, detail)
	}
}

func ptr(s string) *string { return &s }

// menuGraph is a small valid menu: a choice, then an end.
const menuGraph = `{"start":"main","nodes":{
  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Balance","next":"bye"}]},
  "bye":{"kind":"end","text":"Your balance is 20"}}}`

func (h *harness) menuApp(name string) app.App {
	h.t.Helper()
	a, _, err := h.apps.Create(context.Background(), h.manager(), h.tenant, app.NewApp{Environment: "live", Name: name,
		Mode: "menu", DefaultMessage: "Try again later"})
	if err != nil {
		h.t.Fatalf("creating a menu app: %v", err)
	}
	return a
}

// TestApps_Create: each mode, its secret shown once (menu, callback), and
// the refusals.
func TestApps_Create(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, c := range []struct {
		mode       string
		url        string
		wantSecret bool
	}{
		{"menu", "", true},
		{"callback", "https://client.example.com/ussd", true},
		{"external", "https://client.example.com/ussd", false},
	} {
		a, secret, err := h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "live", Name: "App " + c.mode,
			Mode: c.mode, URL: c.url, DefaultMessage: "Try again later", UnavailableMessage: "Closed"})
		if err != nil {
			t.Fatalf("%s: %v", c.mode, err)
		}
		if a.Mode != c.mode || a.TenantID != h.tenant || a.Environment != "live" || a.URL != c.url || a.UnavailableMessage != "Closed" ||
			a.CurrentVersion != 0 || !a.CreatedAt.Equal(t0) {
			t.Errorf("%s: %+v", c.mode, a)
		}
		if (len(secret) == 32) != c.wantSecret || (!c.wantSecret && secret != nil) {
			t.Errorf("%s: a secret of %d bytes", c.mode, len(secret))
		}
		got, err := h.apps.Get(ctx, h.manager(), h.tenant, a.ID)
		if err != nil || got != a {
			t.Errorf("%s: read back %+v, %v", c.mode, got, err)
		}
		if c.wantSecret { // sealed at rest, and it's the secret shown
			var sealed []byte
			if err := h.super.QueryRow(ctx, `SELECT signing_secret_sealed FROM ussd.apps WHERE id = $1`, a.ID).Scan(&sealed); err != nil {
				t.Fatal(err)
			}
			opened, err := h.env.Open(ctx, app.SecretKeyID, sealed)
			if err != nil || string(opened) != string(secret) || strings.Contains(string(sealed), string(secret)) {
				t.Errorf("%s: the sealed secret doesn't open to the one shown", c.mode)
			}
		}
	}

	strict := *h.apps
	strict.AllowInsecureURLs = false
	long := strings.Repeat("a", 183)
	for _, bad := range []struct {
		name, detail string
		a            app.NewApp
		apps         *app.Apps
	}{
		{"no name", "name", app.NewApp{Environment: "live", Mode: "menu", DefaultMessage: "x"}, h.apps},
		{"a name over 100", "name", app.NewApp{Environment: "live", Name: strings.Repeat("n", 101), Mode: "menu", DefaultMessage: "x"}, h.apps},
		{"an unknown mode", "mode", app.NewApp{Environment: "live", Name: "a", Mode: "ivr", DefaultMessage: "x"}, h.apps},
		{"an unknown environment", "environment", app.NewApp{Environment: "staging", Name: "a", Mode: "menu", DefaultMessage: "x"}, h.apps},
		{"a menu app with a URL", "url", app.NewApp{Environment: "live", Name: "a", Mode: "menu", URL: "https://client.example.com/x", DefaultMessage: "x"}, h.apps},
		{"a menu app with a failover", "failover", app.NewApp{Environment: "live", Name: "a", Mode: "menu", FailoverURL: "https://client.example.com/x", DefaultMessage: "x"}, h.apps},
		{"an external app with no URL", "url", app.NewApp{Environment: "live", Name: "a", Mode: "external", DefaultMessage: "x"}, h.apps},
		{"a private URL", "public", app.NewApp{Environment: "live", Name: "a", Mode: "external", URL: "https://10.0.0.1/x", DefaultMessage: "x"}, &strict},
		{"plain http", "https", app.NewApp{Environment: "live", Name: "a", Mode: "callback", URL: "http://client.example.com/x", DefaultMessage: "x"}, &strict},
		{"a private failover", "public", app.NewApp{Environment: "live", Name: "a", Mode: "external", URL: "https://client.example.com/x", FailoverURL: "https://169.254.169.254/x", DefaultMessage: "x"}, &strict},
		{"no default message", "default_message", app.NewApp{Environment: "live", Name: "a", Mode: "menu"}, h.apps},
		{"a default message over a screen", "default_message", app.NewApp{Environment: "live", Name: "a", Mode: "menu", DefaultMessage: long}, h.apps},
		{"an unavailable message over a screen", "unavailable_message", app.NewApp{Environment: "live", Name: "a", Mode: "menu", DefaultMessage: "x", UnavailableMessage: long}, h.apps},
	} {
		t.Run(bad.name, func(t *testing.T) {
			_, _, err := bad.apps.Create(ctx, h.manager(), h.tenant, bad.a)
			wantProblem(t, err, problem.VAL4000, bad.detail)
		})
	}
}

// TestApps_Access: who may read and manage which apps.
func TestApps_Access(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	live := h.menuApp("Live")
	sandbox, _, err := h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "sandbox", Name: "Sandbox", Mode: "menu", DefaultMessage: "x"})
	if err != nil {
		t.Fatal(err)
	}
	reader, stranger := uuid.New(), uuid.New()
	h.accounts.AddMember(h.tenant, reader, app.PermRead)
	asUser := func(u uuid.UUID) app.Caller { return app.Caller{User: u, Session: uuid.New()} }
	client := func(tenant uuid.UUID, env string) app.Caller {
		return app.Caller{Client: uuid.New(), ClientTenant: tenant, Environment: env}
	}

	if _, err := h.apps.Get(ctx, asUser(reader), h.tenant, live.ID); err != nil {
		t.Errorf("a reader reads: %v", err)
	}
	if _, err := h.apps.Update(ctx, asUser(reader), h.tenant, live.ID, app.AppChanges{Name: ptr("x")}); !errors.Is(err, app.ErrPermissionDenied) {
		t.Errorf("a reader changes: %v", err)
	}
	if _, err := h.apps.SaveDraft(ctx, asUser(reader), h.tenant, live.ID, []byte(menuGraph), false); !errors.Is(err, app.ErrPermissionDenied) {
		t.Errorf("a reader drafts: %v", err)
	}
	if _, _, err := h.apps.Create(ctx, asUser(reader), h.tenant, app.NewApp{Environment: "live", Name: "a", Mode: "menu", DefaultMessage: "x"}); !errors.Is(err, app.ErrPermissionDenied) {
		t.Errorf("a reader creates: %v", err)
	}
	if _, err := h.apps.Get(ctx, asUser(stranger), h.tenant, live.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a stranger reads: %v", err)
	}
	if _, err := h.apps.Get(ctx, h.manager(), uuid.New(), live.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another account's path: %v", err)
	}
	if _, err := h.apps.Get(ctx, h.manager(), h.tenant, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("no such app: %v", err)
	}

	// Another account's app, through its own path, isn't found from ours.
	other := uuid.New()
	h.accounts.AddMember(other, h.user, app.PermRead, app.PermManage)
	theirs, _, err := h.apps.Create(ctx, h.manager(), other, app.NewApp{Environment: "live", Name: "Theirs", Mode: "menu", DefaultMessage: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.apps.Get(ctx, h.manager(), h.tenant, theirs.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another account's app through ours: %v", err)
	}

	// An API client sees its own environment's apps only.
	liveClient := client(h.tenant, "live")
	if _, err := h.apps.Get(ctx, liveClient, h.tenant, live.ID); err != nil {
		t.Errorf("a live client reads a live app: %v", err)
	}
	if _, err := h.apps.Get(ctx, liveClient, h.tenant, sandbox.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a live client reads a sandbox app: %v", err)
	}
	if _, err := h.apps.Get(ctx, client(other, "live"), h.tenant, live.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another account's client: %v", err)
	}
	list, err := h.apps.List(ctx, client(h.tenant, "sandbox"), h.tenant, "")
	if err != nil || len(list) != 1 || list[0].ID != sandbox.ID {
		t.Errorf("a sandbox client's list: %+v, %v", list, err)
	}
	if _, err := h.apps.List(ctx, client(h.tenant, "sandbox"), h.tenant, "live"); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a sandbox client asking for live: %v", err)
	}
	made, _, err := h.apps.Create(ctx, client(h.tenant, "sandbox"), h.tenant, app.NewApp{Name: "By a client", Mode: "menu", DefaultMessage: "x"})
	if err != nil || made.Environment != "sandbox" {
		t.Errorf("a client's app is in its environment: %+v, %v", made, err)
	}
	if _, _, err := h.apps.Create(ctx, client(h.tenant, "sandbox"), h.tenant, app.NewApp{Environment: "live", Name: "a", Mode: "menu", DefaultMessage: "x"}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a sandbox client making a live app: %v", err)
	}
	// A client whose token names no environment we know works nowhere.
	if _, _, err := h.apps.Create(ctx, client(h.tenant, "staging"), h.tenant, app.NewApp{Name: "a", Mode: "menu", DefaultMessage: "x"}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a client of an unknown environment creating: %v", err)
	}

	// A dashboard user lists one environment at a time.
	list, err = h.apps.List(ctx, h.manager(), h.tenant, "live")
	if err != nil || len(list) != 1 || list[0].ID != live.ID {
		t.Errorf("the live list: %+v, %v", list, err)
	}
	if _, err := h.apps.List(ctx, h.manager(), h.tenant, ""); err == nil {
		t.Error("a user's list without an environment")
	}

	h.accounts.FailWith(errors.New("accounts down"))
	if _, err := h.apps.Get(ctx, h.manager(), h.tenant, live.ID); err == nil || errors.Is(err, app.ErrNotFound) {
		t.Errorf("accounts down fails closed as v4's error: %v", err)
	}
}

// TestApps_UpdateAndRotate: settings change, the mode never does; a
// rotated secret replaces the old.
func TestApps_UpdateAndRotate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	cb, first, err := h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "live", Name: "Callback", Mode: "callback",
		URL: "https://client.example.com/ussd", FailoverURL: "https://client.example.com/backup", DefaultMessage: "x", UnavailableMessage: "Closed"})
	if err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(time.Minute)
	got, err := h.apps.Update(ctx, h.manager(), h.tenant, cb.ID, app.AppChanges{Name: ptr("Renamed"), FailoverURL: ptr(""),
		UnavailableMessage: ptr(""), DefaultMessage: ptr("Sorry")})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Renamed" || got.FailoverURL != "" || got.UnavailableMessage != "" || got.DefaultMessage != "Sorry" ||
		got.URL != cb.URL || got.Mode != "callback" || !got.UpdatedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("updated: %+v", got)
	}
	for name, ch := range map[string]app.AppChanges{
		"clearing a callback's URL": {URL: ptr("")},
		"a failover on a menu app":  {FailoverURL: ptr("https://client.example.com/x")},
		"an empty name":             {Name: ptr("")},
		"an empty default message":  {DefaultMessage: ptr("")},
	} {
		target := cb.ID
		if strings.Contains(name, "menu") {
			target = h.menuApp("Menu").ID
		}
		if _, err := h.apps.Update(ctx, h.manager(), h.tenant, target, ch); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	second, err := h.apps.RotateSecret(ctx, h.manager(), h.tenant, cb.ID)
	if err != nil || len(second) != 32 || string(second) == string(first) {
		t.Fatalf("rotated: %d bytes, %v", len(second), err)
	}
	var sealed []byte
	if err := h.super.QueryRow(ctx, `SELECT signing_secret_sealed FROM ussd.apps WHERE id = $1`, cb.ID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if opened, err := h.env.Open(ctx, app.SecretKeyID, sealed); err != nil || string(opened) != string(second) {
		t.Fatal("the stored secret isn't the new one")
	}
	ext, _, err := h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "live", Name: "External", Mode: "external",
		URL: "https://client.example.com/ussd", DefaultMessage: "x"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.apps.RotateSecret(ctx, h.manager(), h.tenant, ext.ID)
	wantProblem(t, err, problem.VAL4000, "external")
}

// TestVersions_DraftPublishRollback: a draft is saved (checked), published
// (checked again, frozen, current), and rolled back to the published
// version before.
func TestVersions_DraftPublishRollback(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	m := h.menuApp("Menu")
	mgr := h.manager()

	_, err := h.apps.Publish(ctx, mgr, h.tenant, m.ID)
	wantProblem(t, err, problem.VAL4037, "draft")
	_, err = h.apps.Rollback(ctx, mgr, h.tenant, m.ID)
	wantProblem(t, err, problem.VAL4037, "earlier")

	_, err = h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(`{"start":"main","nodes":{"main":{"kind":"menu","text":"Hi","options":[{"label":"x","next":"gone"}]}}}`), false)
	wantProblem(t, err, problem.VAL4000, `"gone" isn't a node`)
	_, err = h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(`{"start":"main","nodes":{},"colour":1}`), false)
	wantProblem(t, err, problem.VAL4000, "readable")
	_, err = h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, nil, true)
	wantProblem(t, err, problem.VAL4037, "current")
	_, err = h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, nil, false)
	wantProblem(t, err, problem.VAL4000, "the nodes or from_current")

	d, err := h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(`{"start":"bye","nodes":{"bye":{"kind":"end","text":"Draft one"}}}`), false)
	if err != nil || d.Number != 1 || d.Status != "draft" || d.Current {
		t.Fatalf("the first draft: %+v, %v", d, err)
	}
	d, err = h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(menuGraph), false)
	if err != nil || d.Number != 1 {
		t.Fatalf("the draft saved again is still version 1: %+v, %v", d, err)
	}
	v1, err := h.apps.Publish(ctx, mgr, h.tenant, m.ID)
	if err != nil || v1.Number != 1 || v1.Status != "published" || !v1.Current || v1.PublishedAt == nil {
		t.Fatalf("published: %+v, %v", v1, err)
	}
	if a, _ := h.apps.Get(ctx, mgr, h.tenant, m.ID); a.CurrentVersion != 1 {
		t.Fatalf("current is %d, want 1", a.CurrentVersion)
	}
	_, err = h.apps.Publish(ctx, mgr, h.tenant, m.ID)
	wantProblem(t, err, problem.VAL4037, "draft")
	_, err = h.apps.Rollback(ctx, mgr, h.tenant, m.ID)
	wantProblem(t, err, problem.VAL4037, "earlier")

	// A new draft from the current version, then one using a checkout,
	// which publish refuses; the draft stays a draft.
	d2, err := h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, nil, true)
	if err != nil || d2.Number != 2 || !jsonEqual(d2.Nodes, v1.Nodes) {
		t.Fatalf("a draft from current: %+v, %v", d2, err)
	}
	_, err = h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(menuGraph), true)
	wantProblem(t, err, problem.VAL4000, "from_current")
	checkout := `{"start":"main","nodes":{
	  "main":{"kind":"menu","text":"Welcome","options":[{"label":"Pay","next":"pay"}]},
	  "pay":{"kind":"checkout","next":"bye"},"bye":{"kind":"end","text":"Paid"}}}`
	if _, err := h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(checkout), false); err != nil {
		t.Fatalf("a checkout is saved: %v", err)
	}
	_, err = h.apps.Publish(ctx, mgr, h.tenant, m.ID)
	wantProblem(t, err, problem.VAL4037, "not available yet")
	if v, err := h.apps.Version(ctx, mgr, h.tenant, m.ID, 2); err != nil || v.Status != "draft" {
		t.Fatalf("after a refused publish: %+v, %v", v, err)
	}

	second := `{"start":"bye","nodes":{"bye":{"kind":"end","text":"Version two"}}}`
	if _, err := h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(second), false); err != nil {
		t.Fatal(err)
	}
	if v2, err := h.apps.Publish(ctx, mgr, h.tenant, m.ID); err != nil || v2.Number != 2 || !v2.Current {
		t.Fatalf("version 2: %+v, %v", v2, err)
	}
	if _, err := h.apps.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(second), false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.apps.Publish(ctx, mgr, h.tenant, m.ID); err != nil { // version 3
		t.Fatal(err)
	}

	a, err := h.apps.Rollback(ctx, mgr, h.tenant, m.ID)
	if err != nil || a.CurrentVersion != 2 {
		t.Fatalf("rolled back to %d, %v; want 2", a.CurrentVersion, err)
	}
	if a, err = h.apps.Rollback(ctx, mgr, h.tenant, m.ID); err != nil || a.CurrentVersion != 1 {
		t.Fatalf("rolled back again to %d, %v; want 1", a.CurrentVersion, err)
	}
	_, err = h.apps.Rollback(ctx, mgr, h.tenant, m.ID)
	wantProblem(t, err, problem.VAL4037, "earlier")

	vs, err := h.apps.Versions(ctx, mgr, h.tenant, m.ID)
	if err != nil || len(vs) != 3 || vs[0].Number != 3 || vs[2].Number != 1 || !vs[2].Current || vs[0].Current {
		t.Fatalf("versions: %+v, %v", vs, err)
	}
	if _, err := h.apps.Version(ctx, mgr, h.tenant, m.ID, 9); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("version 9: %v", err)
	}

	// Only a menu app has versions.
	ext, _, err := h.apps.Create(ctx, mgr, h.tenant, app.NewApp{Environment: "live", Name: "External", Mode: "external",
		URL: "https://client.example.com/ussd", DefaultMessage: "x"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.apps.SaveDraft(ctx, mgr, h.tenant, ext.ID, []byte(menuGraph), false)
	wantProblem(t, err, problem.VAL4037, "menu")

	// A URL the egress guard refuses is refused at save.
	strict := *h.apps
	strict.AllowInsecureURLs = false
	_, err = strict.SaveDraft(ctx, mgr, h.tenant, m.ID, []byte(`{"start":"f","nodes":{"f":{"kind":"forward","url":"https://127.0.0.1/ussd"}}}`), false)
	wantProblem(t, err, problem.VAL4000, "public")
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}
