package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// appPrefix is a USSD app's public ID prefix.
const appPrefix = "uap"

// AppsService is the apps API's use cases (app.Apps).
type AppsService interface {
	Create(ctx context.Context, c app.Caller, tenant uuid.UUID, n app.NewApp) (app.App, []byte, error)
	Get(ctx context.Context, c app.Caller, tenant, id uuid.UUID) (app.App, error)
	List(ctx context.Context, c app.Caller, tenant uuid.UUID, env string) ([]app.App, error)
	Update(ctx context.Context, c app.Caller, tenant, id uuid.UUID, ch app.AppChanges) (app.App, error)
	RotateSecret(ctx context.Context, c app.Caller, tenant, id uuid.UUID) ([]byte, error)
	Versions(ctx context.Context, c app.Caller, tenant, id uuid.UUID) ([]app.Version, error)
	Version(ctx context.Context, c app.Caller, tenant, id uuid.UUID, number int) (app.Version, error)
	SaveDraft(ctx context.Context, c app.Caller, tenant, id uuid.UUID, nodes []byte, fromCurrent bool) (app.Version, error)
	Publish(ctx context.Context, c app.Caller, tenant, id uuid.UUID) (app.Version, error)
	Rollback(ctx context.Context, c app.Caller, tenant, id uuid.UUID) (app.App, error)
	// Codes (task 11.6).
	Claim(ctx context.Context, c app.Caller, tenant uuid.UUID, n app.NewCode) (app.Code, error)
	Codes(ctx context.Context, c app.Caller, tenant uuid.UUID, env string) ([]app.Code, error)
	Code(ctx context.Context, c app.Caller, tenant, id uuid.UUID) (app.Code, error)
	FreeCodes(ctx context.Context, c app.Caller, tenant uuid.UUID, env, parent string, kind domain.Kind, after, limit int) ([]domain.Span, error)
	AttachApp(ctx context.Context, c app.Caller, tenant, id uuid.UUID, appID *uuid.UUID) (app.Code, error)
	Release(ctx context.Context, c app.Caller, tenant, id uuid.UUID) (app.Code, error)
	// Status is the USSD setup's banner (task 11.7).
	Status(ctx context.Context, c app.Caller, tenant uuid.UUID) (app.Status, error)
}

var _ AppsService = (*app.Apps)(nil)

// AppsHandler serves the apps API (task 11.4) for callers the gateway
// forwarded (requireCaller).
type AppsHandler struct {
	Apps AppsService
	// Simulator is the handset simulator (task 11.8).
	Simulator SimulatorService
	Log       *slog.Logger
}

// ListUssdApps implements ServerInterface.
func (h *AppsHandler) ListUssdApps(w http.ResponseWriter, r *http.Request, tenantID TenantID, params ListUssdAppsParams) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	env := ""
	if params.Environment != nil {
		env = string(*params.Environment)
	}
	list, err := h.Apps.List(r.Context(), callerFrom(r), tenant, env)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := UssdAppList{Apps: make([]UssdApp, 0, len(list))}
	for _, a := range list {
		out.Apps = append(out.Apps, appView(a))
	}
	respond(w, http.StatusOK, out)
}

// CreateUssdApp implements ServerInterface.
func (h *AppsHandler) CreateUssdApp(w http.ResponseWriter, r *http.Request, tenantID TenantID, _ CreateUssdAppParams) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	var b CreateUssdAppRequest
	if !decode(w, r, &b) {
		return
	}
	n := app.NewApp{Name: b.Name, Mode: string(b.Mode), DefaultMessage: b.DefaultMessage,
		URL: deref(b.Url), FailoverURL: deref(b.FailoverUrl), UnavailableMessage: deref(b.UnavailableMessage)}
	if b.Environment != nil {
		n.Environment = string(*b.Environment)
	}
	a, secret, err := h.Apps.Create(r.Context(), callerFrom(r), tenant, n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusCreated, UssdAppCreated{App: appView(a), Secret: encodeSecret(secret)})
}

// GetUssdApp implements ServerInterface.
func (h *AppsHandler) GetUssdApp(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	a, err := h.Apps.Get(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, appView(a))
}

// UpdateUssdApp implements ServerInterface.
func (h *AppsHandler) UpdateUssdApp(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID, _ UpdateUssdAppParams) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	var b UpdateUssdAppRequest
	if !decode(w, r, &b) {
		return
	}
	a, err := h.Apps.Update(r.Context(), callerFrom(r), tenant, id, app.AppChanges{Name: b.Name, URL: b.Url,
		FailoverURL: b.FailoverUrl, DefaultMessage: b.DefaultMessage, UnavailableMessage: b.UnavailableMessage})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, appView(a))
}

// RotateUssdAppSecret implements ServerInterface.
func (h *AppsHandler) RotateUssdAppSecret(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID, _ RotateUssdAppSecretParams) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	secret, err := h.Apps.RotateSecret(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, UssdAppSecret{Secret: encodeSecret(secret)})
}

// ListUssdMenuVersions implements ServerInterface.
func (h *AppsHandler) ListUssdMenuVersions(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	vs, err := h.Apps.Versions(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := MenuVersionList{Versions: make([]MenuVersion, 0, len(vs))}
	for _, v := range vs {
		mv, err := versionView(v)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		out.Versions = append(out.Versions, mv)
	}
	respond(w, http.StatusOK, out)
}

// GetUssdMenuVersion implements ServerInterface.
func (h *AppsHandler) GetUssdMenuVersion(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID, number int) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	v, err := h.Apps.Version(r.Context(), callerFrom(r), tenant, id, number)
	h.version(w, r, v, err)
}

// SaveUssdMenuDraft implements ServerInterface.
func (h *AppsHandler) SaveUssdMenuDraft(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID, _ SaveUssdMenuDraftParams) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	// The menu is passed on as sent: the domain reads it strictly.
	var b struct {
		Menu        json.RawMessage `json:"menu"`
		FromCurrent bool            `json:"from_current"`
	}
	if !decode(w, r, &b) {
		return
	}
	if bytes.Equal(bytes.TrimSpace(b.Menu), []byte("null")) {
		b.Menu = nil
	}
	v, err := h.Apps.SaveDraft(r.Context(), callerFrom(r), tenant, id, b.Menu, b.FromCurrent)
	h.version(w, r, v, err)
}

// PublishUssdMenuDraft implements ServerInterface.
func (h *AppsHandler) PublishUssdMenuDraft(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID, _ PublishUssdMenuDraftParams) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	v, err := h.Apps.Publish(r.Context(), callerFrom(r), tenant, id)
	h.version(w, r, v, err)
}

// RollBackUssdMenu implements ServerInterface.
func (h *AppsHandler) RollBackUssdMenu(w http.ResponseWriter, r *http.Request, tenantID TenantID, appID AppID, _ RollBackUssdMenuParams) {
	tenant, id, ok := h.ids(w, r, tenantID, appID)
	if !ok {
		return
	}
	a, err := h.Apps.Rollback(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, appView(a))
}

func (h *AppsHandler) version(w http.ResponseWriter, r *http.Request, v app.Version, err error) {
	if err != nil {
		h.fail(w, r, err)
		return
	}
	mv, err := versionView(v)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, mv)
}

// tenant reads the path's account; a malformed one is as unknown.
func (h *AppsHandler) tenant(w http.ResponseWriter, r *http.Request, raw string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	if err != nil {
		problem.Respond(w, r, problem.New(problem.VAL4003, "not found"))
		return uuid.Nil, false
	}
	return id, true
}

func (h *AppsHandler) ids(w http.ResponseWriter, r *http.Request, tenantRaw, appRaw string) (uuid.UUID, uuid.UUID, bool) {
	tenant, ok := h.tenant(w, r, tenantRaw)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	id, err := ids.ParsePrefixed(appPrefix, appRaw)
	if err != nil {
		problem.Respond(w, r, problem.New(problem.VAL4003, "not found"))
		return uuid.Nil, uuid.Nil, false
	}
	return tenant, id, true
}

// fail maps the app's errors to the catalogue; a *problem.Problem passes
// through; anything else is v4's own (SYS-9000), logged.
func (h *AppsHandler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var p *problem.Problem
	switch {
	case errors.As(err, &p):
		problem.Respond(w, r, p)
	case errors.Is(err, app.ErrNotFound):
		problem.Respond(w, r, problem.New(problem.VAL4003, "not found"))
	case errors.Is(err, app.ErrPermissionDenied):
		problem.Respond(w, r, problem.New(problem.AUTH4024, "your role doesn't allow this"))
	default:
		h.log().ErrorContext(r.Context(), "ussd: the apps API", "error", err)
		problem.Respond(w, r, problem.New(problem.SYS9000, "An unexpected error occurred."))
	}
}

func (h *AppsHandler) log() *slog.Logger {
	if h.Log == nil {
		return slog.Default()
	}
	return h.Log
}

// maxAppsBody caps a request: a menu of 200 nodes fits well within it.
const maxAppsBody = 1 << 20

// decode reads one JSON object strictly: no unknown field, nothing
// after it.
func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxAppsBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		problem.Respond(w, r, problem.New(problem.VAL4000, "the body isn't this operation's JSON"))
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		problem.Respond(w, r, problem.New(problem.VAL4000, "the body has data after its JSON"))
		return false
	}
	return true
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func appView(a app.App) UssdApp {
	v := UssdApp{Id: appPrefix + "_" + a.ID.String(), Environment: Environment(a.Environment), Name: a.Name, Mode: AppMode(a.Mode),
		Url: nullable(a.URL), FailoverUrl: nullable(a.FailoverURL), DefaultMessage: a.DefaultMessage,
		UnavailableMessage: nullable(a.UnavailableMessage), CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt}
	if a.CurrentVersion > 0 {
		n := a.CurrentVersion
		v.CurrentVersion = &n
	}
	return v
}

func versionView(v app.Version) (MenuVersion, error) {
	out := MenuVersion{Number: v.Number, Status: MenuVersionStatus(v.Status), Current: v.Current, CreatedAt: v.CreatedAt,
		PublishedAt: v.PublishedAt}
	if err := json.Unmarshal(v.Nodes, &out.Menu); err != nil {
		return MenuVersion{}, err
	}
	return out, nil
}

// encodeSecret is a secret as shown once (base64url); none for none.
func encodeSecret(secret []byte) *string {
	if secret == nil {
		return nil
	}
	s := base64.RawURLEncoding.EncodeToString(secret)
	return &s
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
