// Package app holds billing's use cases: rules from domain/, written
// through store/ inside database transactions.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

// systemRole finds work across clients (migration 20261203090000).
const systemRole = "billing_system"

var (
	// ErrNoPack: the client's country has no pack loaded here.
	ErrNoPack = errors.New("app: no pack for the client's country")
	// ErrNoBillingRules: the client's country's pack has no billing block.
	ErrNoBillingRules = errors.New("app: the client's country has no billing rules")

	// ErrValidation wraps every refused input (VAL-4000).
	ErrValidation = errors.New("app: validation failed")
	// ErrNotFound: no such account, profile, plan or subscription, or no
	// access to it (VAL-4003).
	ErrNotFound = errors.New("app: not found")
	// ErrPermissionDenied: the user's role lacks the permission (AUTH-4024).
	ErrPermissionDenied = errors.New("app: your role doesn't allow this")
	// ErrStepUpRequired: the session's step-up isn't fresh (AUTH-4012).
	ErrStepUpRequired = errors.New("app: step-up verification required")
	// ErrNotStaff: staff only (AUTH-4025).
	ErrNotStaff = errors.New("app: staff only")
	// ErrMakerCannotDecide: a plan version's maker can't decide it (VAL-4013).
	ErrMakerCannotDecide = errors.New("app: a plan's maker can't decide it")
	// ErrAlreadyDecided: the plan version isn't pending (VAL-4014).
	ErrAlreadyDecided = errors.New("app: the plan version is already decided")
	// ErrPlanOverlap: it would overlap an active version of its code (VAL-4012).
	ErrPlanOverlap = errors.New("app: the plan version would overlap an active one")
	// ErrTopupMaximum: a recurring top-up over the country's API top-up
	// maximum (PAY-6509).
	ErrTopupMaximum = errors.New("app: over the top-up maximum")
	// ErrSubscriptionState: the subscription can't change this way (VAL-4032).
	ErrSubscriptionState = errors.New("app: the subscription can't change this way")
	// ErrCannotVoid: the invoice is paid, credited, accepted by eTIMS or
	// already voided (VAL-4014, your answer of 7 Dec).
	ErrCannotVoid = errors.New("app: the invoice can't be voided")
)

// Permissions in accounts' catalogue (task 2.3a).
const (
	PermBillingRead   = "billing:read"
	PermBillingManage = "billing:manage"
)

// Deps are what the use cases need.
type Deps struct {
	Pool  *db.Pool
	Clock clock.Clock
	// Packs by country code.
	Packs    map[string]*packs.Pack
	Accounts adapters.Accounts
	Identity adapters.Identity
	// Ledger takes invoices' postings after billing's own transactions
	// commit (task 9.6).
	Ledger adapters.Ledger
	// PayBaseURL is where Pay now links point: the gateway's public URL,
	// which sends /pay/ to payments' page (task 9.7-2).
	PayBaseURL string
	// DashboardURL is the dashboard's, for the top-up link in wallet
	// alert emails (task 11.7).
	DashboardURL string
	// Mailer sends dunning's reminders (task 9.8).
	Mailer adapters.Mailer
	// ETIMS is KRA's eTIMS, and KMS seals its devices' keys (task 9.10a).
	ETIMS adapters.ETIMS
	KMS   vascrypto.KMS
	// PDF renders documents, Documents keeps them sealed, and SellerName
	// heads them (task 9.10b).
	PDF        adapters.PDFRenderer
	Documents  DocumentStore
	SellerName string
	Logger     *slog.Logger
}

// DocumentStore keeps billing's PDFs (adapters.Documents, sealed).
type DocumentStore interface {
	Put(ctx context.Context, key string, pdf []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
}

// Service is billing's use cases.
type Service struct {
	pool       *db.Pool
	clock      clock.Clock
	packs      map[string]*packs.Pack
	accounts   adapters.Accounts
	identity   adapters.Identity
	ledger     adapters.Ledger
	mailer     adapters.Mailer
	etims      adapters.ETIMS
	kms        vascrypto.KMS
	pdf        adapters.PDFRenderer
	documents  DocumentStore
	sellerName string
	logger     *slog.Logger
	// payBaseURL is Deps.PayBaseURL without a trailing slash.
	payBaseURL string
	// dashboardURL is Deps.DashboardURL without a trailing slash.
	dashboardURL string

	// Test hooks (export_test.go).
	beforeClient func(ctx context.Context, tenant uuid.UUID) error
	afterNumber  func(tenant uuid.UUID, number string) error
}

// New builds the use cases.
func New(d Deps) *Service {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{pool: d.Pool, clock: d.Clock, packs: d.Packs, accounts: d.Accounts, identity: d.Identity, ledger: d.Ledger, mailer: d.Mailer, etims: d.ETIMS, kms: d.KMS, logger: logger,
		pdf: d.PDF, documents: d.Documents, sellerName: d.SellerName,
		payBaseURL: strings.TrimRight(d.PayBaseURL, "/"), dashboardURL: strings.TrimRight(d.DashboardURL, "/")}
}

// Document types of the number series (data model §6, OQ-48).
const (
	docInvoice      = "invoice"
	docCreditNote   = "credit_note"
	docTopupRequest = "topup_request"
)

// SyncNumberSeries seeds each country's three series from its pack's
// billing block, starting at 1. A series already there keeps its next
// value and takes the pack's prefix for the numbers after.
func (s *Service) SyncNumberSeries(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		for code, p := range s.packs {
			if p.Billing == nil {
				continue
			}
			for doc, prefix := range map[string]string{
				docInvoice: p.Billing.InvoicePrefix, docCreditNote: p.Billing.CreditNotePrefix, docTopupRequest: p.Billing.TopupRequestPrefix,
			} {
				if err := q.SeedNumberSeries(ctx, store.SeedNumberSeriesParams{CountryCode: code, DocType: doc, Prefix: prefix}); err != nil {
					return fmt.Errorf("app: seeding %s's %s series: %w", code, doc, err)
				}
			}
		}
		return nil
	})
}
