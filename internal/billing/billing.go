// Package billing is the billing service: recurring charges as one
// invoice per client per cycle, usage invoices, dunning and eTIMS (data
// model §6, system design §11). Wiring only; rules live in domain/, use
// cases in app/.
package billing

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
	"time"

	gogrpc "google.golang.org/grpc"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/config"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/mail"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/objectstore"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/server"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	billinggrpc "github.com/Fredrick-Kairu/vaspro-v4/internal/billing/grpc"
)

// Config is billing's process configuration (platform/config.Load).
//
// DatabaseURL's role must be granted billing_service and must not own
// the billing tables (migration 20261203090000); its search_path must
// resolve unqualified names to the billing schema. HTTPAddr serves the
// API (docs/api/billing.yaml) and the health checks; like the ledger's,
// it trusts the user the gateway forwards, so it must be reachable only
// from the gateway.
type Config struct {
	DatabaseURL string `env:"BILLING_DATABASE_URL,required"`
	NATSURL     string `env:"BILLING_NATS_URL,required"`
	HTTPAddr    string `env:"BILLING_HTTP_ADDR" envDefault:":8088"`
	// AccountsGRPCAddr and IdentityGRPCAddr are dialled lazily: access
	// checks, account details, staff, step-up and users' emails (task
	// 9.2).
	AccountsGRPCAddr string `env:"BILLING_ACCOUNTS_GRPC_ADDR,required"`
	IdentityGRPCAddr string `env:"BILLING_IDENTITY_GRPC_ADDR,required"`
	// LedgerGRPCAddr takes invoices' postings (task 9.6), dialled lazily:
	// with the ledger down, invoices are still issued and the sweeper
	// posts them once it's back.
	LedgerGRPCAddr string `env:"BILLING_LEDGER_GRPC_ADDR,required"`
	// GRPCAddr serves the internal API (proto/billing/v1, task 9.7-2) to
	// payments' Pay now page; reachable only from VASPRO services.
	GRPCAddr string `env:"BILLING_GRPC_ADDR" envDefault:":9095"`
	// PayBaseURL is where Pay now links point: the gateway's public https
	// URL, which sends /pay/ to payments.
	PayBaseURL string `env:"BILLING_PAY_BASE_URL,required"`
	// DashboardURL is the dashboard's public https URL, for the top-up
	// link in wallet alert emails (task 11.7).
	DashboardURL string `env:"BILLING_DASHBOARD_URL,required"`
	// SMTPAddr (host:port) and EmailFrom send billing's emails: dunning's
	// reminders (task 9.8), invoices from 9.10. Plain SMTP, as identity's.
	SMTPAddr  string `env:"BILLING_SMTP_ADDR,required"`
	EmailFrom string `env:"BILLING_EMAIL_FROM,required"`
	// SMTPUsername and SMTPPassword log in to the relay, both or
	// neither; SMTPTLS is none (Mailpit), starttls (port 587) or
	// implicit (port 465), and a login needs one of the last two.
	SMTPUsername string `env:"BILLING_SMTP_USERNAME"`
	SMTPPassword string `env:"BILLING_SMTP_PASSWORD"`
	SMTPTLS      string `env:"BILLING_SMTP_TLS" envDefault:"none"`
	// ETIMSBaseURL is KRA's eTIMS OSCU API (task 9.10a), its sandbox on
	// staging; empty submits nothing, so a country whose pack says etims
	// has its invoices wait (and never delivered). ETIMSKMSKey seals the
	// devices' KRA keys (base64 of 32 bytes), required with the URL.
	ETIMSBaseURL  string        `env:"BILLING_ETIMS_BASE_URL"`
	ETIMSKMSKey   string        `env:"BILLING_ETIMS_KMS_KEY"`
	ETIMSInterval time.Duration `env:"BILLING_ETIMS_INTERVAL" envDefault:"1m"`
	ETIMSTimeout  time.Duration `env:"BILLING_ETIMS_TIMEOUT" envDefault:"30s"`

	// GotenbergURL renders documents as PDFs (task 9.10b); empty delivers
	// nothing, so invoices are never emailed or fall due. With it, object
	// storage keeps the PDFs, sealed with DocumentsKMSKey (base64 of 32
	// bytes), as tax records with no expiry.
	GotenbergURL           string        `env:"BILLING_GOTENBERG_URL"`
	ObjectStorageEndpoint  string        `env:"BILLING_OBJECT_STORAGE_ENDPOINT"`
	ObjectStorageAccessKey string        `env:"BILLING_OBJECT_STORAGE_ACCESS_KEY"`
	ObjectStorageSecretKey string        `env:"BILLING_OBJECT_STORAGE_SECRET_KEY"`
	ObjectStorageBucket    string        `env:"BILLING_OBJECT_STORAGE_BUCKET" envDefault:"billing-documents"`
	ObjectStorageUseTLS    bool          `env:"BILLING_OBJECT_STORAGE_USE_TLS"`
	ObjectStorageRegion    string        `env:"BILLING_OBJECT_STORAGE_REGION" envDefault:"us-east-1"`
	DocumentsKMSKey        string        `env:"BILLING_DOCUMENTS_KMS_KEY"`
	SellerName             string        `env:"BILLING_SELLER_NAME" envDefault:"VASPRO"`
	DeliveryInterval       time.Duration `env:"BILLING_DELIVERY_INTERVAL" envDefault:"1m"`
	// DunningInterval is how often dunning's sweep runs on each replica
	// (task 9.8); each step runs once whichever replica gets there.
	DunningInterval time.Duration `env:"BILLING_DUNNING_INTERVAL" envDefault:"5m"`
	// PostInterval is how often the sweeper posts what the ledger
	// hasn't got yet.
	PostInterval time.Duration `env:"BILLING_POST_INTERVAL" envDefault:"30s"`
	// StreamRetry is how long to wait for accounts' stream before trying
	// to consume it again.
	StreamRetry time.Duration `env:"BILLING_STREAM_RETRY" envDefault:"5s"`
	// PacksDir holds packs/<cc>/pack.yaml: VAT, the billing block.
	PacksDir string `env:"BILLING_PACKS_DIR" envDefault:"packs"`
	// RunAt is when the daily billing run starts, HH:MM UTC (OQ-45);
	// the default 21:30 is 00:30 in Nairobi. Each client is billed by its
	// own date, so a client's billing day is billed by the run that
	// starts once that day has begun in its zone.
	RunAt string `env:"BILLING_RUN_AT" envDefault:"21:30"`
}

const defaultRunAt = "21:30"

// Dead-letter subjects: a tenant.created that couldn't make a profile,
// an asset event that couldn't change the register, and a usage.posted
// that couldn't be accrued (task 9.5), and a Pay now payment that
// couldn't be recorded (9.7-2), after their
// retries; monitoring (Phase 16) alerts on them.
const (
	tenantsDeadLetter  = "billing.dead_letter.tenants"
	assetsDeadLetter   = "billing.dead_letter.assets"
	usageDeadLetter    = "billing.dead_letter.usage"
	paymentsDeadLetter = "billing.dead_letter.payments"
	// A wallet alert that couldn't be emailed (task 11.7).
	walletAlertsDeadLetter = "billing.dead_letter.wallet_alerts"
)

// Service wires billing's dependencies together and runs them.
type Service struct {
	cfg      Config
	pool     *db.Pool
	bus      *bus.Bus
	packs    map[string]*packs.Pack
	mailer   adapters.Mailer
	etims    adapters.ETIMS
	etimsErr error
	mailErr  error // a BILLING_SMTP_* that mail.New refused; Run fails on it
	// docs keeps the PDFs (task 9.10b); nil when delivery is off.
	docs        *objectstore.Store
	deliveryOn  bool
	deliveryErr error
	app         *app.Service
}

// Clients are billing's connections to other services.
type Clients struct {
	Accounts adapters.Accounts
	Identity adapters.Identity
	Ledger   adapters.Ledger
	// Mailer sends billing's emails; nil is SMTP to Config.SMTPAddr.
	Mailer adapters.Mailer
	// ETIMS is KRA's eTIMS; nil is OSCU at Config.ETIMSBaseURL.
	ETIMS adapters.ETIMS
	// PDF renders documents; nil is Gotenberg at Config.GotenbergURL.
	PDF adapters.PDFRenderer
}

// New builds the service from its parts.
func New(cfg Config, pool *db.Pool, b *bus.Bus, c Clients, loaded map[string]*packs.Pack) *Service {
	mailer, mailErr := c.Mailer, error(nil)
	if mailer == nil && cfg.SMTPAddr != "" {
		var smtpSender *mail.Sender
		if smtpSender, mailErr = mail.New(cfg.smtp()); mailErr == nil {
			mailer = adapters.NewSMTPMailer(smtpSender, cfg.EmailFrom)
		} else {
			mailErr = fmt.Errorf("billing: BILLING_SMTP_*: %w", mailErr)
		}
	}
	etims, kms, etimsErr := c.ETIMS, vascrypto.KMS(nil), error(nil)
	if cfg.ETIMSBaseURL != "" || c.ETIMS != nil {
		if kms, etimsErr = ETIMSKMS(cfg.ETIMSKMSKey); etimsErr == nil && etims == nil {
			etims, etimsErr = ETIMSAdapter(cfg.ETIMSBaseURL, cfg.ETIMSTimeout, loaded)
		}
	}
	svc := &Service{cfg: cfg, pool: pool, bus: b, packs: loaded, mailer: mailer, mailErr: mailErr, etims: etims, etimsErr: etimsErr}
	deps := app.Deps{Pool: pool, Clock: clock.Real{}, Packs: loaded, Accounts: c.Accounts, Identity: c.Identity, Ledger: c.Ledger,
		PayBaseURL: cfg.PayBaseURL, DashboardURL: cfg.DashboardURL, Mailer: mailer, ETIMS: etims, KMS: kms, SellerName: cfg.SellerName, Logger: slog.Default()}
	if cfg.GotenbergURL != "" || c.PDF != nil {
		svc.deliveryOn = true
		deps.PDF, deps.Documents, svc.docs, svc.deliveryErr = documents(cfg, c.PDF)
	}
	svc.app = app.New(deps)
	return svc
}

// documents are delivery's renderer and its sealed PDF storage (task
// 9.10b), from the settings.
func documents(cfg Config, pdf adapters.PDFRenderer) (adapters.PDFRenderer, app.DocumentStore, *objectstore.Store, error) {
	if pdf == nil {
		u, err := url.Parse(cfg.GotenbergURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, nil, nil, fmt.Errorf("billing: BILLING_GOTENBERG_URL %q isn't an http(s) URL", cfg.GotenbergURL)
		}
		pdf = adapters.NewGotenberg(cfg.GotenbergURL, &http.Client{Timeout: 60 * time.Second})
	}
	key, err := base64.StdEncoding.DecodeString(cfg.DocumentsKMSKey)
	if err != nil || len(key) != 32 {
		return nil, nil, nil, errors.New("billing: BILLING_DOCUMENTS_KMS_KEY must be base64 of 32 bytes")
	}
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.DocumentsKMSKeyID: key})
	if err != nil {
		return nil, nil, nil, err
	}
	if cfg.ObjectStorageEndpoint == "" {
		return nil, nil, nil, errors.New("billing: BILLING_OBJECT_STORAGE_ENDPOINT is required to deliver documents")
	}
	st, err := objectstore.New(objectstore.Config{Endpoint: cfg.ObjectStorageEndpoint, AccessKey: cfg.ObjectStorageAccessKey,
		SecretKey: cfg.ObjectStorageSecretKey, Bucket: cfg.ObjectStorageBucket, UseTLS: cfg.ObjectStorageUseTLS, Region: cfg.ObjectStorageRegion})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("billing: object storage: %w", err)
	}
	return pdf, adapters.Documents{Store: st, Seal: vascrypto.NewEnvelope(kms), KeyID: app.DocumentsKMSKeyID}, st, nil
}

// ETIMSKMS is the KMS that seals eTIMS devices' KRA keys (task 9.10a).
func ETIMSKMS(keyB64 string) (vascrypto.KMS, error) {
	key, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil || len(key) != 32 {
		return nil, errors.New("billing: BILLING_ETIMS_KMS_KEY must be base64 of 32 bytes")
	}
	return vascrypto.NewLocalKMS(map[string][]byte{app.ETIMSKMSKeyID: key})
}

// ETIMSAdapter is KRA's OSCU API at base, in the zone of the country
// whose pack uses eTIMS (Kenya's).
func ETIMSAdapter(base string, timeout time.Duration, loaded map[string]*packs.Pack) (*adapters.OSCU, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("billing: BILLING_ETIMS_BASE_URL %q isn't an http(s) URL", base)
	}
	loc := time.UTC
	for _, p := range loaded {
		if p.Billing != nil && p.Billing.ETIMS {
			if loc, err = time.LoadLocation(p.Timezone); err != nil {
				return nil, fmt.Errorf("billing: %s's time zone: %w", p.CountryCode, err)
			}
		}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return adapters.NewOSCU(base, &http.Client{Timeout: timeout}, loc), nil
}

// LoadPacks loads the country packs billing uses (the ops CLI too).
func LoadPacks(dir string) (map[string]*packs.Pack, error) { return loadPacks(dir) }

// Bootstrap loads the configuration and connects billing's dependencies.
func Bootstrap(ctx context.Context) (*Service, error) {
	cfg := config.MustLoad[Config]()
	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("billing: connecting to database: %w", err)
	}
	b, err := bus.Connect(ctx, cfg.NATSURL)
	if err != nil {
		return nil, fmt.Errorf("billing: connecting to nats: %w", err)
	}
	accounts, err := adapters.DialAccounts(cfg.AccountsGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("billing: %w", err)
	}
	identity, err := adapters.DialIdentity(cfg.IdentityGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("billing: %w", err)
	}
	ledger, err := adapters.DialLedger(cfg.LedgerGRPCAddr)
	if err != nil {
		return nil, fmt.Errorf("billing: %w", err)
	}
	loaded, err := loadPacks(cfg.PacksDir)
	if err != nil {
		return nil, err
	}
	return New(cfg, pool, b, Clients{Accounts: accounts, Identity: identity, Ledger: ledger}, loaded), nil
}

// loadPacks loads every <dir>/<cc>/pack.yaml against <dir>/schema.json.
func loadPacks(dir string) (map[string]*packs.Pack, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*", "pack.yaml"))
	if err != nil {
		return nil, fmt.Errorf("billing: finding packs: %w", err)
	}
	out := make(map[string]*packs.Pack, len(paths))
	for _, path := range paths {
		p, err := packs.Load(filepath.Join(dir, "schema.json"), path)
		if err != nil {
			return nil, fmt.Errorf("billing: %w", err)
		}
		out[p.CountryCode] = p
	}
	return out, nil
}

func relaySubject(eventType string) string { return "billing." + eventType }

// Run starts the HTTP server, the outbox relay and the daily billing
// run, and blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	runAt := s.cfg.RunAt
	if runAt == "" {
		runAt = defaultRunAt
	}
	at, err := domain.ParseRunAt(runAt)
	if err != nil {
		return fmt.Errorf("billing: BILLING_RUN_AT: %w", err)
	}
	if u, err := url.Parse(s.cfg.PayBaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("billing: BILLING_PAY_BASE_URL must be the gateway's public https URL")
	}
	if u, err := url.Parse(s.cfg.DashboardURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("billing: BILLING_DASHBOARD_URL must be the dashboard's public https URL")
	}
	if len(s.packs) == 0 {
		return errors.New("billing: no packs loaded; BILLING_PACKS_DIR must hold packs/<cc>/pack.yaml")
	}
	if s.mailErr != nil {
		return s.mailErr
	}
	if s.mailer == nil {
		return errors.New("billing: BILLING_SMTP_ADDR and BILLING_EMAIL_FROM are required for dunning's reminders")
	}
	if s.etimsErr != nil {
		return s.etimsErr
	}
	if s.deliveryErr != nil {
		return s.deliveryErr
	}
	if !s.deliveryOn {
		slog.WarnContext(ctx, "billing: BILLING_GOTENBERG_URL isn't set; no invoice is delivered, so none falls due")
	}
	if s.docs != nil {
		if err := s.docs.EnsureBucket(ctx); err != nil {
			return fmt.Errorf("billing: the documents bucket: %w", err)
		}
	}
	if s.etims == nil {
		for code, p := range s.packs {
			if p.Billing != nil && p.Billing.ETIMS {
				slog.WarnContext(ctx, "billing: BILLING_ETIMS_BASE_URL isn't set; this country's invoices wait for eTIMS", "country", code)
			}
		}
	}
	// Each pack's number series (OQ-48); a series already there keeps its
	// next number.
	if err := s.app.SyncNumberSeries(ctx); err != nil {
		return fmt.Errorf("billing: %w", err)
	}
	if err := s.bus.EnsureStream(ctx, "BILLING_EVENTS", []string{"billing.>"}); err != nil {
		return fmt.Errorf("billing: ensuring stream: %w", err)
	}

	// Billing waits for the producers' streams rather than creating them.
	consumers := []consumer{
		{"ACCOUNTS_EVENTS", "billing-tenants", "accounts.tenant.created", tenantsDeadLetter, s.app.HandleTenantCreated},
		{"APPLICATIONS_EVENTS", "billing-assets", "applications.billable_asset.>", assetsDeadLetter, s.app.HandleAssetEvent},
		{"USSD_EVENTS", "billing-assets", "ussd.billable_asset.>", assetsDeadLetter, s.app.HandleAssetEvent},
		{"LEDGER_EVENTS", "billing-usage", "ledger.usage.posted", usageDeadLetter, s.app.HandleUsagePosted},
		{"PAYMENTS_EVENTS", "billing-payments", "payments.invoice_payment.posted", paymentsDeadLetter, s.app.HandleInvoicePaymentPosted},
		{"LEDGER_EVENTS", "billing-wallet-low", "ledger.wallet.low_balance", walletAlertsDeadLetter, s.app.HandleWalletAlert},
		{"LEDGER_EVENTS", "billing-wallet-empty", "ledger.wallet.empty", walletAlertsDeadLetter, s.app.HandleWalletAlert},
	}
	var consuming sync.WaitGroup
	for _, c := range consumers {
		consuming.Add(1)
		go func() {
			defer consuming.Done()
			s.consume(ctx, c)
		}()
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		s.billDaily(ctx, at)
	}()
	postDone := make(chan struct{})
	go func() {
		defer close(postDone)
		s.postEvery(ctx)
	}()
	dunDone := make(chan struct{})
	go func() {
		defer close(dunDone)
		s.dunEvery(ctx)
	}()
	etimsDone := make(chan struct{})
	go func() {
		defer close(etimsDone)
		if s.etims != nil {
			s.submitEvery(ctx)
		}
	}()
	deliverDone := make(chan struct{})
	go func() {
		defer close(deliverDone)
		if s.deliveryOn {
			s.deliverEvery(ctx)
		}
	}()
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

	grpcAddr := s.cfg.GRPCAddr
	if grpcAddr == "" {
		grpcAddr = ":9095"
	}
	grpcLn, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("billing: listening for gRPC on %s: %w", grpcAddr, err)
	}
	grpcSrv := gogrpc.NewServer()
	billinggrpc.Register(grpcSrv, s.app, slog.Default())
	go func() { _ = grpcSrv.Serve(grpcLn) }()
	defer grpcSrv.GracefulStop()

	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("billing: listening on %s: %w", s.cfg.HTTPAddr, err)
	}
	rtr := api.Routes(api.NewHandlers(s.app), slog.Default(), []httpx.Check{
		func(ctx context.Context) error { return s.pool.Ping(ctx) },
	}, idempotency.NewPostgresStore(s.pool))
	srv := &http.Server{Handler: rtr, ReadHeaderTimeout: 5 * time.Second}
	err = server.Serve(ctx, srv, ln, 10*time.Second)
	<-relayDone
	<-runDone
	<-postDone
	<-dunDone
	<-etimsDone
	<-deliverDone
	consuming.Wait()
	return err
}

// consumer is one stream billing reads: accounts' tenant.created for
// profiles (OQ-45), Applications' and USSD's asset events for the
// register (OQ-50).
type consumer struct {
	stream, durable, filter, deadLetter string
	handle                              func(ctx context.Context, data []byte) error
}

// consume reads one stream once it exists, retrying until then. What
// can't be applied is retried, then dead-lettered.
func (s *Service) consume(ctx context.Context, c consumer) {
	retry := s.cfg.StreamRetry
	if retry <= 0 {
		retry = 5 * time.Second
	}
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
		slog.WarnContext(ctx, "billing: can't consume a stream yet; retrying", "stream", c.stream, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// postEvery runs the posting sweeper (task 9.6), then auto-pay (9.7):
// every replica sweeps,
// and the ledger's keys make a posting twice a replay.
func (s *Service) postEvery(ctx context.Context) {
	interval := s.cfg.PostInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := s.app.PostInvoices(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "billing: posting invoices to the ledger failed; retrying", "posted", n, "error", err)
			}
			if n, err := s.app.AutoPayInvoices(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "billing: auto-pay failed; retrying", "paid", n, "error", err)
			}
		}
	}
}

// submitEvery runs eTIMS's sweep (task 9.10a) on every replica.
func (s *Service) submitEvery(ctx context.Context) {
	interval := s.cfg.ETIMSInterval
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if sum, err := s.app.SubmitETIMS(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "billing: eTIMS submissions failed; retrying", "accepted", sum.Accepted, "error", err)
			}
		}
	}
}

// deliverEvery runs delivery's sweep (task 9.10b) on every replica.
func (s *Service) deliverEvery(ctx context.Context) {
	interval := s.cfg.DeliveryInterval
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if sum, err := s.app.DeliverDocuments(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "billing: some documents weren't delivered; retrying", "delivered", sum.Delivered, "failed", sum.Failed, "error", err)
			}
		}
	}
}

// dunEvery runs dunning's sweep (task 9.8) on every replica.
func (s *Service) dunEvery(ctx context.Context) {
	interval := s.cfg.DunningInterval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if sum, err := s.app.RunDunning(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "billing: dunning failed; retrying", "scheduled", sum.Scheduled, "invoices", sum.Invoices, "error", err)
			}
		}
	}
}

// billDaily runs the billing run at the configured time each day. Every
// replica wakes; the one that claims the date runs it. A run cut short
// leaves its clients due, and the next day's run bills them on the same
// cycle's invoice.
func (s *Service) billDaily(ctx context.Context, at domain.RunAt) {
	clk := clock.Real{}
	for {
		next := domain.NextRun(clk.Now(), at)
		select {
		case <-ctx.Done():
			return
		case <-time.After(next.Sub(clk.Now())):
		}
		sum, err := s.app.RunBilling(ctx, clk.Now())
		switch {
		case err != nil:
			slog.ErrorContext(ctx, "billing: the daily run failed", "error", err)
		case sum.Ran:
			slog.InfoContext(ctx, "billing: daily run", "run_date", sum.RunDate.Format(time.DateOnly),
				"clients_billed", sum.ClientsBilled, "clients_failed", sum.ClientsFailed, "invoices_created", sum.InvoicesCreated)
		}
		// Past this run's time, so the next wake is tomorrow's.
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// smtp is the relay that SMTP* configure.
func (c Config) smtp() mail.Config {
	return mail.Config{Addr: c.SMTPAddr, Username: c.SMTPUsername, Password: c.SMTPPassword, TLS: mail.TLSMode(c.SMTPTLS)}
}
