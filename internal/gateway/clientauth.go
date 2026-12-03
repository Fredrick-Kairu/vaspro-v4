package gateway

import (
	"context"
	"net/http"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/routers"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// The headers the gateway sets on a request from an API client (task
// 7.2), once it has checked the client's token: the client, the account
// its token names (tid), and its environment (sandbox or live). Backends
// trust them because only the gateway can reach them; any client-sent
// copy is removed first (stripForwardedIdentity).
const (
	headerClientID    = "X-Vaspro-Client-Id"
	headerTenantID    = "X-Vaspro-Tenant-Id"
	headerEnvironment = "X-Vaspro-Environment"
	// headerExplorerUserID names the dashboard user behind an explorer
	// token's call (task 8.3); absent for an ordinary client.
	headerExplorerUserID = "X-Vaspro-Explorer-User-Id"
)

// clientTokenScheme is the security scheme a backend's spec names for API
// clients' OAuth2 tokens (docs/api/messaging.yaml).
const clientTokenScheme = "clientToken"

// requireSessionOrClient lets an operation be called by a dashboard
// session or, when the backend's spec allows it, an API client's token
// (task 7.2). A bearer that's a JWT goes through the protected-route
// checks (signature, issuer, audience, expiry; a per-client rate limit;
// the scopes the operation's spec lists; the IP allowlist), and the
// client, its account and its environment are forwarded. Anything else
// is a dashboard session, as requireSessionUnlessPublic checks it. An
// API client's token on an operation that only takes a session is
// AUTH-4014. Neither credential is forwarded.
func requireSessionOrClient(sessions SessionResolver, routes routers.Router, jwks *jwksCache, clk clock.Clock, issuer, audience string, limiter RateLimiter) func(http.Handler) http.Handler {
	session := requireSessionUnlessPublic(sessions, routes)
	verify := requireJWT(jwks, clk, issuer, audience)
	byClient := rateLimit(limiter, rateLimitByClientID, protectedRouteRateLimit, protectedRouteRateWindow)
	return func(next http.Handler) http.Handler {
		withSession := session(next)
		forward := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := claimsFromContext(r.Context())
			if !ok {
				problem.Respond(w, r, problem.New(problem.SYS9000, "An unexpected error occurred."))
				return
			}
			if claims.Via == viaExplorer {
				if !explorerSessionHolds(w, r, sessions, claims) {
					return
				}
				r.Header.Set(headerExplorerUserID, claims.UserID)
				if n := noteFrom(r.Context()); n != nil {
					n.via, n.explorerUserID = viaExplorer, claims.UserID
				}
			}
			r.Header.Del("Authorization")
			r.Header.Set(headerClientID, claims.ClientID)
			r.Header.Set(headerTenantID, claims.TenantID)
			r.Header.Set(headerEnvironment, claims.Environment)
			next.ServeHTTP(w, r)
		})
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !looksLikeJWT(token) {
				withSession.ServeHTTP(w, r)
				return
			}
			route, _, err := routes.FindRoute(r)
			if err != nil {
				rejectUnauthenticated(w, r)
				return
			}
			scopes, ok := clientScopes(route.Operation)
			if !ok {
				problem.Respond(w, r, problem.New(problem.AUTH4014, "this operation takes a dashboard session, not an API client's token"))
				return
			}
			h := requireIPAllowlist(forward)
			for i := len(scopes) - 1; i >= 0; i-- {
				h = requireScope(scopes[i])(h)
			}
			verify(byClient(h)).ServeHTTP(w, r)
		})
	}
}

// looksLikeJWT tells an API client's token (three base64url parts) from a
// dashboard session token (sess_…).
func looksLikeJWT(token string) bool {
	return strings.Count(token, ".") == 2 && !strings.HasPrefix(token, "sess_")
}

// clientScopes is the scopes an operation's spec requires of an API
// client's token, and whether it takes one at all.
func clientScopes(op *openapi3.Operation) ([]string, bool) {
	if op == nil || op.Security == nil {
		return nil, false
	}
	for _, req := range *op.Security {
		if scopes, ok := req[clientTokenScheme]; ok {
			return scopes, true
		}
	}
	return nil, false
}

// viaExplorer marks a token minted for the API explorer (task 8.3).
const viaExplorer = "explorer"

// ExplorerSessionChecker answers whether an explorer token's session
// still holds: the user's own, still signed in, with credentials:read in
// the account (identity's CheckExplorerSession).
type ExplorerSessionChecker interface {
	CheckExplorerSession(ctx context.Context, sessionID, userID, tenantID string) (bool, error)
}

// explorerSessionHolds refuses an explorer token that isn't a sandbox one
// (AUTH-4016), or whose session no longer holds (AUTH-4010); identity
// unreachable, or a resolver that can't ask, refuses too.
func explorerSessionHolds(w http.ResponseWriter, r *http.Request, sessions SessionResolver, c Claims) bool {
	if c.Environment != "sandbox" {
		problem.Respond(w, r, problem.New(problem.AUTH4016, "explorer tokens are for sandbox clients only"))
		return false
	}
	checker, ok := sessions.(ExplorerSessionChecker)
	if !ok || c.SessionID == "" || c.UserID == "" {
		rejectUnauthenticated(w, r)
		return false
	}
	valid, err := checker.CheckExplorerSession(r.Context(), c.SessionID, c.UserID, c.TenantID)
	if err != nil || !valid {
		rejectUnauthenticated(w, r)
		return false
	}
	return true
}
