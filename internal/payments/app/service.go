// Package app holds payments' use cases: validate through domain/, then
// write through store/ and platform/outbox inside one database
// transaction.
package app

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
)

// Roles a transaction takes for rows with no tenant, or across tenants
// (migration 20261111090000).
const systemRole = "payments_system"

// CredentialsKMSKeyID is the KMS key rail credentials are sealed under.
const CredentialsKMSKeyID = "payments-rail-credentials" //nolint:gosec // G101: the KMS key's name, not a key

// Billing permissions in accounts' catalogue (task 2.3a).
const (
	PermBillingRead   = "billing:read"
	PermBillingManage = "billing:manage"
)

var (
	// ErrValidation wraps every rejected input (VAL-4000).
	ErrValidation = errors.New("app: validation failed")
	// ErrNotFound: no such account, or no access to it (VAL-4003).
	ErrNotFound = errors.New("app: not found")
	// ErrPermissionDenied: a dashboard user whose role lacks the
	// permission (AUTH-4024).
	ErrPermissionDenied = errors.New("app: your role doesn't allow this")
	// ErrNotStaff: a staff action by someone who isn't staff (AUTH-4025).
	ErrNotStaff = errors.New("app: staff only")
	// ErrTopupUnavailable: no verified VASPRO paybill takes top-ups in
	// the account's country (PAY-6507).
	ErrTopupUnavailable = errors.New("app: top-ups aren't available for this account's country")
	// ErrVerificationFailed: the rail refused a rail account's
	// credentials, or couldn't be reached, so it stays pending.
	ErrVerificationFailed = errors.New("app: the rail didn't accept the account's credentials")
)

// RailClient is one rail's API (adapters.Daraja for mpesa_ke): proving
// a rail account's credentials with a test call (task 4.3), STK push
// and query (task 4.4), and C2B URL registration (task 4.5).
type RailClient interface {
	CheckCredentials(ctx context.Context, railAccountID uuid.UUID) error
	STKPush(ctx context.Context, req adapters.STKPushRequest) (adapters.STKPushResponse, error)
	STKQuery(ctx context.Context, railAccountID uuid.UUID, checkoutRequestID string) (adapters.STKResult, error)
	RegisterC2BURLs(ctx context.Context, railAccountID uuid.UUID, confirmationURL, validationURL string) error
}

// Deps are the Service's dependencies.
type Deps struct {
	Pool   *db.Pool
	Clock  clock.Clock
	Logger *slog.Logger
	// Accounts answers dashboard access checks; nil fails them closed.
	Accounts adapters.Accounts
	// Identity finds staff by email for the ops CLI; nil fails closed.
	Identity adapters.Identity
	// Packs are the country packs, by country code.
	Packs map[string]*packs.Pack
	// KMS seals rail credentials (CredentialsKMSKeyID); FingerprintKey
	// keys their fingerprints. Only the ops CLI writes credentials.
	KMS            vascrypto.KMS
	FingerprintKey []byte
	// Rails are the rail clients, by rail code.
	Rails map[string]RailClient
	// Ledger posts confirmed top-ups (task 4.4); nil leaves them for a
	// sweep with one.
	Ledger adapters.Ledger
	// Callbacks: the public base URL rails call back on (the gateway's),
	// the secret their path tokens are keyed with, and the source ranges
	// a callback may come from (OQ-22). No ranges refuse every callback.
	CallbackBaseURL string
	CallbackSecret  []byte
	CallbackCIDRs   []netip.Prefix
	// STKExpiry is how long an STK top-up waits for its callback before
	// the sweep asks the rail; STKGiveUp how much longer the sweep keeps
	// asking before it expires the top-up.
	STKExpiry time.Duration
	STKGiveUp time.Duration
	// StatementDue is how long after local midnight yesterday's statement
	// is due before recon.statement_missing (task 4.6).
	StatementDue time.Duration
	// CheckoutSecret signs checkout links; CheckoutBaseURL is the public
	// URL their page is served on (task 4.8).
	CheckoutSecret  []byte
	CheckoutBaseURL string
	// Rand feeds account numbers; crypto/rand when nil.
	Rand io.Reader
	// Sandboxes are packs/<cc>/sandbox.yaml by country code: who a sandbox
	// top-up may prompt (task 8.2c). Rails["sandbox"] is the simulator.
	Sandboxes map[string]*packs.Sandbox
	// Limiter counts live API top-ups per account (task 8.2c-2); nil
	// refuses them (AUTH-4016).
	Limiter adapters.TopupLimiter
	// Billing answers Pay now links on VASPRO's invoices (task 9.7-2);
	// nil turns the invoice checkout off (not found).
	Billing adapters.Billing
	// CardProviders are the configured card providers by code (task
	// 9.7b); LiveCardProvider is the one new card payments use (OQ-51).
	// A saved card is always charged through the provider that saved it.
	CardProviders    map[string]adapters.CardProvider
	LiveCardProvider string
}

// Service holds payments' use cases.
type Service struct {
	pool     *db.Pool
	clk      clock.Clock
	log      *slog.Logger
	accounts adapters.Accounts
	identity adapters.Identity
	packs    map[string]*packs.Pack
	kms      vascrypto.KMS
	fpKey    []byte
	rails    map[string]RailClient
	ledger   adapters.Ledger
	cbBase   string
	cbSecret []byte
	cbCIDRs  []netip.Prefix
	expiry   time.Duration
	giveUp   time.Duration
	stmtDue  time.Duration
	coSecret []byte
	coBase   string
	rand     io.Reader
	// sandboxes: see Deps.Sandboxes.
	sandboxes map[string]*packs.Sandbox
	limiter   adapters.TopupLimiter
	billing   adapters.Billing
	cards     map[string]adapters.CardProvider
	cardMu    sync.RWMutex
	liveCard  string
}

// Defaults for Deps' STK timings.
const (
	DefaultSTKExpiry = 3 * time.Minute
	DefaultSTKGiveUp = 10 * time.Minute
)

// New builds a Service.
func New(d Deps) *Service {
	if d.Clock == nil {
		d.Clock = clock.Real{}
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Rand == nil {
		d.Rand = rand.Reader
	}
	if d.STKExpiry <= 0 {
		d.STKExpiry = DefaultSTKExpiry
	}
	if d.STKGiveUp <= 0 {
		d.STKGiveUp = DefaultSTKGiveUp
	}
	if d.StatementDue <= 0 {
		d.StatementDue = DefaultStatementDue
	}
	return &Service{
		pool: d.Pool, clk: d.Clock, log: d.Logger, accounts: d.Accounts, identity: d.Identity,
		packs: d.Packs, kms: d.KMS, fpKey: d.FingerprintKey, rails: d.Rails, ledger: d.Ledger,
		cbBase: strings.TrimRight(d.CallbackBaseURL, "/"), cbSecret: d.CallbackSecret, cbCIDRs: d.CallbackCIDRs,
		expiry: d.STKExpiry, giveUp: d.STKGiveUp, stmtDue: d.StatementDue, rand: d.Rand,
		coSecret: d.CheckoutSecret, coBase: strings.TrimRight(d.CheckoutBaseURL, "/"), sandboxes: d.Sandboxes, limiter: d.Limiter,
		billing: d.Billing, cards: d.CardProviders, liveCard: d.LiveCardProvider,
	}
}
