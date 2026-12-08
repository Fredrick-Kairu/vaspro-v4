package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"
)

// payLinkLife is how long a Pay now link works (your answer of 7 Dec).
const payLinkLife = 30 * 24 * time.Hour

// PayLink is a new Pay now link: shown once, only its hash is kept.
type PayLink struct {
	URL       string
	ExpiresAt time.Time
}

// CreateInvoicePayLink makes an open invoice's Pay now link (billing:
// manage; task 9.7-2), revoking any earlier one: one live link per
// invoice. 9.10's email makes one the same way.
func (s *Service) CreateInvoicePayLink(ctx context.Context, user, tenant, id uuid.UUID) (PayLink, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return PayLink{}, err
	}
	return s.newPayLink(ctx, tenant, id)
}

func (s *Service) newPayLink(ctx context.Context, tenant, id uuid.UUID) (PayLink, error) {
	if s.payBaseURL == "" {
		return PayLink{}, errors.New("app: no base URL for Pay now links")
	}
	token, hash, err := domain.NewPayLinkToken(nil)
	if err != nil {
		return PayLink{}, err
	}
	now := s.clock.Now().UTC()
	out := PayLink{URL: s.payBaseURL + "/pay/i/" + token, ExpiresAt: now.Add(payLinkLife)}
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		return s.storePayLink(ctx, store.New(tx), tenant, id, hash, out.ExpiresAt, now)
	})
	if err != nil {
		return PayLink{}, err
	}
	return out, nil
}

// payLinkInTx is a new link inside a transaction that already holds the
// invoice (delivery, task 9.10b).
func (s *Service) payLinkInTx(ctx context.Context, q *store.Queries, tenant, id uuid.UUID) (PayLink, error) {
	token, hash, err := domain.NewPayLinkToken(nil)
	if err != nil {
		return PayLink{}, err
	}
	now := s.clock.Now().UTC()
	out := PayLink{URL: s.payBaseURL + "/pay/i/" + token, ExpiresAt: now.Add(payLinkLife)}
	if err := s.storePayLink(ctx, q, tenant, id, hash, out.ExpiresAt, now); err != nil {
		return PayLink{}, err
	}
	return out, nil
}

// storePayLink revokes the invoice's active link and records the new one,
// for an invoice that still owes something.
func (s *Service) storePayLink(ctx context.Context, q *store.Queries, tenant, id uuid.UUID, hash []byte, expires, now time.Time) error {
	inv, err := q.GetInvoiceForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: invoice %s", ErrNotFound, id)
	}
	if err != nil {
		return err
	}
	state := domain.InvoiceState{Status: string(inv.Status), TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor}
	if state.Outstanding() <= 0 || (inv.Status != store.BillingInvoiceStatusIssued &&
		inv.Status != store.BillingInvoiceStatusPartiallyPaid && inv.Status != store.BillingInvoiceStatusOverdue) {
		return fmt.Errorf("%w: a %s invoice owing %d has nothing to pay", ErrCannotPay, inv.Status, state.Outstanding())
	}
	if err := q.RevokeActivePayLinks(ctx, id); err != nil {
		return err
	}
	linkID, err := ids.New()
	if err != nil {
		return err
	}
	_, err = q.CreatePayLink(ctx, store.CreatePayLinkParams{ID: linkID, InvoiceID: id, TenantID: tenant, TokenHash: hash,
		ExpiresAt: expires, CreatedAt: now})
	return err
}

// ResolvedPayLink is what payments' page needs of a link.
type ResolvedPayLink struct {
	State string // live, unknown, paid, void, expired, revoked
	// The rest only when live.
	LinkID           uuid.UUID
	LinkCreatedAt    time.Time
	TenantID         uuid.UUID
	InvoiceID        uuid.UUID
	Number           string
	Kind             string
	Credits          string // receivable, or main_wallet for a top-up request
	CountryCode      string
	Currency         string
	BillToName       string
	BillingEmail     string // the account's, for the card provider (task 9.7b-2)
	SubtotalMinor    int64
	TaxMinor         int64
	TotalMinor       int64
	OutstandingMinor int64
	IssuedAt         time.Time
	DueAt            *time.Time
	Lines            []InvoiceLine
}

// ResolvePayLink reads a link's invoice for the page, across clients as
// billing_system (the page has no login), and stamps it opened. A link
// that isn't live answers only its state, so a link that's been replaced
// or has done its work shows nothing of the invoice.
func (s *Service) ResolvePayLink(ctx context.Context, token string) (ResolvedPayLink, error) {
	if !domain.ValidPayLinkToken(token) {
		return ResolvedPayLink{}, fmt.Errorf("%w: not a Pay now token", ErrValidation)
	}
	now := s.clock.Now().UTC()
	var out ResolvedPayLink
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		link, err := q.FindPayLink(ctx, domain.PayLinkHash(token))
		if errors.Is(err, pgx.ErrNoRows) {
			out.State = "unknown"
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.StampPayLinkOpened(ctx, store.StampPayLinkOpenedParams{ID: link.ID, LastOpenedAt: pgtype.Timestamptz{Time: now, Valid: true}}); err != nil {
			return err
		}
		inv, err := readInvoice(ctx, q, link.InvoiceID)
		if err != nil {
			return err
		}
		out.State = domain.PayLinkStateOf(domain.PayLinkFacts{LinkStatus: link.Status, ExpiresAt: link.ExpiresAt,
			InvoiceStatus: inv.Status, Outstanding: inv.OutstandingMinor}, now)
		if out.State != "live" {
			return nil
		}
		row, err := q.GetInvoice(ctx, link.InvoiceID)
		if err != nil {
			return err
		}
		profile, err := q.GetBillingProfile(ctx, link.TenantID)
		if err != nil {
			return err
		}
		var billTo struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(row.BillTo, &billTo)
		credits := "receivable"
		if inv.Kind == string(store.BillingInvoiceKindTopupRequest) {
			credits = "main_wallet"
		}
		out = ResolvedPayLink{State: "live", LinkID: link.ID, LinkCreatedAt: link.CreatedAt, TenantID: link.TenantID,
			InvoiceID: inv.ID, Number: inv.Number, Kind: inv.Kind, Credits: credits, CountryCode: row.CountryCode,
			Currency: inv.Currency, BillToName: billTo.Name, BillingEmail: profile.BillingEmail, SubtotalMinor: inv.SubtotalMinor, TaxMinor: inv.TaxMinor,
			TotalMinor: inv.TotalMinor, OutstandingMinor: inv.OutstandingMinor, IssuedAt: inv.IssuedAt, DueAt: inv.DueAt, Lines: inv.Lines}
		return nil
	})
	return out, err
}

// invoicePaymentPosted is payments' invoice_payment.posted.
type invoicePaymentPosted struct {
	TenantID            uuid.UUID `json:"tenant_id"`
	IntentID            uuid.UUID `json:"intent_id"`
	InvoiceID           uuid.UUID `json:"invoice_id"`
	AmountMinor         int64     `json:"amount_minor"`
	Currency            string    `json:"currency"`
	Credits             string    `json:"credits"`
	LedgerTransactionID uuid.UUID `json:"ledger_transaction_id"`
	Source              string    `json:"source"` // pay_now, or auto_pay_card (task 9.7b)
}

// invoice_payments.source for Pay now, and for auto-pay's saved card.
const (
	sourcePayNow      = "pay_now"
	sourceAutoPayCard = "auto_pay_card"
)

// HandleInvoicePaymentPosted records a Pay now payment payments has put
// in the ledger (task 9.7-2), once per event, under the invoice's lock:
// what the invoice owed is applied to it, and any excess (the push was
// rounded up to whole units, or the invoice was voided meanwhile, your
// answers of 7 Dec) goes from the receivable to the main wallet, keyed
// invoice_overpayment:<intent>, logged. A top-up request's money is in
// the main wallet already. The ledger down returns the error, writing
// nothing, so the bus redelivers it.
func (s *Service) HandleInvoicePaymentPosted(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		s.logger.WarnContext(ctx, "billing: dropping an unreadable payment event")
		return nil
	}
	var ev invoicePaymentPosted
	if err := json.Unmarshal(env.Data, &ev); err != nil || ev.TenantID == uuid.Nil || ev.TenantID != env.TenantID ||
		ev.AmountMinor <= 0 || ev.LedgerTransactionID == uuid.Nil || (ev.Credits != "receivable" && ev.Credits != "main_wallet") {
		s.logger.WarnContext(ctx, "billing: dropping a payment event that doesn't add up", "event_id", env.ID)
		return nil
	}
	if s.ledger == nil {
		return errors.New("app: no ledger adapter for payments")
	}
	return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		already, err := inbox.MarkProcessed(ctx, tx, env.ID)
		if err != nil || already {
			return err
		}
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, ev.InvoiceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: invoice %s", ErrNotFound, ev.InvoiceID)
		}
		if err != nil {
			return err
		}
		if ev.Currency != inv.Currency {
			return fmt.Errorf("%w: paid in %s, the invoice is in %s", ErrValidation, ev.Currency, inv.Currency)
		}
		state := domain.InvoiceState{Status: string(inv.Status), TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor}
		applied := ev.AmountMinor
		if owed := state.Outstanding(); !domain.WalletMayPay("recurring", state.Status, owed) {
			applied = 0 // void, or paid already: none of it is owed
		} else if applied > owed {
			applied = owed
		}
		if excess := ev.AmountMinor - applied; excess > 0 && ev.Credits == "receivable" {
			if _, err := s.ledger.Post(ctx, adapters.Posting{
				TenantID: ev.TenantID, Key: "invoice_overpayment:" + ev.IntentID.String(), Type: "adjustment",
				Description: inv.Number.String + " paid more than owed", ReferenceType: "invoice", ReferenceID: inv.ID, Currency: inv.Currency,
				Lines: []domain.LedgerLine{{AccountType: "receivable", Debit: true, AmountMinor: excess}, {AccountType: "main_wallet", AmountMinor: excess}},
			}); err != nil {
				return fmt.Errorf("app: moving the excess to the main wallet: %w", err)
			}
			s.logger.WarnContext(ctx, "billing: Pay now paid more than the invoice owed; the excess went to the main wallet",
				"tenant_id", ev.TenantID, "invoice_id", inv.ID, "intent_id", ev.IntentID, "excess_minor", excess, "invoice_status", inv.Status)
		}
		if applied == 0 {
			return nil
		}
		source := sourcePayNow
		if ev.Source == sourceAutoPayCard {
			source = sourceAutoPayCard
		}
		return s.recordPayment(ctx, q, tx, inv, source, applied, ev.LedgerTransactionID,
			pgtype.UUID{Bytes: ev.IntentID, Valid: true}, nil)
	})
}
