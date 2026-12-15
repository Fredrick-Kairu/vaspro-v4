// Package ussd is the USSD service: gateways' steps answered by clients'
// apps within each network's budget (data model §14, system design §6).
// Wiring only; rules live in domain/, use cases in app/.
package ussd

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/config"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/server"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

// Config is ussd's process configuration (platform/config.Load).
//
// DatabaseURL's role must be granted ussd_service and must not own the
// ussd tables; its search_path must resolve unqualified names to the ussd
// schema. HTTPAddr serves the gateways' route and the apps API
// (docs/api/ussd.yaml) and the health checks; it trusts the caller
// headers and X-Vaspro-Client-Ip, so it must be reachable only from
// VASPRO's gateway service.
type Config struct {
	DatabaseURL string `env:"USSD_DATABASE_URL,required"`
	NATSURL     string `env:"USSD_NATS_URL,required"`
	RedisURL    string `env:"USSD_REDIS_URL,required"`
	// AccountsGRPCAddr is accounts' gRPC API: whether a dashboard user may
	// read or manage an account's apps (task 11.4).
	AccountsGRPCAddr string `env:"USSD_ACCOUNTS_GRPC_ADDR,required"`
	// BillingGRPCAddr is billing's gRPC API: whether a released channel
	// still owes before its owner reclaims it (task 11.6).
	BillingGRPCAddr string `env:"USSD_BILLING_GRPC_ADDR,required"`
	// LedgerGRPCAddr is the ledger's gRPC API: each live session's hold
	// and capture, the USSD wallet's level and state (task 11.7).
	LedgerGRPCAddr string `env:"USSD_LEDGER_GRPC_ADDR,required"`
	// HoldShare bounds a session's rate and hold together: a ledger
	// slower ends the session charging_failed, paged (task 11.7). Less
	// than every network's budget.
	HoldShare time.Duration `env:"USSD_HOLD_SHARE" envDefault:"1s"`
	// LowBalanceInterval is how often each tenant's low-balance level is
	// looked at (set once a day; task 11.7).
	LowBalanceInterval time.Duration `env:"USSD_LOW_BALANCE_INTERVAL" envDefault:"1h"`
	HTTPAddr           string        `env:"USSD_HTTP_ADDR" envDefault:":8090"`
	PacksDir           string        `env:"USSD_PACKS_DIR" envDefault:"packs"`
	// Country is the pack the gateways serve.
	Country string `env:"USSD_COUNTRY" envDefault:"KE"`
	// NumberHashKey keys the number's hash in events (base64, 32 bytes or
	// more).
	NumberHashKey string `env:"USSD_NUMBER_HASH_KEY,required"`
	// SecretsKMSKey seals and opens apps' signing secrets (base64 of 32
	// bytes; LocalKMS until a cloud KMS is chosen).
	SecretsKMSKey string `env:"USSD_SECRETS_KMS_KEY,required"`
	// The VASPRO USSD gateway's authentication (task 11.2): up to two
	// secrets (rotation) and/or source CIDRs; one at least.
	VASPROSecrets []string `env:"USSD_GATEWAY_VASPRO_SECRETS" envSeparator:","`
	VASPROCIDRs   []string `env:"USSD_GATEWAY_VASPRO_CIDRS" envSeparator:","`
	// AllowInsecureURLs lets apps' URLs be plain http and private
	// addresses: development only.
	AllowInsecureURLs bool `env:"USSD_ALLOW_INSECURE_URLS"`
	// SweepInterval is how often timed-out sessions are ended and ended
	// ones recorded; Grace how long a session outlives its timeout in
	// Redis for that (more than SweepInterval).
	SweepInterval time.Duration `env:"USSD_SWEEP_INTERVAL" envDefault:"5s"`
	Grace         time.Duration `env:"USSD_SESSION_GRACE" envDefault:"10m"`
	// ReconcileInterval is how often the blocked codes are rebuilt from
	// the database (task 11.6), so a missed event can't leave a code
	// wrongly serving or wrongly blocked; StreamRetry how long to wait
	// for a producer's stream before consuming it again.
	ReconcileInterval time.Duration `env:"USSD_BLOCKED_RECONCILE_INTERVAL" envDefault:"2m"`
	StreamRetry       time.Duration `env:"USSD_STREAM_RETRY" envDefault:"5s"`
}

// Dead-letter subjects: an application's or billing's event that
// couldn't change a code (a dedicated code's label that can't be read, a
// code already registered on its network), after its retries or at once;
// monitoring (Phase 16) alerts on them.
const (
	applicationsDeadLetter = "ussd.dead_letter.applications"
	billingDeadLetter      = "ussd.dead_letter.billing"
)

// minNumberKey is the number hash key's shortest length, in bytes.
const minNumberKey = 32

// Service wires ussd's dependencies together and runs them.
type Service struct {
	cfg      Config
	pool     *db.Pool
	bus      *bus.Bus
	app      *app.Service
	apps     *app.Apps
	sim      *app.Simulator
	gateways map[string]api.GatewayRoute
}

// New builds a Service from already-connected dependencies. It refuses a
// pack gateway with neither a secret nor CIDRs (the route would be open),
// a missing or short key, and a country without USSD.
func New(cfg Config, pool *db.Pool, b *bus.Bus, c *cache.Cache) (*Service, error) {
	if cfg.ReconcileInterval <= 0 || cfg.StreamRetry <= 0 {
		return nil, errors.New("ussd: USSD_BLOCKED_RECONCILE_INTERVAL and USSD_STREAM_RETRY must be more than 0")
	}
	if cfg.LowBalanceInterval <= 0 {
		return nil, errors.New("ussd: USSD_LOW_BALANCE_INTERVAL must be more than 0")
	}
	if cfg.SweepInterval <= 0 || cfg.Grace <= cfg.SweepInterval {
		return nil, errors.New("ussd: USSD_SWEEP_INTERVAL must be more than 0 and USSD_SESSION_GRACE more than it")
	}
	pack, err := packs.Load(filepath.Join(cfg.PacksDir, "schema.json"), filepath.Join(cfg.PacksDir, strings.ToLower(cfg.Country), "pack.yaml"))
	if err != nil {
		return nil, fmt.Errorf("ussd: the %s pack: %w", cfg.Country, err)
	}
	if pack.USSD == nil {
		return nil, fmt.Errorf("ussd: the %s pack has no ussd block", cfg.Country)
	}
	numberKey, err := base64.StdEncoding.DecodeString(cfg.NumberHashKey)
	if err != nil || len(numberKey) < minNumberKey {
		return nil, fmt.Errorf("ussd: USSD_NUMBER_HASH_KEY must be base64 of %d bytes or more", minNumberKey)
	}
	kmsKey, err := base64.StdEncoding.DecodeString(cfg.SecretsKMSKey)
	if err != nil || len(kmsKey) != 32 {
		return nil, errors.New("ussd: USSD_SECRETS_KMS_KEY must be base64 of 32 bytes")
	}
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.SecretKeyID: kmsKey})
	if err != nil {
		return nil, fmt.Errorf("ussd: %w", err)
	}
	gateways, err := gatewayRoutes(cfg, pack.USSD)
	if err != nil {
		return nil, err
	}
	metrics, err := app.NewOTelMetrics()
	if err != nil {
		return nil, err
	}
	if cfg.AllowInsecureURLs {
		slog.Warn("ussd: USSD_ALLOW_INSECURE_URLS is on: apps' URLs may be plain http and private addresses; development only")
	}
	accounts, err := adapters.DialAccounts(cfg.AccountsGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("ussd: %w", err)
	}
	billing, err := adapters.DialBilling(cfg.BillingGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("ussd: %w", err)
	}
	for name, n := range pack.USSD.Networks {
		if cfg.HoldShare <= 0 || cfg.HoldShare >= n.ResponseBudget {
			return nil, fmt.Errorf("ussd: USSD_HOLD_SHARE must be more than 0 and less than %s's budget (%s)", name, n.ResponseBudget)
		}
	}
	ledger, err := adapters.DialLedger(cfg.LedgerGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("ussd: %w", err)
	}
	clk := clock.Real{}
	envelope := vascrypto.NewEnvelope(kms)
	a := &app.Service{
		Pool: pool, Apps: adapters.NewClientURLs(egress.Config{AllowInsecure: cfg.AllowInsecureURLs}, clk),
		Charger: &app.LedgerCharger{Ledger: ledger, Pack: pack, Clock: clk, Share: cfg.HoldShare, Metrics: metrics, Log: slog.Default()},
		Secrets: envelope, Clock: clk, Pack: pack, Metrics: metrics, NumberKey: numberKey,
		Grace: cfg.Grace, Log: slog.Default(),
	}
	apps := &app.Apps{Pool: pool, Accounts: accounts, Secrets: envelope, Clock: clk, Pack: pack,
		AllowInsecureURLs: cfg.AllowInsecureURLs, Log: slog.Default(), Billing: billing, Grace: cfg.Grace, Ledger: ledger}
	// The handset simulator (task 11.8): the country's reserved test
	// numbers, and its limits in Redis.
	sandbox, err := packs.LoadSandbox(filepath.Join(cfg.PacksDir, "sandbox.schema.json"), filepath.Join(cfg.PacksDir, strings.ToLower(cfg.Country), "sandbox.yaml"))
	if err != nil {
		return nil, fmt.Errorf("ussd: the simulator's reserved numbers: %w", err)
	}
	sim := &app.Simulator{Service: a, Apps: apps, Sandbox: sandbox}
	if c != nil {
		a.Sessions = adapters.NewRedisSessions(c)
		blocked := adapters.NewRedisBlockedCodes(c)
		a.Blocked, apps.Blocked = blocked, blocked
		sim.Limits = adapters.NewRedisSimLimits(c)
	}
	return &Service{cfg: cfg, pool: pool, bus: b, app: a, apps: apps, sim: sim, gateways: gateways}, nil
}

// gatewayRoutes builds each pack gateway's adapter and authentication.
func gatewayRoutes(cfg Config, u *packs.USSD) (map[string]api.GatewayRoute, error) {
	auths := map[string]struct{ secrets, cidrs []string }{
		"vaspro": {cfg.VASPROSecrets, cfg.VASPROCIDRs},
	}
	out := map[string]api.GatewayRoute{}
	for name := range u.Gateways {
		gw, err := adapters.NewGateway(name, u)
		if err != nil {
			return nil, err
		}
		a := auths[name]
		var prefixes []netip.Prefix
		for _, c := range a.cidrs {
			p, err := netip.ParsePrefix(c)
			if err != nil {
				addr, aerr := netip.ParseAddr(c)
				if aerr != nil {
					return nil, fmt.Errorf("ussd: gateway %s: %q isn't a CIDR or an address", name, c)
				}
				p = netip.PrefixFrom(addr, addr.BitLen())
			}
			prefixes = append(prefixes, p)
		}
		auth, err := adapters.NewGatewayAuth(name, adapters.GatewayAuthConfig{Secrets: a.secrets, CIDRs: prefixes})
		if err != nil {
			return nil, err
		}
		out[name] = api.GatewayRoute{Adapter: gw, Auth: auth}
	}
	return out, nil
}

// Bootstrap builds a Service from the environment, the way cmd/ussd runs
// it.
func Bootstrap(ctx context.Context) (*Service, error) {
	cfg := config.MustLoad[Config]()
	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("ussd: connecting to database: %w", err)
	}
	b, err := bus.Connect(ctx, cfg.NATSURL)
	if err != nil {
		return nil, fmt.Errorf("ussd: connecting to nats: %w", err)
	}
	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("ussd: USSD_REDIS_URL: %w", err)
	}
	return New(cfg, pool, b, cache.New(opts))
}

func relaySubject(eventType string) string { return "ussd." + eventType }

// Run starts the HTTP server, the outbox relay and the session sweep, and
// blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	if err := s.bus.EnsureStream(ctx, "USSD_EVENTS", []string{"ussd.>"}); err != nil {
		return fmt.Errorf("ussd: ensuring stream: %w", err)
	}
	relay := outbox.NewRelay(s.pool, s.bus, relaySubject)
	relayDone := every(ctx, 500*time.Millisecond, func(ctx context.Context) { _, _ = relay.RelayOnce(ctx) })
	sweepDone := every(ctx, s.cfg.SweepInterval, func(ctx context.Context) {
		if _, err := s.app.Sweep(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "ussd: the session sweep failed", "error", err)
		}
	})
	reconcile := func(ctx context.Context) {
		if err := s.apps.ReconcileBlocked(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "ussd: rebuilding the blocked codes failed", "error", err)
		}
	}
	reconcile(ctx) // at startup, before the first step
	reconcileDone := every(ctx, s.cfg.ReconcileInterval, reconcile)
	levels := func(ctx context.Context) {
		if _, err := s.apps.SetLowBalanceLevels(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "ussd: setting low-balance levels failed; tried next run", "error", err)
		}
	}
	levels(ctx)
	levelsDone := every(ctx, s.cfg.LowBalanceInterval, levels)
	for _, c := range []consumer{
		{"APPLICATIONS_EVENTS", "ussd-applications", "applications.application.status_changed", applicationsDeadLetter, s.apps.HandleApplicationEvent},
		{"BILLING_EVENTS", "ussd-billing", "billing.asset.>", billingDeadLetter, s.apps.HandleBillingEvent},
	} {
		go s.consume(ctx, c)
	}

	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("ussd: listening on %s: %w", s.cfg.HTTPAddr, err)
	}
	rtr := api.Routes(api.Server{
		GatewayHandler: &api.GatewayHandler{Service: s.app, Gateways: s.gateways, Log: slog.Default()},
		AppsHandler:    &api.AppsHandler{Apps: s.apps, Simulator: s.sim, Log: slog.Default()},
	}, slog.Default(), idempotency.NewPostgresStore(s.pool),
		[]httpx.Check{func(ctx context.Context) error { return s.pool.Ping(ctx) }}...)
	srv := &http.Server{Handler: rtr, ReadHeaderTimeout: 5 * time.Second}
	err = server.Serve(ctx, srv, ln, 10*time.Second)
	<-relayDone
	<-sweepDone
	<-reconcileDone
	<-levelsDone
	return err
}

// consumer is one producer's stream ussd reads (task 11.6).
type consumer struct {
	stream, durable, filter, deadLetter string
	handle                              func(ctx context.Context, data []byte) error
}

// consume reads one stream once it exists, retrying until then. What
// can't be applied is retried, then dead-lettered; what never will be
// is dead-lettered at once (bus.ErrDeadLetter).
func (s *Service) consume(ctx context.Context, c consumer) {
	for {
		cc, err := s.bus.Consume(ctx, bus.ConsumeConfig{
			Stream: c.stream, Durable: c.durable, FilterSubject: c.filter,
			AckWait: 30 * time.Second, MaxDeliver: 10, DeadLetterSubject: c.deadLetter,
		}, c.handle)
		if err == nil {
			<-ctx.Done()
			cc.Stop()
			return
		}
		slog.WarnContext(ctx, "ussd: can't consume a stream yet; retrying", "stream", c.stream, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.StreamRetry):
		}
	}
}

// every runs fn each interval until ctx is cancelled; the channel closes
// when it has stopped.
func every(ctx context.Context, interval time.Duration, fn func(context.Context)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				fn(ctx)
			}
		}
	}()
	return done
}
