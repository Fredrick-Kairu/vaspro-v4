package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/store"
)

// invoiceTarget is what an invoice's intent carries (task 9.7-2).
type invoiceTarget struct {
	id      uuid.UUID
	credits string // receivable, or main_wallet for a top-up request
}

// InvoiceCheckoutView is what a Pay now page shows. Status is open,
// paid, void or expired; the rest only while open.
type InvoiceCheckoutView struct {
	Status           string
	Number           string
	Kind             string
	BillToName       string
	Payee            string
	AccountReference string
	Currency         string
	SubtotalMinor    int64
	TaxMinor         int64
	TotalMinor       int64
	OutstandingMinor int64
	PayMinor         int64 // the push's amount: the balance rounded up to whole units
	TaxText          string
	TotalText        string
	OutstandingText  string
	PayText          string
	IssuedAt         time.Time
	DueAt            *time.Time
	Lines            []InvoiceCheckoutLine
}

// InvoiceCheckoutLine is one of the invoice's lines on the page.
type InvoiceCheckoutLine struct {
	Description string
	Quantity    string
	NetMinor    int64
	TaxMinor    int64
	AmountText  string // net plus tax, in the currency's own decimals
}

// A billing Pay now token's shape (base64url of 32 bytes), checked
// before billing is asked.
var payLinkToken = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// resolveInvoiceLink asks billing about a token. A link billing doesn't
// know, or one a newer link replaced, is not found, so the page says
// nothing about an invoice to whoever holds an old link.
func (s *Service) resolveInvoiceLink(ctx context.Context, token string) (adapters.PayLink, error) {
	if s.billing == nil || !payLinkToken.MatchString(token) {
		return adapters.PayLink{}, fmt.Errorf("%w: not a Pay now link", ErrNotFound)
	}
	l, err := s.billing.ResolvePayLink(ctx, token)
	if err != nil {
		return adapters.PayLink{}, err
	}
	if l.State == "unknown" || l.State == "revoked" {
		return adapters.PayLink{}, fmt.Errorf("%w: not a Pay now link", ErrNotFound)
	}
	return l, nil
}

// invoiceKeyPrefix scopes a link's payments: a hash of its token, so
// payments can find a link's attempts and payments with no state of its
// own, and without asking billing (which may already say paid).
func invoiceKeyPrefix(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "invoice:" + hex.EncodeToString(sum[:16]) + ":"
}

// GetInvoiceCheckout is what a Pay now page shows (task 9.7-2): the
// invoice, what it owes and what the push will ask, the balance rounded
// up to whole units (your answer of 7 Dec).
func (s *Service) GetInvoiceCheckout(ctx context.Context, token string) (InvoiceCheckoutView, error) {
	l, err := s.resolveInvoiceLink(ctx, token)
	if err != nil {
		return InvoiceCheckoutView{}, err
	}
	if l.State != "live" {
		return InvoiceCheckoutView{Status: l.State}, nil
	}
	pack, ok := s.packs[l.CountryCode]
	if !ok || pack.Currency.Code != l.Currency {
		return InvoiceCheckoutView{}, fmt.Errorf("%w: no pack for %s in %s", ErrTopupUnavailable, l.CountryCode, l.Currency)
	}
	paybill, number, err := s.checkoutPaybill(ctx, l.TenantID, pack, environment.Live)
	if err != nil {
		return InvoiceCheckoutView{}, err
	}
	pay := domain.PayNowAmount(l.OutstandingMinor, pack.Currency.Exponent)
	text := func(minor int64) string { return money.New(minor, pack.Currency).String() }
	lines := make([]InvoiceCheckoutLine, len(l.Lines))
	for i, ln := range l.Lines {
		lines[i] = InvoiceCheckoutLine{Description: ln.Description, Quantity: ln.Quantity, NetMinor: ln.NetMinor, TaxMinor: ln.TaxMinor,
			AmountText: text(ln.NetMinor + ln.TaxMinor)}
	}
	return InvoiceCheckoutView{Status: "open", Number: l.Number, Kind: l.Kind, BillToName: l.BillToName, Payee: paybill.DisplayName,
		AccountReference: number, Currency: l.Currency, SubtotalMinor: l.SubtotalMinor, TaxMinor: l.TaxMinor, TotalMinor: l.TotalMinor,
		OutstandingMinor: l.OutstandingMinor, PayMinor: pay, TaxText: text(l.TaxMinor), TotalText: text(l.TotalMinor), OutstandingText: text(l.OutstandingMinor),
		PayText: text(pay), IssuedAt: l.IssuedAt, DueAt: l.DueAt, Lines: lines}, nil
}

// PayInvoiceCheckout prompts the payer's phone to pay an invoice's
// balance, rounded up to whole units (task 9.7-2). A repeated key returns
// the same payment without prompting again; a paid invoice is
// ErrCheckoutPaid; a void or expired link, or one billing doesn't know,
// ErrNotFound; a link's sixth attempt ErrTooManyAttempts.
func (s *Service) PayInvoiceCheckout(ctx context.Context, token, idempotencyKey, phone string) (Topup, error) {
	l, err := s.resolveInvoiceLink(ctx, token)
	if err != nil {
		return Topup{}, err
	}
	switch l.State {
	case "paid":
		return Topup{}, ErrCheckoutPaid
	case "void", "expired":
		return Topup{}, fmt.Errorf("%w: the link is %s", ErrNotFound, l.State)
	}
	if idempotencyKey == "" {
		return Topup{}, fmt.Errorf("%w: an idempotency key is required", ErrValidation)
	}
	prefix := invoiceKeyPrefix(token)
	key := prefix + idempotencyKey
	replay := false
	if err := s.pool.WithTenantTx(ctx, l.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).GetPaymentIntentByIdempotencyKey(ctx, store.GetPaymentIntentByIdempotencyKeyParams{TenantID: l.TenantID, IdempotencyKey: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		replay = err == nil
		return err
	}); err != nil {
		return Topup{}, err
	}
	if !replay {
		var attempts int64
		if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			attempts, err = store.New(tx).CountInvoiceCheckoutAttempts(ctx, prefix)
			return err
		}); err != nil {
			return Topup{}, err
		}
		if attempts >= maxCheckoutTries {
			return Topup{}, ErrTooManyAttempts
		}
	}
	pack, ok := s.packs[l.CountryCode]
	if !ok {
		return Topup{}, fmt.Errorf("%w: no pack for %s", ErrTopupUnavailable, l.CountryCode)
	}
	amount := domain.PayNowAmount(l.OutstandingMinor, pack.Currency.Exponent)
	if amount != l.OutstandingMinor {
		s.log.InfoContext(ctx, "payments: Pay now asks the balance rounded up to whole units",
			"invoice_id", l.InvoiceID, "outstanding_minor", l.OutstandingMinor, "amount_minor", amount)
	}
	return s.startTopup(ctx, l.TenantID, l.CountryCode, l.Currency, environment.Live, key, amount, phone, nil,
		&invoiceTarget{id: l.InvoiceID, credits: l.Credits})
}

// GetInvoiceCheckoutPayment is one of a Pay now link's payments, found
// by the link's own key prefix, so it answers after billing says paid.
func (s *Service) GetInvoiceCheckoutPayment(ctx context.Context, token string, paymentID uuid.UUID) (Topup, error) {
	if s.billing == nil || !payLinkToken.MatchString(token) {
		return Topup{}, fmt.Errorf("%w: not a Pay now link", ErrNotFound)
	}
	var out Topup
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		r, err := store.New(tx).GetPaymentIntent(ctx, paymentID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (r.Purpose != store.PaymentsIntentPurposeInvoice ||
			!strings.HasPrefix(r.IdempotencyKey, invoiceKeyPrefix(token)))) {
			return fmt.Errorf("%w: no such payment on this link", ErrNotFound)
		}
		if err != nil {
			return err
		}
		out = topupOf(r)
		return nil
	})
	return out, err
}
