// Package api serves the ledger's HTTP API (docs/api/ledger.yaml,
// task 3.4b): staff token-price entry and approval, reached only
// through the gateway.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	vaslog "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/log"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// HeaderUserID is set by the gateway once it has checked the caller's
// dashboard session (gateway/sessionauth.go). The ledger trusts it
// because only the gateway can reach its HTTP API: a deployment rule
// (Config's doc), not something the ledger can check.
const HeaderUserID = "X-Vaspro-User-Id"

// HeaderSessionID is the session the gateway resolved, forwarded with
// the user; the ledger asks identity whether its step-up is fresh
// before a price is approved or withdrawn.
const HeaderSessionID = "X-Vaspro-Session-Id"

// The API client the gateway checked, for the operations the spec opens
// to client tokens (task 11.7): its ID, account and environment.
const (
	HeaderClientID    = "X-Vaspro-Client-Id"
	HeaderTenantID    = "X-Vaspro-Tenant-Id"
	HeaderEnvironment = "X-Vaspro-Environment"
)

const idempotencyKeyTTL = 24 * time.Hour

type callerKey struct{}

type sessionKey struct{}

func callerFromContext(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(callerKey{}).(uuid.UUID)
	return id
}

// sessionFromContext is the forwarded session, or uuid.Nil (which is
// never stepped up).
func sessionFromContext(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(sessionKey{}).(uuid.UUID)
	return id
}

// apiClient is an API client the gateway forwarded.
type apiClient struct {
	id, tenant  uuid.UUID
	environment string
}

type clientKey struct{}

// clientFromContext is the forwarded API client, if the caller is one.
func clientFromContext(ctx context.Context) (apiClient, bool) {
	c, ok := ctx.Value(clientKey{}).(apiClient)
	return c, ok
}

// requireCaller reads the user the gateway forwarded, or the API client
// it checked (only operations the spec opens to client tokens reach the
// ledger with one); with neither, the request didn't come through the
// gateway (AUTH-4010). The user also scopes Idempotency-Keys, as in
// accounts (2.2a): staff act across clients, so there is no one tenant
// to scope by.
func requireCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client, err := uuid.Parse(r.Header.Get(HeaderClientID)); err == nil && client != uuid.Nil {
			tenant, err := uuid.Parse(r.Header.Get(HeaderTenantID))
			if err != nil {
				problem.Respond(w, r, problem.New(problem.AUTH4010, "the API client's account is missing"))
				return
			}
			ctx := context.WithValue(r.Context(), clientKey{}, apiClient{id: client, tenant: tenant, environment: r.Header.Get(HeaderEnvironment)})
			next.ServeHTTP(w, r.WithContext(vaslog.WithTenantID(ctx, client.String())))
			return
		}
		userID, err := uuid.Parse(r.Header.Get(HeaderUserID))
		if err != nil || userID == uuid.Nil {
			problem.Respond(w, r, problem.New(problem.AUTH4010, "a signed-in session is required"))
			return
		}
		ctx := context.WithValue(r.Context(), callerKey{}, userID)
		if sessionID, err := uuid.Parse(r.Header.Get(HeaderSessionID)); err == nil {
			ctx = context.WithValue(ctx, sessionKey{}, sessionID)
		}
		ctx = vaslog.WithTenantID(ctx, userID.String())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Routes builds the ledger's HTTP handler: health checks and the API.
func Routes(h *Handlers, logger *slog.Logger, ready []httpx.Check, idemStore idempotency.Store) http.Handler {
	r := chi.NewRouter()
	r.Use(httpx.RequestID)
	r.Use(httpx.Recover(logger))
	r.Use(httpx.Timeout(30 * time.Second))
	r.Use(httpx.BodyLimitFunc(func(*http.Request) int64 { return 1 << 20 }))

	r.Get("/healthz", httpx.Healthz)
	r.Get("/readyz", httpx.Readyz(ready...))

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
	})
	return r
}

// respondProblem renders a *problem.Problem as-is and anything else as
// a generic SYS-9000, logging it (without request data) so an
// unexpected error is never silent.
func respondProblem(w http.ResponseWriter, r *http.Request, err error) {
	var p *problem.Problem
	if errors.As(err, &p) {
		problem.Respond(w, r, p)
		return
	}
	slog.ErrorContext(r.Context(), "ledger: unexpected error", "error", err)
	problem.Respond(w, r, problem.New(problem.SYS9000, "An unexpected error occurred."))
}
