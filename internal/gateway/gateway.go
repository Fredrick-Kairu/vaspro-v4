package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/routers"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/config"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/server"
)

// oauthIssuer must match identity/app/oauthtoken.go's own oauthIssuer
// constant exactly — the gateway verifies against it, identity signs
// with it. Duplicated, not imported: the gateway must never import
// internal/identity (CLAUDE.md's service boundary).
const oauthIssuer = "vaspro-identity"

// oauthAudience must match identity/app/oauthtoken.go's own
// oauthAudience the same way, for the same reason. A token minted for
// any other audience is rejected even if its signature verifies.
const oauthAudience = "vaspro-api"

// globalRateLimit/globalRateWindow gate every proxied request by
// caller IP, ahead of (and independent from) the protected-route
// pipeline's own per-client_id limit (protected.go) — basic abuse
// protection for traffic that never carries a JWT at all (every
// production route today; see package doc).
const (
	globalRateLimit  = 1200
	globalRateWindow = time.Minute
)

// Config is the gateway's process configuration (platform/config.Load).
type Config struct {
	HTTPAddr string `env:"GATEWAY_HTTP_ADDR" envDefault:":8081"`

	// IdentityBaseURL receives every request no other backend claims.
	IdentityBaseURL string `env:"GATEWAY_IDENTITY_BASE_URL,required"`
	// IdentityOpenAPIPath is the spec requireValidRequestShape loads
	// at startup to validate every request proxied to identity.
	IdentityOpenAPIPath string `env:"GATEWAY_IDENTITY_OPENAPI_PATH" envDefault:"docs/api/identity.yaml"`
	// IdentityGRPCAddr is identity's internal gRPC API, used to check
	// dashboard sessions for every backend but identity (task 2.2a).
	IdentityGRPCAddr string `env:"GATEWAY_IDENTITY_GRPC_ADDR,required"`

	// AccountsBaseURL receives everything under /v1/accounts/, after
	// the gateway has checked the session (task 2.2a).
	AccountsBaseURL     string `env:"GATEWAY_ACCOUNTS_BASE_URL,required"`
	AccountsOpenAPIPath string `env:"GATEWAY_ACCOUNTS_OPENAPI_PATH" envDefault:"docs/api/accounts.yaml"`

	// LedgerBaseURL receives everything under /v1/ledger/ (staff token
	// prices, task 3.4b), after the gateway has checked the session.
	LedgerBaseURL     string `env:"GATEWAY_LEDGER_BASE_URL,required"`
	LedgerOpenAPIPath string `env:"GATEWAY_LEDGER_OPENAPI_PATH" envDefault:"docs/api/ledger.yaml"`

	// BillingBaseURL receives everything under /v1/billing/ (profiles,
	// plans and subscriptions, task 9.2), after the gateway has checked
	// the session. Optional until billing is deployed everywhere: without
	// it, /v1/billing isn't routed.
	BillingBaseURL     string `env:"GATEWAY_BILLING_BASE_URL"`
	BillingOpenAPIPath string `env:"GATEWAY_BILLING_OPENAPI_PATH" envDefault:"docs/api/billing.yaml"`

	// ApplicationsBaseURL receives everything under /v1/applications/
	// (sender IDs, shortcodes and USSD codes, task 10.2), after the
	// gateway has checked the session or, where the spec allows, the API
	// client's token. Optional until applications is deployed everywhere:
	// without it, /v1/applications isn't routed.
	ApplicationsBaseURL     string `env:"GATEWAY_APPLICATIONS_BASE_URL"`
	ApplicationsOpenAPIPath string `env:"GATEWAY_APPLICATIONS_OPENAPI_PATH" envDefault:"docs/api/applications.yaml"`

	// USSDBaseURL receives ussd's apps API under /v1/ussd/tenants/ (task
	// 11.4), as applications' is, and the USSD gateways' steps under
	// /v1/ussd/gateway/ (task 11.5): no session and no Idempotency-Key
	// (ussd authenticates the gateway), validated against ussd's spec and
	// limited per address by USSDRateLimit a minute, not the clients'
	// limit, since one gateway address carries every session. Optional
	// until ussd is deployed everywhere: without it, /v1/ussd isn't
	// routed.
	USSDBaseURL     string `env:"GATEWAY_USSD_BASE_URL"`
	USSDOpenAPIPath string `env:"GATEWAY_USSD_OPENAPI_PATH" envDefault:"docs/api/ussd.yaml"`
	USSDRateLimit   int    `env:"GATEWAY_USSD_RATE_LIMIT" envDefault:"60000"`

	// PaymentsBaseURL receives everything under /v1/payments/ (top-ups,
	// task 4.3), after the gateway has checked the session.
	PaymentsBaseURL     string `env:"GATEWAY_PAYMENTS_BASE_URL,required"`
	PaymentsOpenAPIPath string `env:"GATEWAY_PAYMENTS_OPENAPI_PATH" envDefault:"docs/api/payments.yaml"`

	// WebhooksBaseURL receives everything under /v1/webhooks/ (clients'
	// endpoints and the delivery log, task 5.5), after the gateway has
	// checked the session.
	WebhooksBaseURL     string `env:"GATEWAY_WEBHOOKS_BASE_URL,required"`
	WebhooksOpenAPIPath string `env:"GATEWAY_WEBHOOKS_OPENAPI_PATH" envDefault:"docs/api/webhooks.yaml"`

	// ContactsBaseURL receives everything under /v1/contacts/ (contacts,
	// groups and imports, task 6.2), after the gateway has checked the
	// session; its download links (security: []) need none.
	ContactsBaseURL     string `env:"GATEWAY_CONTACTS_BASE_URL,required"`
	ContactsOpenAPIPath string `env:"GATEWAY_CONTACTS_OPENAPI_PATH" envDefault:"docs/api/contacts.yaml"`

	// MessagingBaseURL receives everything under /v1/messaging/ (SMS,
	// task 7.2), after the gateway has checked a dashboard session or an
	// API client's token (clientauth.go).
	MessagingBaseURL     string `env:"GATEWAY_MESSAGING_BASE_URL,required"`
	MessagingOpenAPIPath string `env:"GATEWAY_MESSAGING_OPENAPI_PATH" envDefault:"docs/api/messaging.yaml"`

	// RedisURL backs rate-limit counters (RedisRateLimiter) — the
	// gateway's own connection, not identity's; it owns no schema to
	// share a service's Redis namespace with.
	RedisURL string `env:"GATEWAY_REDIS_URL,required"`

	// GatewayOpenAPIPath is the spec of what the gateway answers itself
	// (GET /v1/notices, task 8.1).
	GatewayOpenAPIPath string `env:"GATEWAY_GATEWAY_OPENAPI_PATH"`
	// NATSURL, when set, is where calls to deprecated operations are
	// recorded (GATEWAY_EVENTS, ADR 0015). Without it they're only
	// answered with their headers.
	NATSURL string `env:"GATEWAY_NATS_URL"`
	// CORSOrigins are the portal's origins, exactly (task 8.3, OQ-40):
	// comma-separated, no wildcard. Empty sends no CORS headers, so the
	// portal must then be served from the gateway's own origin.
	CORSOrigins []string `env:"GATEWAY_CORS_ORIGINS" envSeparator:","`

	// TrustedProxies are the reverse proxies (IPs or CIDRs,
	// comma-separated) whose X-Forwarded-For names the real caller for
	// rate limits, IP allowlists and the audit log (resolveClientIP).
	// Empty: the connection's own address, as before.
	TrustedProxies []string `env:"GATEWAY_TRUSTED_PROXIES"`
}

// corsConfig is the gateway's CORS for the portal's origins: the
// headers a call needs, the ones a page must read, no cookies.
func corsConfig(origins []string) httpx.CORSConfig {
	return httpx.CORSConfig{
		AllowedOrigins: origins,
		AllowedMethods: []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete},
		AllowedHeaders: []string{"Authorization", "Content-Type", "Idempotency-Key", "X-Request-Id"},
		ExposedHeaders: []string{"Retry-After", "Deprecation", "Sunset", "Location"},
		MaxAge:         10 * time.Minute,
	}
}

// Service wires the gateway's dependencies together.
type Service struct {
	cfg      Config
	rtr      http.Handler
	recorder *BusRecorder
}

// Option changes how New builds the gateway.
type Option func(*options)

type options struct {
	recorder DeprecationRecorder
}

// WithDeprecationRecorder records every call to a deprecated operation
// (ADR 0015).
func WithDeprecationRecorder(r DeprecationRecorder) Option {
	return func(o *options) { o.recorder = r }
}

// New builds a Service from already-connected dependencies. protected
// is the production route table — empty today (see ProtectedRoute's
// own doc); tests pass their own to exercise the pipeline against a
// real identity route. sessions checks dashboard sessions for every
// backend but identity.
func New(cfg Config, c *cache.Cache, clk clock.Clock, logger *slog.Logger, protected []ProtectedRoute, sessions SessionResolver, opts ...Option) (*Service, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	identityTarget, err := url.Parse(cfg.IdentityBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_IDENTITY_BASE_URL: %w", err)
	}
	accountsTarget, err := url.Parse(cfg.AccountsBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_ACCOUNTS_BASE_URL: %w", err)
	}
	ledgerTarget, err := url.Parse(cfg.LedgerBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_LEDGER_BASE_URL: %w", err)
	}
	paymentsTarget, err := url.Parse(cfg.PaymentsBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_PAYMENTS_BASE_URL: %w", err)
	}
	trustedProxies, err := parseIPAllowlist(cfg.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_TRUSTED_PROXIES: %w", err)
	}
	webhooksTarget, err := url.Parse(cfg.WebhooksBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_WEBHOOKS_BASE_URL: %w", err)
	}
	contactsTarget, err := url.Parse(cfg.ContactsBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_CONTACTS_BASE_URL: %w", err)
	}
	messagingTarget, err := url.Parse(cfg.MessagingBaseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_MESSAGING_BASE_URL: %w", err)
	}
	identitySpec, identityRoutes, err := loadSpecAndRoutes(cfg.IdentityOpenAPIPath)
	if err != nil {
		return nil, err
	}
	accountsSpec, accountsRoutes, err := loadSpecAndRoutes(cfg.AccountsOpenAPIPath)
	if err != nil {
		return nil, err
	}
	ledgerSpec, ledgerRoutes, err := loadSpecAndRoutes(cfg.LedgerOpenAPIPath)
	if err != nil {
		return nil, err
	}
	paymentsSpec, paymentsRoutes, err := loadSpecAndRoutes(cfg.PaymentsOpenAPIPath)
	if err != nil {
		return nil, err
	}
	webhooksSpec, webhooksRoutes, err := loadSpecAndRoutes(cfg.WebhooksOpenAPIPath)
	if err != nil {
		return nil, err
	}
	contactsSpec, contactsRoutes, err := loadSpecAndRoutes(cfg.ContactsOpenAPIPath)
	if err != nil {
		return nil, err
	}
	messagingSpec, messagingRoutes, err := loadSpecAndRoutes(cfg.MessagingOpenAPIPath)
	if err != nil {
		return nil, err
	}
	gatewayPath := cfg.GatewayOpenAPIPath
	if gatewayPath == "" { // beside the other specs
		gatewayPath = filepath.Join(filepath.Dir(cfg.IdentityOpenAPIPath), "gateway.yaml")
	}
	_, gatewayRoutes, err := loadSpecAndRoutes(gatewayPath)
	if err != nil {
		return nil, err
	}
	// Deprecation (ADR 0015): headers from the specs, and each call
	// recorded with its caller once authentication has named it.
	allRoutes := []routers.Router{identityRoutes, accountsRoutes, ledgerRoutes, paymentsRoutes, webhooksRoutes, contactsRoutes, messagingRoutes}
	specs := []*openapi3.T{identitySpec, accountsSpec, ledgerSpec, paymentsSpec, webhooksSpec, contactsSpec, messagingSpec}
	var billing *backend
	if cfg.BillingBaseURL != "" {
		if billing, err = loadBackend(cfg.BillingBaseURL, cfg.BillingOpenAPIPath, "GATEWAY_BILLING_BASE_URL"); err != nil {
			return nil, err
		}
		allRoutes, specs = append(allRoutes, billing.routes), append(specs, billing.spec)
	}
	var applications *backend
	if cfg.ApplicationsBaseURL != "" {
		if applications, err = loadBackend(cfg.ApplicationsBaseURL, cfg.ApplicationsOpenAPIPath, "GATEWAY_APPLICATIONS_BASE_URL"); err != nil {
			return nil, err
		}
		allRoutes, specs = append(allRoutes, applications.routes), append(specs, applications.spec)
	}
	var ussd *backend
	if cfg.USSDBaseURL != "" {
		if cfg.USSDRateLimit <= 0 {
			return nil, fmt.Errorf("gateway: GATEWAY_USSD_RATE_LIMIT must be more than 0, not %d", cfg.USSDRateLimit)
		}
		if ussd, err = loadBackend(cfg.USSDBaseURL, cfg.USSDOpenAPIPath, "GATEWAY_USSD_BASE_URL"); err != nil {
			return nil, err
		}
		allRoutes, specs = append(allRoutes, ussd.routes), append(specs, ussd.spec)
	}
	notices, err := noticesFrom(specs...)
	if err != nil {
		return nil, err
	}
	dep := deprecated(allRoutes, o.recorder, clk)

	jwks := newJWKSCache(cfg.IdentityBaseURL+"/.well-known/jwks.json", clk)
	limiter := NewRedisRateLimiter(c)
	identityProxy := requireValidRequestShape(identitySpec)(dep(newReverseProxy(identityTarget)))
	accountsProxy := dep(newReverseProxy(accountsTarget))
	ledgerProxy := dep(newReverseProxy(ledgerTarget))
	paymentsProxy := dep(newReverseProxy(paymentsTarget))
	webhooksProxy := dep(newReverseProxy(webhooksTarget))
	contactsProxy := dep(newReverseProxy(contactsTarget))
	messagingProxy := dep(newReverseProxy(messagingTarget))

	r := chi.NewRouter()
	r.Use(httpx.RequestID)
	if len(cfg.CORSOrigins) > 0 {
		r.Use(httpx.CORS(corsConfig(cfg.CORSOrigins)))
	}
	r.Use(resolveClientIP(trustedProxies))
	r.Use(httpx.Recover(logger))
	r.Use(httpx.Timeout(30 * time.Second))
	r.Use(refuseOversizedUploads)
	r.Use(httpx.BodyLimitFunc(bodyLimit))

	r.Get("/healthz", httpx.Healthz)
	r.Get("/readyz", httpx.Readyz())

	proxied := chi.NewRouter()
	proxied.Use(stripForwardedIdentity)
	proxied.Use(audit(logger, append(allRoutes, gatewayRoutes)))
	proxied.Use(rateLimit(limiter, rateLimitByIP, globalRateLimit, globalRateWindow))
	proxied.Use(requireIdempotencyKeyHeader)

	// accounts: the session is checked here, then the request is
	// validated against accounts' own spec and forwarded with the user
	// (sessionauth.go).
	proxied.Route("/v1/accounts", func(r chi.Router) {
		r.Use(requireSessionUnlessPublic(sessions, accountsRoutes))
		r.Use(requireValidRequestShape(accountsSpec))
		r.Handle("/*", accountsProxy)
	})

	// ledger: the same, against the ledger's spec (task 3.4b).
	proxied.Route("/v1/ledger", func(r chi.Router) {
		// The balances also take an API client's token (task 11.7).
		r.Use(requireSessionOrClient(sessions, ledgerRoutes, jwks, clk, oauthIssuer, oauthAudience, limiter))
		r.Use(requireValidRequestShape(ledgerSpec))
		r.Handle("/*", ledgerProxy)
	})

	// billing: the same, against billing's spec (task 9.2), when it's
	// configured.
	if billing != nil {
		billingProxy := dep(newReverseProxy(billing.target))
		proxied.Route("/v1/billing", func(r chi.Router) {
			r.Use(requireSessionUnlessPublic(sessions, billing.routes))
			r.Use(requireValidRequestShape(billing.spec))
			r.Handle("/*", billingProxy)
		})
	}

	// applications (task 10.2): a dashboard session or, where the spec
	// allows, an API client's token, then applications' spec, when it's
	// configured.
	if applications != nil {
		applicationsProxy := dep(newReverseProxy(applications.target))
		proxied.Route("/v1/applications", func(r chi.Router) {
			r.Use(requireSessionOrClient(sessions, applications.routes, jwks, clk, oauthIssuer, oauthAudience, limiter))
			r.Use(requireValidRequestShape(applications.spec))
			r.Handle("/*", applicationsProxy)
		})
	}

	// ussd's apps API (task 11.4): a dashboard session or, where the spec
	// allows, an API client's token, then ussd's spec, when it's
	// configured. The USSD gateways' route has its own chain, below.
	if ussd != nil {
		ussdAppsProxy := dep(newReverseProxy(ussd.target))
		proxied.Route("/v1/ussd/tenants", func(r chi.Router) {
			r.Use(requireSessionOrClient(sessions, ussd.routes, jwks, clk, oauthIssuer, oauthAudience, limiter))
			r.Use(requireValidRequestShape(ussd.spec))
			r.Handle("/*", ussdAppsProxy)
		})
	}

	// payments' hosted checkout page (task 4.8): HTML for anyone with a
	// link, no session, and not API, so no spec validation. The link's
	// token is in the path; the audit log records unmatched paths as
	// "unmatched", so it's never logged.
	proxied.Handle("/pay/*", paymentsProxy)

	// payments: the same, against payments' spec (task 4.3).
	proxied.Route("/v1/payments", func(r chi.Router) {
		// A session, or an API client's token where the spec allows one
		// (top-ups and checkout links, task 8.2c).
		r.Use(requireSessionOrClient(sessions, paymentsRoutes, jwks, clk, oauthIssuer, oauthAudience, limiter))
		r.Use(requireValidRequestShape(paymentsSpec))
		r.Handle("/*", paymentsProxy)
	})

	// webhooks: the same, against webhooks' spec (task 5.5).
	proxied.Route("/v1/webhooks", func(r chi.Router) {
		r.Use(requireSessionUnlessPublic(sessions, webhooksRoutes))
		r.Use(requireValidRequestShape(webhooksSpec))
		r.Handle("/*", webhooksProxy)
	})

	// contacts' preference page (task 6.4): HTML for anyone with a link,
	// like /pay/ above. The audit log records the path as "unmatched",
	// so the link's token is never logged.
	proxied.Handle("/p/*", contactsProxy)

	// contacts: the same, against contacts' spec (task 6.2). Its download
	// links are public by the spec; the audit log records their route
	// template, never the token.
	proxied.Route("/v1/contacts", func(r chi.Router) {
		r.Use(requireSessionUnlessPublic(sessions, contactsRoutes))
		r.Use(requireValidRequestShape(contactsSpec))
		r.Handle("/*", contactsProxy)
	})

	// messaging (task 7.2): a dashboard session or, where the spec allows,
	// an API client's token (clientauth.go), then messaging's spec.
	proxied.Route("/v1/messaging", func(r chi.Router) {
		r.Use(requireSessionOrClient(sessions, messagingRoutes, jwks, clk, oauthIssuer, oauthAudience, limiter))
		r.Use(requireValidRequestShape(messagingSpec))
		r.Handle("/*", messagingProxy)
	})

	// The gateway's own answers (docs/api/gateway.yaml): the portal's
	// deprecation notices, for a signed-in user.
	proxied.With(requireSessionUnlessPublic(sessions, gatewayRoutes)).Get("/v1/notices", noticesHandler(notices).ServeHTTP)

	// identity: everything else. Identity checks its own sessions.
	mountProtectedRoutes(proxied, protected, jwks, clk, oauthIssuer, oauthAudience, limiter, identityProxy)
	proxied.NotFound(identityProxy.ServeHTTP)
	proxied.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) { identityProxy.ServeHTTP(w, r) })

	// The USSD gateways' route (task 11.5), beside the clients' chain:
	// ussd authenticates the gateway, and its traffic has its own limit
	// per address.
	if ussd != nil {
		ussdProxy := dep(newReverseProxy(ussd.target))
		r.Route("/v1/ussd/gateway", func(r chi.Router) {
			r.Use(stripForwardedIdentity)
			r.Use(audit(logger, allRoutes))
			r.Use(rateLimit(limiter, rateLimitUSSDByIP, cfg.USSDRateLimit, time.Minute))
			r.Use(requireValidRequestShape(ussd.spec))
			r.Handle("/*", ussdProxy)
		})
	}

	r.Mount("/", proxied)

	svc := &Service{cfg: cfg, rtr: r}
	if br, ok := o.recorder.(*BusRecorder); ok {
		svc.recorder = br
	}
	return svc, nil
}

// Bootstrap loads Config from the environment and connects every
// dependency New needs.
func Bootstrap(_ context.Context) (*Service, error) {
	cfg := config.MustLoad[Config]()

	redisOpts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing GATEWAY_REDIS_URL: %w", err)
	}
	c := cache.New(redisOpts)

	sessions, err := DialGRPCSessions(cfg.IdentityGRPCAddr)
	if err != nil {
		return nil, err
	}
	var opts []Option
	if cfg.NATSURL != "" {
		b, err := bus.Connect(context.Background(), cfg.NATSURL)
		if err != nil {
			return nil, fmt.Errorf("gateway: connecting to GATEWAY_NATS_URL: %w", err)
		}
		opts = append(opts, WithDeprecationRecorder(NewBusRecorder(&streamPublisher{b: b}, slog.Default(), 10000)))
	} else {
		slog.Warn("gateway: GATEWAY_NATS_URL unset: calls to deprecated operations get their headers but aren't recorded")
	}
	return New(cfg, c, clock.Real{}, slog.Default(), nil, sessions, opts...)
}

// Router is the gateway's HTTP handler, exported so tests can drive it
// with httptest without a real listener.
func (s *Service) Router() http.Handler { return s.rtr }

// Run starts the gateway's HTTP server and blocks until ctx is
// cancelled, then shuts down gracefully (platform/server.Serve). The
// gateway owns no outbox/relay — it owns no schema at all (package
// doc) — so there's nothing else to run alongside the server.
func (s *Service) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("gateway: listening on %s: %w", s.cfg.HTTPAddr, err)
	}
	srv := &http.Server{Handler: s.rtr, ReadHeaderTimeout: 5 * time.Second}
	if s.recorder != nil {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go s.recorder.Run(ctx)
	}
	return server.Serve(ctx, srv, ln, 10*time.Second)
}

// streamPublisher ensures GATEWAY_EVENTS before the first publish, so
// the gateway starts whether or not the bus is up.
type streamPublisher struct {
	b     *bus.Bus
	ready bool
}

func (p *streamPublisher) Publish(ctx context.Context, subject string, data []byte) error {
	if !p.ready {
		if err := p.b.EnsureStream(ctx, "GATEWAY_EVENTS", []string{"gateway.>"}); err != nil {
			return err
		}
		p.ready = true
	}
	return p.b.Publish(ctx, subject, data)
}

// backend is an optional backend's target, spec and routes.
type backend struct {
	target *url.URL
	spec   *openapi3.T
	routes routers.Router
}

func loadBackend(baseURL, specPath, setting string) (*backend, error) {
	target, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("gateway: parsing %s: %w", setting, err)
	}
	spec, routes, err := loadSpecAndRoutes(specPath)
	if err != nil {
		return nil, err
	}
	return &backend{target: target, spec: spec, routes: routes}, nil
}
