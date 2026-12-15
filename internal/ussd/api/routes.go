// Package api is ussd's HTTP API (docs/api/ussd.yaml): the gateways'
// route (task 11.5) and the apps API (task 11.4).
package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	vaslog "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/log"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

// maxGatewayBody matches the adapters' cap on a step's body.
const maxGatewayBody = 8 << 10

// Stepper answers a gateway's step (app.Service).
type Stepper interface {
	Handle(ctx context.Context, st app.Step) (app.Result, error)
}

// GatewayRoute is one gateway's adapter and authentication.
type GatewayRoute struct {
	Adapter adapters.Gateway
	Auth    *adapters.GatewayAuth
}

// GatewayHandler serves the gateways' route.
type GatewayHandler struct {
	Service  Stepper
	Gateways map[string]GatewayRoute
	Log      *slog.Logger
}

// Server is the whole API: the gateways' route and the apps API.
type Server struct {
	*GatewayHandler
	*AppsHandler
}

var _ ServerInterface = Server{}

// The headers the gateway sets once it has checked the caller: a
// dashboard session's user and session, or an API client, its account
// and its environment. ussd trusts them because only the gateway can
// reach its HTTP API: a deployment rule (Config's doc).
const (
	HeaderUserID      = "X-Vaspro-User-Id"
	HeaderSessionID   = "X-Vaspro-Session-Id"
	HeaderClientID    = "X-Vaspro-Client-Id"
	HeaderTenantID    = "X-Vaspro-Tenant-Id"
	HeaderEnvironment = "X-Vaspro-Environment"
)

// tenantPaths are the apps API's: callers forwarded by the gateway, with
// an Idempotency-Key on every write. The gateways' route has neither.
const tenantPaths = "/v1/ussd/tenants/"

const idempotencyKeyTTL = 24 * time.Hour

// Routes is the API with request IDs, recovery and the health checks;
// the apps API's paths also need a forwarded caller and, for a write, an
// Idempotency-Key (a secret shown once is never stored with its answer).
func Routes(s Server, logger *slog.Logger, idem idempotency.Store, ready ...httpx.Check) http.Handler {
	r := chi.NewRouter()
	r.Use(httpx.RequestID)
	r.Use(httpx.Recover(logger))
	r.Get("/healthz", httpx.Healthz)
	r.Get("/readyz", httpx.Readyz(ready...))
	secretShown := func(r *http.Request) bool {
		return r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/apps") || strings.HasSuffix(r.URL.Path, "/secret"))
	}
	return HandlerWithOptions(s, ChiServerOptions{
		BaseRouter: r,
		// The last entry runs first: requireCaller sets the scope
		// idempotency.Middleware needs.
		Middlewares: []MiddlewareFunc{
			onTenantPaths(idempotency.Middleware(idem, idempotencyKeyTTL,
				idempotency.WithRedactedFields(secretShown, "secret"))),
			onTenantPaths(requireCaller),
		},
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			problem.Respond(w, r, problem.New(problem.VAL4000, err.Error()))
		},
	})
}

// onTenantPaths applies mw to the apps API's paths only.
func onTenantPaths(mw func(http.Handler) http.Handler) MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		wrapped := mw(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, tenantPaths) {
				wrapped.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

type callerKey struct{}

func callerFrom(r *http.Request) app.Caller {
	c, _ := r.Context().Value(callerKey{}).(app.Caller)
	return c
}

// requireCaller reads who the gateway forwarded: an API client (with its
// account) or a user (with a session). With neither, the request didn't
// come through the gateway (AUTH-4010). The caller also scopes
// Idempotency-Keys.
func requireCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c app.Caller
		var scope string
		if client, err := uuid.Parse(r.Header.Get(HeaderClientID)); err == nil && client != uuid.Nil {
			tenant, err := uuid.Parse(r.Header.Get(HeaderTenantID))
			if err != nil {
				problem.Respond(w, r, problem.New(problem.AUTH4010, "the API client's account is missing"))
				return
			}
			c = app.Caller{Client: client, ClientTenant: tenant, Environment: r.Header.Get(HeaderEnvironment)}
			scope = client.String()
		} else {
			user, err := uuid.Parse(r.Header.Get(HeaderUserID))
			if err != nil || user == uuid.Nil {
				problem.Respond(w, r, problem.New(problem.AUTH4010, "a signed-in session or an API client's token is required"))
				return
			}
			session, _ := uuid.Parse(r.Header.Get(HeaderSessionID))
			c = app.Caller{User: user, Session: session}
			scope = user.String()
		}
		ctx := context.WithValue(r.Context(), callerKey{}, c)
		ctx = vaslog.WithTenantID(ctx, scope)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ReceiveGatewayStep implements ServerInterface.
func (h *GatewayHandler) ReceiveGatewayStep(w http.ResponseWriter, r *http.Request, gateway Gateway) {
	h.receive(w, r, string(gateway), "")
}

// ReceiveGatewayStepWithToken implements ServerInterface.
func (h *GatewayHandler) ReceiveGatewayStepWithToken(w http.ResponseWriter, r *http.Request, gateway Gateway, token string) {
	h.receive(w, r, string(gateway), token)
}

func (h *GatewayHandler) receive(w http.ResponseWriter, r *http.Request, name, token string) {
	g, ok := h.Gateways[name]
	if !ok {
		problem.Respond(w, r, problem.New(problem.VAL4003, "no such USSD gateway"))
		return
	}
	if !g.Auth.Allow(r, token) {
		problem.Respond(w, r, problem.New(problem.AUTH4013, "not the gateway"))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxGatewayBody+1))
	if err != nil || len(raw) > maxGatewayBody {
		problem.Respond(w, r, problem.New(problem.VAL4000, "the request can't be read"))
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	req, err := g.Adapter.Parse(r)
	if err != nil {
		problem.Respond(w, r, problem.New(problem.VAL4000, "the request isn't the gateway's format"))
		return
	}
	res, err := h.Service.Handle(r.Context(), app.Step{Gateway: g.Adapter, Request: req, Body: raw, ContentType: r.Header.Get("Content-Type")})
	switch {
	case errors.Is(err, adapters.ErrMalformed):
		problem.Respond(w, r, problem.New(problem.VAL4000, "the step's text can't be read"))
		return
	case err != nil:
		h.log().Error("ussd: answering a gateway's step", "gateway", name, "error", err)
		problem.Respond(w, r, problem.New(problem.SYS9000, "An unexpected error occurred."))
		return
	case res.Ack:
		g.Adapter.Ack(w)
		return
	}
	if err := g.Adapter.Write(w, res.Answer); err != nil {
		h.log().Error("ussd: writing the answer", "gateway", name, "error", err)
	}
}

func (h *GatewayHandler) log() *slog.Logger {
	if h.Log == nil {
		return slog.Default()
	}
	return h.Log
}
