// Package api serves messaging's HTTP API (docs/api/messaging.yaml, task
// 7.2), reached only through the gateway.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	vaslog "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/log"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// The headers the gateway sets once it has checked the caller: a
// dashboard session's user and session (gateway/sessionauth.go), or an
// API client, its account and its environment (gateway/clientauth.go).
// Messaging trusts them because only the gateway can reach its HTTP API:
// a deployment rule (Config's doc).
const (
	HeaderUserID    = "X-Vaspro-User-Id"
	HeaderSessionID = "X-Vaspro-Session-Id"
	HeaderClientID  = "X-Vaspro-Client-Id"
	// HeaderExplorerUserID names the user behind an API explorer call
	// (task 8.3), set only by the gateway.
	HeaderExplorerUserID = "X-Vaspro-Explorer-User-Id"
	HeaderTenantID       = "X-Vaspro-Tenant-Id"
	HeaderEnvironment    = "X-Vaspro-Environment"
)

const idempotencyKeyTTL = 24 * time.Hour

type callerKey struct{}

func callerFromContext(ctx context.Context) app.Caller {
	c, _ := ctx.Value(callerKey{}).(app.Caller)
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
			c.ExplorerUser, _ = uuid.Parse(r.Header.Get(HeaderExplorerUserID))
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

// Routes builds messaging's HTTP handler: health checks and the API. A
// batch of 1,000 messages can pass 1 MB, as the gateway allows.
func Routes(h *Handlers, logger *slog.Logger, ready []httpx.Check, idemStore idempotency.Store) http.Handler {
	r := chi.NewRouter()
	r.Use(httpx.RequestID)
	r.Use(httpx.Recover(logger))
	r.Use(httpx.Timeout(time.Minute))
	r.Use(httpx.BodyLimitFunc(func(*http.Request) int64 { return 10<<20 + 1<<20 }))

	r.Get("/healthz", httpx.Healthz)
	r.Get("/readyz", httpx.Readyz(ready...))

	// Delivery reports (task 7.9): public, raw, outside the strict server.
	dlr := receiveDeliveryReport(h.app, logger)
	r.Get("/v1/messaging/dlr/{source}/{token}", dlr)
	r.Post("/v1/messaging/dlr/{source}/{token}", dlr)

	strict := NewStrictHandlerWithOptions(h, nil, StrictHTTPServerOptions{
		ResponseErrorHandlerFunc: respondProblem,
	})
	HandlerWithOptions(strict, ChiServerOptions{
		BaseRouter: r,
		// The last entry runs first (1.2's lesson): requireCaller sets
		// the scope idempotency.Middleware needs.
		Middlewares: []MiddlewareFunc{
			idempotency.Middleware(idemStore, idempotencyKeyTTL),
			requireCaller,
		},
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			problem.Respond(w, r, problem.New(problem.VAL4000, err.Error()))
		},
	})
	return r
}

// respondProblem renders a *problem.Problem as-is and anything else as a
// generic SYS-9000, logging it (without request data).
func respondProblem(w http.ResponseWriter, r *http.Request, err error) {
	var p *problem.Problem
	if errors.As(err, &p) {
		problem.Respond(w, r, p)
		return
	}
	slog.ErrorContext(r.Context(), "messaging: unexpected error", "error", err)
	problem.Respond(w, r, problem.New(problem.SYS9000, "An unexpected error occurred."))
}
