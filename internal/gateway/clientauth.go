package gateway

import (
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
