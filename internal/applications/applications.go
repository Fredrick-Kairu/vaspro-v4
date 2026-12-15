// Package applications is the applications service: sender IDs,
// shortcodes and dedicated USSD codes applied for, tracked per network,
// approved, paid for and billed (data model §13, system design §7).
// Wiring only; rules live in domain/, use cases in app/.
package applications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/config"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/mail"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/server"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
)

// Config is applications' process configuration (platform/config.Load).
//
// DatabaseURL's role must be granted applications_service and must not
// own the applications tables (migration 20261208090000); its
// search_path must resolve unqualified names to the applications schema.
// HTTPAddr serves the API (docs/api/applications.yaml) and the health
// checks; it trusts the caller the gateway forwards, so it must be
// reachable only from the gateway.
type Config struct {
	DatabaseURL string `env:"APPLICATIONS_DATABASE_URL,required"`
	NATSURL     string `env:"APPLICATIONS_NATS_URL,required"`
	HTTPAddr    string `env:"APPLICATIONS_HTTP_ADDR" envDefault:":8089"`
	// AccountsGRPCAddr is dialled lazily: access checks, the account's
	// tier and its documents (task 10.2).
	AccountsGRPCAddr string `env:"APPLICATIONS_ACCOUNTS_GRPC_ADDR,required"`
	// IdentityGRPCAddr is dialled lazily: staff and step-up for the ops
	// tickets (task 10.4).
	IdentityGRPCAddr string `env:"APPLICATIONS_IDENTITY_GRPC_ADDR,required"`
	// BillingGRPCAddr is dialled lazily: an approved code's setup fee
	// invoice and a lapse's credit note (task 10.5).
	BillingGRPCAddr string `env:"APPLICATIONS_BILLING_GRPC_ADDR,required"`
	// PaymentInterval is how often each replica invoices approved codes and
	// lapses ended payment windows; StreamRetry how long it waits for
	// billing's stream to exist.
	PaymentInterval time.Duration `env:"APPLICATIONS_PAYMENT_INTERVAL" envDefault:"30s"`
	StreamRetry     time.Duration `env:"APPLICATIONS_STREAM_RETRY" envDefault:"5s"`
	// SLAInterval is how often each replica sweeps staff's SLA timers;
	// SandboxInterval how often it takes sandbox items' steps, each once
	// it has waited SandboxDelay (data model §13).
	SLAInterval     time.Duration `env:"APPLICATIONS_SLA_INTERVAL" envDefault:"1m"`
	SandboxInterval time.Duration `env:"APPLICATIONS_SANDBOX_INTERVAL" envDefault:"1s"`
	SandboxDelay    time.Duration `env:"APPLICATIONS_SANDBOX_DELAY" envDefault:"5s"`
	// SMTPAddr and EmailFrom send the status emails (task 10.6); each
	// links to the application at DashboardURL (the dashboard's base URL,
	// no trailing slash). NotifyInterval is how often each replica sends
	// the emails that are due.
	SMTPAddr  string `env:"APPLICATIONS_SMTP_ADDR,required"`
	EmailFrom string `env:"APPLICATIONS_EMAIL_FROM,required"`
	// SMTPUsername and SMTPPassword log in to the relay, both or
	// neither; SMTPTLS is none (Mailpit), starttls (port 587) or
	// implicit (port 465), and a login needs one of the last two.
	SMTPUsername   string        `env:"APPLICATIONS_SMTP_USERNAME"`
	SMTPPassword   string        `env:"APPLICATIONS_SMTP_PASSWORD"`
	SMTPTLS        string        `env:"APPLICATIONS_SMTP_TLS" envDefault:"none"`
	DashboardURL   string        `env:"APPLICATIONS_DASHBOARD_URL,required"`
	NotifyInterval time.Duration `env:"APPLICATIONS_NOTIFY_INTERVAL" envDefault:"30s"`
	// RenewalInterval is how often each replica gives renewal notices and
	// expires unrenewed networks (task 10.7a).
	RenewalInterval time.Duration `env:"APPLICATIONS_RENEWAL_INTERVAL" envDefault:"1h"`
	// PacksDir holds packs/<cc>/pack.yaml: each country's applications
	// block.
	PacksDir string `env:"APPLICATIONS_PACKS_DIR" envDefault:"packs"`
}

// Clients are the outside services applications calls.
type Clients struct {
	Accounts adapters.Accounts
	Identity adapters.Identity
	Billing  adapters.Billing
	Mailer   adapters.Mailer
}

// Service wires applications' dependencies together and runs them.
type Service struct {
	cfg  Config
	pool *db.Pool
	bus  *bus.Bus
	app  *app.Service
}

// routesFor are the routing tables the packs' networks are checked
// against: an application names networks messaging can route to.
var routesFor = map[string]func() (routing.Table, error){"KE": routing.KE}

// New builds a Service from already-connected dependencies. No packs, or
// a pack's applications naming a network its routing table doesn't know,
// is an error.
func New(cfg Config, pool *db.Pool, b *bus.Bus, c Clients) (*Service, error) {
	loaded, err := loadPacks(cfg.PacksDir)
	if err != nil {
		return nil, err
	}
	if len(loaded) == 0 {
		return nil, errors.New("applications: no packs loaded; APPLICATIONS_PACKS_DIR must hold packs/<cc>/pack.yaml")
	}
	if err := checkNetworks(loaded); err != nil {
		return nil, err
	}
	if cfg.SLAInterval <= 0 || cfg.SandboxInterval <= 0 || cfg.SandboxDelay <= 0 || cfg.PaymentInterval <= 0 {
		return nil, errors.New("applications: APPLICATIONS_SLA_INTERVAL, _SANDBOX_INTERVAL, _SANDBOX_DELAY and _PAYMENT_INTERVAL must be more than 0")
	}
	if cfg.NotifyInterval <= 0 || cfg.RenewalInterval <= 0 {
		return nil, errors.New("applications: APPLICATIONS_NOTIFY_INTERVAL and _RENEWAL_INTERVAL must be more than 0")
	}
	if err := checkDashboardURL(cfg.DashboardURL); err != nil {
		return nil, err
	}
	if cfg.StreamRetry <= 0 {
		cfg.StreamRetry = 5 * time.Second
	}
	a := app.New(app.Deps{Pool: pool, Clock: clock.Real{}, Packs: loaded, Accounts: c.Accounts, Identity: c.Identity, Billing: c.Billing,
		Mailer: c.Mailer, DashboardURL: cfg.DashboardURL, SandboxDelay: cfg.SandboxDelay, Logger: slog.Default()})
	return &Service{cfg: cfg, pool: pool, bus: b, app: a}, nil
}

// checkDashboardURL refuses a dashboard URL the emails can't link to: it
// must be absolute http(s), with no trailing slash.
func checkDashboardURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.HasSuffix(raw, "/") {
		return fmt.Errorf("applications: APPLICATIONS_DASHBOARD_URL %q must be an absolute http(s) URL with no trailing slash", raw)
	}
	return nil
}

// checkNetworks refuses a pack whose applications name a network its
// country's routing table doesn't have (placeholders count: an operator
// is applied to before messaging can send through it).
func checkNetworks(loaded map[string]*packs.Pack) error {
	for code, p := range loaded {
		if p.Applications == nil {
			continue
		}
		table, ok := routesFor[code]
		if !ok {
			return fmt.Errorf("applications: %s takes applications but has no routing table", code)
		}
		routes, err := table()
		if err != nil {
			return fmt.Errorf("applications: %s's routing table: %w", code, err)
		}
		for kind, k := range p.Applications.Kinds {
			for _, n := range k.Networks {
				if !routes.Has(msisdn.Network(n)) {
					return fmt.Errorf("applications: %s's %s applications name %s, which routing doesn't know", code, kind, n)
				}
			}
		}
	}
	return nil
}

// Bootstrap builds a Service from the environment, the way
// cmd/applications and cmd/vaspro-all run it.
func Bootstrap(ctx context.Context) (*Service, error) {
	cfg := config.MustLoad[Config]()
	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("applications: connecting to database: %w", err)
	}
	b, err := bus.Connect(ctx, cfg.NATSURL)
	if err != nil {
		return nil, fmt.Errorf("applications: connecting to nats: %w", err)
	}
	accounts, err := adapters.DialAccounts(cfg.AccountsGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("applications: %w", err)
	}
	identity, err := adapters.DialIdentity(cfg.IdentityGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("applications: %w", err)
	}
	billing, err := adapters.DialBilling(cfg.BillingGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("applications: %w", err)
	}
	smtpSender, err := mail.New(cfg.smtp())
	if err != nil {
		return nil, fmt.Errorf("applications: APPLICATIONS_SMTP_*: %w", err)
	}
	return New(cfg, pool, b, Clients{Accounts: accounts, Identity: identity, Billing: billing,
		Mailer: adapters.NewSMTPMailer(smtpSender, cfg.EmailFrom)})
}

func loadPacks(dir string) (map[string]*packs.Pack, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*", "pack.yaml"))
	if err != nil {
		return nil, fmt.Errorf("applications: finding packs: %w", err)
	}
	out := make(map[string]*packs.Pack, len(paths))
	for _, path := range paths {
		p, err := packs.Load(filepath.Join(dir, "schema.json"), path)
		if err != nil {
			return nil, fmt.Errorf("applications: %w", err)
		}
		out[p.CountryCode] = p
	}
	return out, nil
}

func relaySubject(eventType string) string { return "applications." + eventType }

// Run starts the HTTP server, the outbox relay, the SLA, sandbox,
// payment, notification and renewal sweeps and billing's events, and blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	if err := s.bus.EnsureStream(ctx, "APPLICATIONS_EVENTS", []string{"applications.>"}); err != nil {
		return fmt.Errorf("applications: ensuring stream: %w", err)
	}
	relay := outbox.NewRelay(s.pool, s.bus, relaySubject)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = relay.RelayOnce(ctx)
			}
		}
	}()

	slaDone := every(ctx, s.cfg.SLAInterval, func(ctx context.Context) {
		if _, _, err := s.app.RunSLA(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "applications: the SLA sweep failed", "error", err)
		}
	})
	sandboxDone := every(ctx, s.cfg.SandboxInterval, func(ctx context.Context) {
		if _, err := s.app.RunSandbox(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "applications: the sandbox sweep failed", "error", err)
		}
	})
	paymentDone := every(ctx, s.cfg.PaymentInterval, func(ctx context.Context) {
		if _, err := s.app.RunPayments(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "applications: the payment sweep failed", "error", err)
		}
	})
	notifyDone := every(ctx, s.cfg.NotifyInterval, func(ctx context.Context) {
		if _, err := s.app.RunNotifications(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "applications: the notification sweep failed", "error", err)
		}
	})
	renewalDone := every(ctx, s.cfg.RenewalInterval, func(ctx context.Context) {
		if _, _, err := s.app.RunRenewals(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "applications: the renewal sweep failed", "error", err)
		}
	})
	var consumers []<-chan struct{}
	for _, c := range []struct{ durable, filter string }{
		{"applications-invoices", "billing.invoice.>"},
		{"applications-assets", "billing.asset.>"},
	} {
		consumers = append(consumers, s.consume(ctx, c.durable, c.filter))
	}

	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("applications: listening on %s: %w", s.cfg.HTTPAddr, err)
	}
	rtr := api.Routes(api.NewHandlers(s.app), slog.Default(), []httpx.Check{
		func(ctx context.Context) error { return s.pool.Ping(ctx) },
	}, idempotency.NewPostgresStore(s.pool))
	srv := &http.Server{Handler: rtr, ReadHeaderTimeout: 5 * time.Second}
	err = server.Serve(ctx, srv, ln, 10*time.Second)
	<-relayDone
	<-slaDone
	<-sandboxDone
	<-paymentDone
	<-notifyDone
	<-renewalDone
	for _, c := range consumers {
		<-c
	}
	return err
}

// consume reads billing's events from BILLING_EVENTS once it exists,
// retrying until then; what can't be applied is retried, then
// dead-lettered.
func (s *Service) consume(ctx context.Context, durable, filter string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			cc, err := s.bus.Consume(ctx, bus.ConsumeConfig{Stream: "BILLING_EVENTS", Durable: durable, FilterSubject: filter,
				AckWait: 30 * time.Second, MaxDeliver: 10, DeadLetterSubject: "applications.dead_letter.billing"}, s.app.HandleBillingEvent)
			if err == nil {
				<-ctx.Done()
				cc.Stop()
				return
			}
			slog.WarnContext(ctx, "applications: can't consume billing's events yet; retrying", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.cfg.StreamRetry):
			}
		}
	}()
	return done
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

// smtp is the relay that SMTP* configure.
func (c Config) smtp() mail.Config {
	return mail.Config{Addr: c.SMTPAddr, Username: c.SMTPUsername, Password: c.SMTPPassword, TLS: mail.TLSMode(c.SMTPTLS)}
}
