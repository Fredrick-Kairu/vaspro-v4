package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

var (
	codeUUID   = uuid.MustParse("0193b1d2-4e5f-7a60-8b71-c2d3e4f5a901")
	sampleCode = app.Code{ID: codeUUID, TenantID: tenant, Environment: "sandbox", Kind: domain.KindSharedChannel,
		Status: domain.CodeActive, Parent: "999", From: 12, To: 12, Dialled: "*999*12#", Source: "self_service", AllocatedAt: at}
)

func (f *fakeApps) Claim(_ context.Context, c app.Caller, t uuid.UUID, n app.NewCode) (app.Code, error) {
	f.newCode = n
	return sampleCode, f.rec("claim", c, t, uuid.Nil)
}
func (f *fakeApps) Codes(_ context.Context, c app.Caller, t uuid.UUID, env string) ([]app.Code, error) {
	f.env = env
	return []app.Code{sampleCode}, f.rec("codes", c, t, uuid.Nil)
}
func (f *fakeApps) Code(_ context.Context, c app.Caller, t, id uuid.UUID) (app.Code, error) {
	return sampleCode, f.rec("code", c, t, id)
}
func (f *fakeApps) FreeCodes(_ context.Context, c app.Caller, t uuid.UUID, env, parent string, kind domain.Kind, after, limit int) ([]domain.Span, error) {
	f.env, f.parent, f.kind, f.after, f.limit = env, parent, kind, after, limit
	out := []domain.Span{{From: after + 1, To: after + 1}, {From: after + 2, To: after + 2}}
	return out[:min(limit, len(out))], f.rec("free", c, t, uuid.Nil)
}
func (f *fakeApps) AttachApp(_ context.Context, c app.Caller, t, id uuid.UUID, appID *uuid.UUID) (app.Code, error) {
	f.appID = appID
	return sampleCode, f.rec("attach", c, t, id)
}
func (f *fakeApps) Release(_ context.Context, c app.Caller, t, id uuid.UUID) (app.Code, error) {
	return sampleCode, f.rec("release", c, t, id)
}

const codes = "/v1/ussd/tenants/0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001/codes"
const oneCode = codes + "/ucd_0193b1d2-4e5f-7a60-8b71-c2d3e4f5a901"

// TestCodesAPI_Routes: each codes operation reaches its use case with
// what it was sent, and answers the code's shape (task 11.6).
func TestCodesAPI_Routes(t *testing.T) {
	codeJSON := map[string]any{"id": "ucd_" + codeUUID.String(), "environment": "sandbox", "kind": "ussd_shared_channel",
		"status": "active", "code": "*999*12#", "parent": "999", "extension_from": float64(12), "extension_to": float64(12),
		"network": nil, "app_id": nil, "reason": nil, "allocated_at": "2026-12-14T08:00:00Z", "released_at": nil}
	for _, c := range []struct {
		name, method, path, body, call string
		status                         int
		check                          func(t *testing.T, f *fakeApps, out map[string]any)
	}{
		{"claim", http.MethodPost, codes, `{"kind":"ussd_extension_range","parent":"999","extension":20,"environment":"sandbox"}`, "claim", 201,
			func(t *testing.T, f *fakeApps, out map[string]any) {
				if f.newCode != (app.NewCode{Environment: "sandbox", Kind: domain.KindExtensionRange, Parent: "999", Extension: 20}) || !sameJSON(out, codeJSON) {
					t.Errorf("new code %+v, answer %v", f.newCode, out)
				}
			}},
		{"list", http.MethodGet, codes + "?environment=live", "", "codes", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
			if f.env != "live" || !sameJSON(out["codes"], []any{codeJSON}) {
				t.Errorf("env %q, answer %v", f.env, out)
			}
		}},
		{"get", http.MethodGet, oneCode, "", "code", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
			if f.id != codeUUID || !sameJSON(out, codeJSON) {
				t.Errorf("id %v, answer %v", f.id, out)
			}
		}},
		{"attach", http.MethodPut, oneCode + "/app", `{"app_id":"uap_0193b1d2-4e5f-7a60-8b71-c2d3e4f5a801"}`, "attach", 200,
			func(t *testing.T, f *fakeApps, _ map[string]any) {
				if f.appID == nil || *f.appID != appUUID {
					t.Errorf("app %v", f.appID)
				}
			}},
		{"detach", http.MethodPut, oneCode + "/app", `{"app_id":null}`, "attach", 200, func(t *testing.T, f *fakeApps, _ map[string]any) {
			if f.appID != nil {
				t.Errorf("app %v", f.appID)
			}
		}},
		{"release", http.MethodPost, oneCode + "/release", "", "release", 200, nil},
		{"the pool, a full page", http.MethodGet, "/v1/ussd/tenants/0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001/shared-codes/999/free?kind=ussd_shared_channel&after=12&limit=2",
			"", "free", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
				want := map[string]any{"free": []any{
					map[string]any{"code": "*999*13#", "extension_from": float64(13), "extension_to": float64(13)},
					map[string]any{"code": "*999*14#", "extension_from": float64(14), "extension_to": float64(14)}}, "next_after": float64(14)}
				if f.parent != "999" || f.kind != domain.KindSharedChannel || f.after != 12 || f.limit != 2 || !sameJSON(out, want) {
					t.Errorf("asked %q %s after %d limit %d; answer %v", f.parent, f.kind, f.after, f.limit, out)
				}
			}},
		{"the pool, the last page", http.MethodGet, "/v1/ussd/tenants/0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001/shared-codes/999/free?kind=ussd_shared_channel",
			"", "free", 200, func(t *testing.T, f *fakeApps, out map[string]any) {
				if f.after != 0 || f.limit != 100 || out["next_after"] != nil {
					t.Errorf("after %d limit %d; answer %v", f.after, f.limit, out)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeApps{}
			w, out := send(appsRouter(f), call{c.method, c.path, c.body, asUser()})
			if w.Code != c.status || f.call != c.call || f.tenant != tenant || f.caller.User != user {
				t.Fatalf("%d %s; call %q tenant %v caller %+v", w.Code, w.Body, f.call, f.tenant, f.caller)
			}
			if c.check != nil {
				c.check(t, f, out)
			}
		})
	}
	for name, c := range map[string]call{
		"a code ID without its prefix":  {http.MethodGet, codes + "/" + codeUUID.String(), "", asUser()},
		"an app's ID for a code":        {http.MethodGet, codes + "/uap_" + codeUUID.String(), "", asUser()},
		"a release with no key":         {http.MethodPost, oneCode + "/release", "", map[string]string{"X-Vaspro-User-Id": user.String()}},
		"an app ID that isn't an app's": {http.MethodPut, oneCode + "/app", `{"app_id":"ucd_` + codeUUID.String() + `"}`, asUser()},
	} {
		f := &fakeApps{}
		if w, _ := send(appsRouter(f), c); w.Code < 400 || f.call != "" {
			t.Errorf("%s: %d, reached %q", name, w.Code, f.call)
		}
	}
}

func (f *fakeApps) Status(_ context.Context, c app.Caller, t uuid.UUID) (app.Status, error) {
	level := decimal.RequireFromString("30")
	return app.Status{Alert: "low_balance", TokensAvailable: decimal.RequireFromString("12.5"), Level: &level,
		DailyAverage: decimal.RequireFromString("10"), LowBalanceDays: 3}, f.rec("status", c, t, uuid.Nil)
}

// TestStatusAPI (task 11.7): the USSD setup's status, as the spec shows
// it; with no level, the field is left out.
func TestStatusAPI(t *testing.T) {
	f := &fakeApps{}
	w, out := send(appsRouter(f), call{http.MethodGet, "/v1/ussd/tenants/0193b1d2-4e5f-7a60-8b71-c2d3e4f5a001/status", "", asUser()})
	want := map[string]any{"alert": "low_balance", "tokens_available": "12.5", "low_balance_level": "30", "daily_average_tokens": "10",
		"low_balance_days": float64(3), "auto_buy": false}
	if w.Code != http.StatusOK || f.call != "status" || f.tenant != tenant || !sameJSON(out, want) {
		t.Fatalf("%d %v; call %q", w.Code, out, f.call)
	}
}
