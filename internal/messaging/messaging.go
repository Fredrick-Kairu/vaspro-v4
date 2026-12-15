// Package messaging is the messaging service: SMS accepted, checked,
// charged and handed to the existing SMS engine (data model §11, ADR
// 0014). Wiring only; rules live in domain/, use cases in app/.
package messaging

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clamav"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/config"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/httpx"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/idempotency"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/objectstore"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/server"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/uploads"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// Config is messaging's process configuration (platform/config.Load).
//
// HTTPAddr serves the HTTP API (docs/api/messaging.yaml) and the health
// checks. It trusts the caller headers the gateway sets after checking a
// session or an API client's token, so it must be reachable only from
// the gateway.
//
// DatabaseURL's role must be granted messaging_service and must not own
// the messaging tables (migration 20261123090000); its search_path must
// be messaging,public.
type Config struct {
	DatabaseURL string `env:"MESSAGING_DATABASE_URL,required"`
	HTTPAddr    string `env:"MESSAGING_HTTP_ADDR" envDefault:":8087"`
	// RedisURL holds the limit counters (task 7.5).
	RedisURL string `env:"MESSAGING_REDIS_URL,required"`
	// NATSURL is the event bus: messaging's events go to MESSAGING_EVENTS
	// on messaging.<event> through the outbox (task 7.12).
	NATSURL string `env:"MESSAGING_NATS_URL,required"`
	// The services messaging asks, over gRPC, dialled lazily: a send
	// fails closed while one is down.
	AccountsGRPCAddr string `env:"MESSAGING_ACCOUNTS_GRPC_ADDR,required"`
	ContactsGRPCAddr string `env:"MESSAGING_CONTACTS_GRPC_ADDR,required"`
	LedgerGRPCAddr   string `env:"MESSAGING_LEDGER_GRPC_ADDR,required"`
	IdentityGRPCAddr string `env:"MESSAGING_IDENTITY_GRPC_ADDR,required"`
	// PacksDir holds schema.json and one <cc>/pack.yaml per country; a
	// country whose pack has an sms block can send.
	PacksDir string `env:"MESSAGING_PACKS_DIR" envDefault:"packs"`
	// RecipientHashKey keys each message's recipient_hash (base64 of 32
	// bytes). Changing it breaks finding old messages by number.
	RecipientHashKey string `env:"MESSAGING_RECIPIENT_HASH_KEY,required"`

	// The SMS engine's RabbitMQ (ADR 0014), from the secrets store. v4
	// declares nothing there: it must already have v3's exchanges and
	// queues. Until it can be reached, messages wait in v4.
	EngineURL string `env:"MESSAGING_ENGINE_AMQP_URL,required"`
	// PublicBaseURL is the gateway's public https URL. Every hand-off's
	// dlr_url is <PublicBaseURL>/v1/messaging/dlr/kannel_v3/<token>, the
	// token an HMAC of the source under DLRTokenKey (task 7.9).
	PublicBaseURL string `env:"MESSAGING_PUBLIC_BASE_URL,required"`
	// DLRTokenKey signs delivery-report path tokens (base64 of 32 bytes).
	// Changing it breaks the dlr_url of messages already handed off.
	DLRTokenKey string `env:"MESSAGING_DLR_TOKEN_KEY,required"`
	// DLRSourceCIDRs are the engine's addresses, comma-separated, from its
	// owners. Empty refuses every report.
	DLRSourceCIDRs string `env:"MESSAGING_DLR_SOURCE_CIDRS"`
	// EngineAllowlist limits live hand-offs to these numbers (E.164,
	// comma-separated): set in the dev environment, which hands off to
	// the production SMS engine (CLAUDE.md, decided 15 Dec 2026). Empty
	// hands off to every number, as production does.
	EngineAllowlist string `env:"MESSAGING_ENGINE_ALLOWLIST"`
	// SettleInterval is how often each replica expires messages past their
	// deadline and captures or releases holds not yet settled.
	SettleInterval       time.Duration `env:"MESSAGING_SETTLE_INTERVAL" envDefault:"30s"`
	EngineChannels       int           `env:"MESSAGING_ENGINE_CHANNELS" envDefault:"8"`
	EngineBatchSize      int           `env:"MESSAGING_ENGINE_BATCH_SIZE" envDefault:"500"`
	EnginePublishTimeout time.Duration `env:"MESSAGING_ENGINE_PUBLISH_TIMEOUT" envDefault:"10s"`
	// EngineRetry is how often Run tries the broker again while it can't
	// connect.
	EngineRetry time.Duration `env:"MESSAGING_ENGINE_RETRY" envDefault:"5s"`
	// HandOffBatch is the most messages one hand-off pass claims;
	// HandOffPoll how often each replica looks for more.
	HandOffBatch int           `env:"MESSAGING_HANDOFF_BATCH" envDefault:"100"`
	HandOffPoll  time.Duration `env:"MESSAGING_HANDOFF_POLL" envDefault:"500ms"`
	// SandboxPoll is how often each replica hands sandbox messages to the
	// simulator and delivers its scripted reports that are due (task
	// 7.13). The simulator needs no broker.
	SandboxPoll time.Duration `env:"MESSAGING_SANDBOX_POLL" envDefault:"1s"`

	// Campaigns (task 7.11, OQ-30). Each page is one hand-off batch of
	// MESSAGING_ENGINE_BATCH_SIZE recipients with its own hold. A
	// campaign's pace is batches a minute, CampaignDefaultPace unless it
	// asks, at most CampaignMaxPace. Each replica runs CampaignRunners
	// campaigns at once, looking for due ones every CampaignPoll; a runner
	// waits up to CampaignInlineWait (0: never) for a campaign's next
	// batch before giving it back.
	CampaignMaxPace     int           `env:"MESSAGING_CAMPAIGN_MAX_PACE" envDefault:"600"`
	CampaignDefaultPace int           `env:"MESSAGING_CAMPAIGN_DEFAULT_PACE" envDefault:"60"`
	CampaignRunners     int           `env:"MESSAGING_CAMPAIGN_RUNNERS" envDefault:"4"`
	CampaignPoll        time.Duration `env:"MESSAGING_CAMPAIGN_POLL" envDefault:"1s"`
	CampaignInlineWait  time.Duration `env:"MESSAGING_CAMPAIGN_INLINE_WAIT" envDefault:"2s"`

	// Campaign recipient files (data model §8): with no endpoint, uploads
	// are off (VAL-4000) and campaigns go to contacts' groups and segments
	// only. With one, the rest are required. Files are sealed under
	// FilesKMSKey (base64 of 32 bytes; LocalKMS until Phase 17), scanned
	// by ClamAV, and deleted FileRetention after their campaign expanded
	// them.
	ObjectStorageEndpoint       string        `env:"MESSAGING_OBJECT_STORAGE_ENDPOINT"`
	ObjectStoragePublicEndpoint string        `env:"MESSAGING_OBJECT_STORAGE_PUBLIC_ENDPOINT"`
	ObjectStorageAccessKey      string        `env:"MESSAGING_OBJECT_STORAGE_ACCESS_KEY"`
	ObjectStorageSecretKey      string        `env:"MESSAGING_OBJECT_STORAGE_SECRET_KEY"`
	ObjectStorageBucket         string        `env:"MESSAGING_OBJECT_STORAGE_BUCKET" envDefault:"messaging"`
	ObjectStorageUseTLS         bool          `env:"MESSAGING_OBJECT_STORAGE_USE_TLS"`
	ObjectStoragePublicUseTLS   bool          `env:"MESSAGING_OBJECT_STORAGE_PUBLIC_USE_TLS"`
	ObjectStorageRegion         string        `env:"MESSAGING_OBJECT_STORAGE_REGION" envDefault:"us-east-1"`
	ClamAVAddr                  string        `env:"MESSAGING_CLAMAV_ADDR"`
	FilesKMSKey                 string        `env:"MESSAGING_FILES_KMS_KEY"`
	MaxUploadBytes              int64         `env:"MESSAGING_MAX_UPLOAD_BYTES" envDefault:"20971520"`
	FileRetention               time.Duration `env:"MESSAGING_FILE_RETENTION" envDefault:"48h"`
}

// FilesKMSKeyID names the key recipient files are sealed under.
const FilesKMSKeyID = "messaging-files"

// Clients are the services messaging calls.
type Clients struct {
	Accounts interface {
		adapters.Accounts
		adapters.Access
	}
	Contacts adapters.Contacts
	Ledger   adapters.Ledger
	Identity adapters.Identity
}

// Service is the messaging service.
type Service struct {
	cfg       Config
	app       *app.Service
	rtr       http.Handler
	engineCfg adapters.EngineConfig
	// allowlist is EngineAllowlist's numbers; nil hands off to every one.
	allowlist []string
	handOff   app.HandOffConfig
	// simulator stands in for the engine for sandbox messages; nil when
	// no country has reserved numbers.
	simulator *adapters.Simulator
	// ensureBucket creates the files' bucket if it's missing; nil when
	// uploads are off.
	ensureBucket func(context.Context) error
	pool         *db.Pool
	bus          *bus.Bus
}

// New checks cfg and wires the service.
func New(cfg Config, pool *db.Pool, rdb *cache.Cache, b *bus.Bus, c Clients) (*Service, error) {
	hashKey, err := base64.StdEncoding.DecodeString(cfg.RecipientHashKey)
	if err != nil || len(hashKey) != 32 {
		return nil, fmt.Errorf("messaging: MESSAGING_RECIPIENT_HASH_KEY must be base64 of 32 bytes")
	}
	loaded, err := loadPacks(cfg.PacksDir)
	if err != nil {
		return nil, err
	}
	routes, err := routing.KE()
	if err != nil {
		return nil, fmt.Errorf("messaging: %w", err)
	}
	// The routing table is Kenya's, so hand-offs follow KE's pack.
	ke, ok := loaded["KE"]
	if !ok {
		return nil, fmt.Errorf("messaging: no KE pack in MESSAGING_PACKS_DIR %q; the routes are Kenya's", cfg.PacksDir)
	}
	engineCfg := adapters.DefaultEngineConfig()
	dlrKey, err := base64.StdEncoding.DecodeString(cfg.DLRTokenKey)
	if err != nil || len(dlrKey) != 32 {
		return nil, fmt.Errorf("messaging: MESSAGING_DLR_TOKEN_KEY must be base64 of 32 bytes")
	}
	cidrs, err := parseCIDRs(cfg.DLRSourceCIDRs)
	if err != nil {
		return nil, fmt.Errorf("messaging: MESSAGING_DLR_SOURCE_CIDRS: %w", err)
	}
	if len(cidrs) == 0 {
		slog.Warn("messaging: MESSAGING_DLR_SOURCE_CIDRS is empty; every delivery report is refused")
	}
	allowlist, err := adapters.ParseAllowlist(cfg.EngineAllowlist)
	if err != nil {
		return nil, fmt.Errorf("messaging: MESSAGING_ENGINE_ALLOWLIST: %w", err)
	}
	if len(allowlist) > 0 {
		slog.Warn("messaging: MESSAGING_ENGINE_ALLOWLIST is set; live messages to any other number are refused", "numbers", len(allowlist))
	}
	rules, err := reportRules(ke)
	if err != nil {
		return nil, err
	}
	engineCfg.URL, engineCfg.Routes = cfg.EngineURL, &routes
	engineCfg.DLRURL = strings.TrimRight(cfg.PublicBaseURL, "/") + "/v1/messaging/dlr/kannel_v3/" + domain.DLRToken(dlrKey, "kannel_v3")
	engineCfg.Channels, engineCfg.BatchSize, engineCfg.PublishTimeout = cfg.EngineChannels, cfg.EngineBatchSize, cfg.EnginePublishTimeout
	if engineCfg.TimeZone, err = time.LoadLocation(ke.Timezone); err != nil {
		return nil, fmt.Errorf("messaging: the KE pack's zone: %w", err)
	}
	if err := engineCfg.Validate(); err != nil {
		return nil, fmt.Errorf("messaging: %w", err)
	}
	if cfg.HandOffBatch < 1 || cfg.HandOffPoll <= 0 || cfg.EngineRetry <= 0 || cfg.SettleInterval <= 0 || cfg.CampaignPoll <= 0 || cfg.SandboxPoll <= 0 {
		return nil, fmt.Errorf("messaging: MESSAGING_HANDOFF_BATCH, _HANDOFF_POLL, _ENGINE_RETRY, _SETTLE_INTERVAL, _CAMPAIGN_POLL and _SANDBOX_POLL must be positive")
	}
	sandboxes, err := packs.LoadSandboxes(cfg.PacksDir)
	if err != nil {
		return nil, err
	}
	if cfg.CampaignMaxPace < 1 || cfg.CampaignDefaultPace < 1 || cfg.CampaignRunners < 1 || cfg.CampaignInlineWait < 0 {
		return nil, fmt.Errorf("messaging: MESSAGING_CAMPAIGN_MAX_PACE, _DEFAULT_PACE and _RUNNERS must be positive, _INLINE_WAIT not negative")
	}
	up, store, err := recipientUploads(cfg)
	if err != nil {
		return nil, err
	}
	a, err := app.New(app.Deps{
		Pool: pool, Clock: clock.Real{}, Access: c.Accounts, Accounts: c.Accounts, Contacts: c.Contacts,
		Ledger: c.Ledger, Identity: c.Identity, Limits: adapters.NewLimitStore(rdb),
		Packs: loaded, Routes: routes, HashKey: hashKey, Logger: slog.Default(),
		Reports: app.ReportConfig{Rules: rules, TokenKey: dlrKey, SourceCIDRs: cidrs},
		Campaigns: app.CampaignConfig{
			MaxPace: cfg.CampaignMaxPace, DefaultPace: cfg.CampaignDefaultPace, PageSize: cfg.EngineBatchSize,
			Runners: cfg.CampaignRunners, Claim: 5 * cfg.CampaignRunners, InlineWait: inlineWait(cfg.CampaignInlineWait),
		},
		Uploads: up, Sandboxes: sandboxes,
	})
	if err != nil {
		return nil, fmt.Errorf("messaging: %w", err)
	}
	rtr := api.Routes(api.NewHandlers(a), slog.Default(), []httpx.Check{
		func(ctx context.Context) error { return pool.Ping(ctx) },
		func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
	}, idempotency.NewPostgresStore(pool))
	svc := &Service{
		cfg: cfg, app: a, rtr: rtr, engineCfg: engineCfg, allowlist: allowlist, pool: pool, bus: b,
		handOff: app.HandOffConfig{BatchSize: cfg.HandOffBatch, MaxAttempts: ke.SMS.HandoffAttempts},
	}
	if store != nil {
		svc.ensureBucket = store.EnsureBucket
	}
	// The routes are Kenya's, so the simulator answers from KE's numbers.
	if sb := sandboxes["KE"]; sb != nil {
		svc.simulator = adapters.NewSimulator(sb, clock.Real{}, a.ScheduleSandboxReports)
	}
	return svc, nil
}

// inlineWait is the app's: zero there takes the default, so a configured
// zero means never wait.
func inlineWait(d time.Duration) time.Duration {
	if d == 0 {
		return -1
	}
	return d
}

// recipientUploads wires campaign recipient files, or nothing when no
// storage is configured.
func recipientUploads(cfg Config) (*uploads.Uploads, *objectstore.Store, error) {
	if cfg.ObjectStorageEndpoint == "" {
		return nil, nil, nil
	}
	if cfg.ObjectStoragePublicEndpoint == "" || cfg.ObjectStorageAccessKey == "" || cfg.ObjectStorageSecretKey == "" || cfg.ClamAVAddr == "" {
		return nil, nil, errors.New("messaging: with MESSAGING_OBJECT_STORAGE_ENDPOINT, _PUBLIC_ENDPOINT, _ACCESS_KEY, _SECRET_KEY and MESSAGING_CLAMAV_ADDR are required")
	}
	filesKey, err := base64.StdEncoding.DecodeString(cfg.FilesKMSKey)
	if err != nil || len(filesKey) != 32 {
		return nil, nil, errors.New("messaging: MESSAGING_FILES_KMS_KEY must be base64 of 32 bytes")
	}
	store, err := objectstore.New(objectstore.Config{
		Endpoint: cfg.ObjectStorageEndpoint, AccessKey: cfg.ObjectStorageAccessKey, SecretKey: cfg.ObjectStorageSecretKey,
		Bucket: cfg.ObjectStorageBucket, UseTLS: cfg.ObjectStorageUseTLS, PublicEndpoint: cfg.ObjectStoragePublicEndpoint,
		PublicUseTLS: cfg.ObjectStoragePublicUseTLS, Region: cfg.ObjectStorageRegion,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("messaging: %w", err)
	}
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{FilesKMSKeyID: filesKey})
	if err != nil {
		return nil, nil, fmt.Errorf("messaging: %w", err)
	}
	// Messaging never signs download links (only the runner reads a
	// recipient file back), so the key platform/uploads requires is random
	// per process.
	downloadKey := make([]byte, 32)
	if _, err := rand.Read(downloadKey); err != nil {
		return nil, nil, err
	}
	upCfg := uploads.DefaultConfig()
	upCfg.KMSKeyID, upCfg.DownloadKey = FilesKMSKeyID, downloadKey
	upCfg.MaxBytes, upCfg.TransientRetention = cfg.MaxUploadBytes, cfg.FileRetention
	up, err := uploads.New(store, clamav.New(cfg.ClamAVAddr), vascrypto.NewEnvelope(kms), clock.Real{}, upCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("messaging: %w", err)
	}
	return up, store, nil
}

// loadPacks loads every <cc>/pack.yaml in dir with an sms block.
func loadPacks(dir string) (map[string]*packs.Pack, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*", "pack.yaml"))
	if err != nil {
		return nil, fmt.Errorf("messaging: finding packs: %w", err)
	}
	out := map[string]*packs.Pack{}
	for _, path := range paths {
		p, err := packs.Load(filepath.Join(dir, "schema.json"), path)
		if err != nil {
			return nil, fmt.Errorf("messaging: %w", err)
		}
		if p.SMS != nil {
			out[p.CountryCode] = p
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("messaging: no country pack in MESSAGING_PACKS_DIR %q can send SMS", dir)
	}
	return out, nil
}

// Bootstrap loads Config and connects messaging's dependencies.
func Bootstrap(ctx context.Context) (*Service, error) {
	cfg := config.MustLoad[Config]()
	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("messaging: connecting to database: %w", err)
	}
	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("messaging: parsing MESSAGING_REDIS_URL: %w", err)
	}
	b, err := bus.Connect(ctx, cfg.NATSURL)
	if err != nil {
		return nil, fmt.Errorf("messaging: connecting to nats: %w", err)
	}
	accounts, err := adapters.DialAccounts(cfg.AccountsGRPCAddr)
	if err != nil {
		return nil, err
	}
	contacts, err := adapters.DialContacts(cfg.ContactsGRPCAddr)
	if err != nil {
		return nil, err
	}
	ledger, err := adapters.DialLedger(cfg.LedgerGRPCAddr)
	if err != nil {
		return nil, err
	}
	identity, err := adapters.DialIdentity(cfg.IdentityGRPCAddr)
	if err != nil {
		return nil, err
	}
	return New(cfg, pool, cache.New(opts), b, Clients{Accounts: accounts, Contacts: contacts, Ledger: ledger, Identity: identity})
}

// App is the service's use cases, for tests.
func (s *Service) App() *app.Service { return s.app }

// Run serves the HTTP API until ctx ends, while it connects to the SMS
// engine's broker (retrying until it can) and hands messages and
// campaigns' batches off every HandOffPoll, runs campaigns every
// CampaignPoll, sweeps every SettleInterval, and relays its events to
// MESSAGING_EVENTS (task 7.12).
func (s *Service) Run(ctx context.Context) error {
	if s.ensureBucket != nil {
		if err := s.ensureBucket(ctx); err != nil {
			return fmt.Errorf("messaging: the files' bucket: %w", err)
		}
	}
	if err := s.bus.EnsureStream(ctx, eventStream, []string{"messaging.>"}); err != nil {
		return fmt.Errorf("messaging: ensuring stream: %w", err)
	}
	var background sync.WaitGroup
	defer background.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	background.Add(5)
	go func() {
		defer background.Done()
		s.sandboxLoop(ctx)
	}()
	go func() {
		defer background.Done()
		s.relayLoop(ctx)
	}()
	go func() {
		defer background.Done()
		s.campaignLoop(ctx)
	}()
	go func() {
		defer background.Done()
		s.handOffLoop(ctx)
	}()
	go func() {
		defer background.Done()
		s.settleLoop(ctx)
	}()

	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("messaging: listening on %s: %w", s.cfg.HTTPAddr, err)
	}
	srv := &http.Server{Handler: s.rtr, ReadHeaderTimeout: 5 * time.Second}
	return server.Serve(ctx, srv, ln, 10*time.Second)
}

// connectEngine dials the broker until it works or ctx ends.
func (s *Service) connectEngine(ctx context.Context) *adapters.Engine {
	for {
		e, err := adapters.NewEngine(ctx, s.engineCfg)
		if err == nil {
			return e
		}
		alert := "sms_engine_unreachable"
		if errors.Is(err, adapters.ErrTopologyMissing) {
			alert = "sms_engine_topology_missing"
		}
		slog.ErrorContext(ctx, "messaging: can't connect to the SMS engine; messages wait in v4", "alert", alert, "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.cfg.EngineRetry):
		}
	}
}

// handOffLoop hands messages off every HandOffPoll, back to back while
// passes come back full.
func (s *Service) handOffLoop(ctx context.Context) {
	engine := s.connectEngine(ctx)
	if engine == nil {
		return
	}
	defer func() { _ = engine.Close() }()
	var sms adapters.SMSEngine = engine
	if len(s.allowlist) > 0 {
		a, err := adapters.NewAllowlisted(engine, s.allowlist)
		if err != nil {
			slog.ErrorContext(ctx, "messaging: MESSAGING_ENGINE_ALLOWLIST", "error", err)
			return
		}
		sms = a
	}
	ticker := time.NewTicker(s.cfg.HandOffPoll)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			r, err := s.app.HandOff(ctx, sms, s.handOff)
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "messaging: handing off", "error", err)
				}
				break
			}
			if r.Claimed < s.handOff.BatchSize || r.BrokerDown {
				break
			}
		}
		for ctx.Err() == nil {
			r, err := s.app.HandOffBatches(ctx, sms, app.EnvLive, batchesPerPass, s.handOff.MaxAttempts)
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "messaging: handing off campaigns' batches", "error", err)
				}
				break
			}
			if r.Claimed < batchesPerPass || r.BrokerDown {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// settleLoop, every SettleInterval, expires messages past their deadline
// (task 7.10), then captures or releases the holds a report, hand-off or
// expiry couldn't settle when the ledger was unreachable.
func (s *Service) settleLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.SettleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for ctx.Err() == nil {
			n, err := s.app.ExpireMessages(ctx, settleBatch)
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "messaging: expiring messages", "error", err)
				}
				break
			}
			if n < settleBatch {
				break
			}
		}
		for _, step := range []struct {
			name string
			run  func(context.Context, int) (int, error)
		}{
			{"settling holds", s.app.SettleHolds},
			{"settling campaigns' batches", s.app.SettleBatches},
			{"completing campaigns", s.app.CompleteCampaigns},
		} {
			s.drain(ctx, step.name, step.run)
		}
		if _, err := s.app.SweepUploads(ctx, settleBatch); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "messaging: sweeping recipient files", "error", err)
		}
	}
}

// drain runs a sweep step until a pass comes back short.
func (s *Service) drain(ctx context.Context, name string, run func(context.Context, int) (int, error)) {
	for ctx.Err() == nil {
		n, err := run(ctx, settleBatch)
		if err != nil {
			if ctx.Err() == nil {
				slog.ErrorContext(ctx, "messaging: "+name, "error", err)
			}
			return
		}
		if n < settleBatch {
			return
		}
	}
}

// eventStream holds messaging's events (task 7.12); webhooks consumes it
// for its fan-out and the ClickHouse sink.
const eventStream = "MESSAGING_EVENTS"

// relayBatch is the most outbox rows one relay pass publishes.
const relayBatch = 1000

// relayLoop publishes the outbox on messaging.<event> every half second,
// back to back while passes come back full: a campaign writes thousands
// of events a minute.
func (s *Service) relayLoop(ctx context.Context) {
	relay := outbox.NewRelay(s.pool, s.bus, func(t string) string { return "messaging." + t }).WithLimit(relayBatch)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			n, err := relay.RelayOnce(ctx)
			if err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "messaging: relaying events", "error", err)
			}
			if n < relayBatch {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sandboxLoop, every SandboxPoll, hands sandbox messages and campaign
// batches to the simulator, then delivers its reports that are due
// through the report intake (task 7.13).
func (s *Service) sandboxLoop(ctx context.Context) {
	if s.simulator == nil {
		return
	}
	cfg := s.handOff
	cfg.Environment = app.EnvSandbox
	ticker := time.NewTicker(s.cfg.SandboxPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := s.app.HandOff(ctx, s.simulator, cfg); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "messaging: handing sandbox messages to the simulator", "error", err)
		}
		if _, err := s.app.HandOffBatches(ctx, s.simulator, app.EnvSandbox, batchesPerPass, cfg.MaxAttempts); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "messaging: handing sandbox batches to the simulator", "error", err)
		}
		s.drain(ctx, "delivering sandbox reports", s.app.DeliverSandboxReports)
	}
}

// campaignLoop, every CampaignPoll, scans confirmed recipient files and
// runs due campaigns (task 7.11).
func (s *Service) campaignLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.CampaignPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := s.app.ProcessUploads(ctx, settleBatch); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "messaging: scanning recipient files", "error", err)
		}
		if _, err := s.app.RunCampaigns(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "messaging: running campaigns", "error", err)
		}
	}
}

const (
	// settleBatch is the most rows one sweep pass takes.
	settleBatch = 100
	// batchesPerPass is the most campaign batches one hand-off pass takes.
	batchesPerPass = 20
)

// reportRules is the KE pack's delivery-report rules. A reason naming a
// code the error catalogue doesn't have stops startup.
func reportRules(p *packs.Pack) (domain.DLRRules, error) {
	r := domain.DLRRules{BillUnknownFailure: p.SMS.BillUnknownFailure, Backoff: p.SMS.ResubmitBackoff, MaxAttempts: p.SMS.HandoffAttempts, ExpiredBillable: p.SMS.ExpiredBillable}
	for _, x := range p.SMS.DLRReasons {
		if _, ok := problem.Code(x.Code).Billable(); !ok {
			return domain.DLRRules{}, fmt.Errorf("messaging: the %s pack's dlr_reasons name %s, which isn't in the error catalogue", p.CountryCode, x.Code)
		}
		r.Reasons = append(r.Reasons, domain.ReasonRule{Network: x.Network, Stat: x.Stat, Err: x.Err, Code: x.Code})
	}
	for _, x := range p.SMS.PermanentErrors {
		r.Permanent = append(r.Permanent, domain.PermanentRule{Network: x.Network, Err: x.Err})
	}
	return r, nil
}

// parseCIDRs reads a comma-separated list of CIDRs; blanks are skipped.
func parseCIDRs(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
