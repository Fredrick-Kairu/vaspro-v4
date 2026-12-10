package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// ErrInvoicePaid: something is paid on the invoice, so a lapse can't
// clear it; its payment activates instead.
var ErrInvoicePaid = errors.New("app: the invoice has a payment")

// ErrNoProfile: the account has no billing profile yet (tenant.created
// hasn't reached billing), so it can't be invoiced.
var ErrNoProfile = errors.New("app: the account has no billing profile")

// SourceInvoice is another service's one-off invoice (task 10.5, OQ-54):
// applications' setup fee for an approved code.
type SourceInvoice struct {
	TenantID    uuid.UUID
	SourceKey   string // application_item:<id>
	Description string
	AmountMinor int64
	// PricesIncludeTax: the amount includes VAT, as quoted.
	PricesIncludeTax bool
	RevenueCode      string // sender_id, shortcode or ussd
	Currency         string
	// PaymentTermsDays is the invoice's own terms: its due date is this
	// many days from delivery (the pack's payment window).
	PaymentTermsDays int
}

// IssuedSource is the invoice a source has.
type IssuedSource struct {
	InvoiceID uuid.UUID
	Number    string
}

// sourceKeys are the keys other services may invoice under; billing's
// own (recurring:, topup:, usage:) are never theirs.
var sourceKeys = regexp.MustCompile(`^application_item:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var sourceRevenue = map[string]bool{"sender_id": true, "shortcode": true, "ussd": true}

func (r SourceInvoice) check() error {
	switch {
	case !sourceKeys.MatchString(r.SourceKey):
		return fmt.Errorf("%w: a source key is application_item:<id>", ErrValidation)
	case strings.TrimSpace(r.Description) == "" || len(r.Description) > 200:
		return fmt.Errorf("%w: a description of 1 to 200 characters", ErrValidation)
	case r.AmountMinor <= 0:
		return fmt.Errorf("%w: nothing to charge", ErrValidation)
	case !sourceRevenue[r.RevenueCode]:
		return fmt.Errorf("%w: revenue %q isn't a code's", ErrValidation, r.RevenueCode)
	case r.PaymentTermsDays < 1 || r.PaymentTermsDays > 90:
		return fmt.Errorf("%w: payment terms are 1 to 90 days", ErrValidation)
	}
	return nil
}

// IssueSourceInvoice issues a source's one-off invoice, once per source:
// a second call answers the first's. It's numbered from the invoice
// series, sent to eTIMS as the pack says, delivered by the sweep with its
// own payment terms, and posted like a rental invoice after commit. An
// account with no billing profile is ErrNoProfile.
func (s *Service) IssueSourceInvoice(ctx context.Context, req SourceInvoice) (IssuedSource, error) {
	if err := req.check(); err != nil {
		return IssuedSource{}, err
	}
	var out IssuedSource
	err := s.pool.WithTenantTx(ctx, req.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockClientBilling(ctx, req.TenantID); err != nil {
			return err
		}
		if inv, err := q.GetInvoiceBySourceKey(ctx, req.SourceKey); err == nil {
			out = IssuedSource{InvoiceID: inv.ID, Number: inv.Number.String}
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		profile, err := q.GetBillingProfile(ctx, req.TenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoProfile
		}
		if err != nil {
			return err
		}
		if req.Currency != profile.Currency {
			return fmt.Errorf("%w: the account is billed in %s, not %s", ErrValidation, profile.Currency, req.Currency)
		}
		pack, ok := s.packs[profile.CountryCode]
		if !ok || pack.Billing == nil {
			return fmt.Errorf("%w: %s", ErrNoBillingRules, profile.CountryCode)
		}
		billTo, err := billToOf(profile)
		if err != nil {
			return err
		}
		now := s.clock.Now().UTC()
		zone, err := time.LoadLocation(profile.Timezone)
		if err != nil {
			return fmt.Errorf("the profile's zone %q: %w", profile.Timezone, err)
		}
		today := domain.LocalDate(now, zone)
		period := domain.Period{Start: today, End: today.AddDate(0, 0, 1), Days: 1, Of: 1}
		id, err := ids.New()
		if err != nil {
			return err
		}
		inv, err := q.CreateDraftInvoice(ctx, store.CreateDraftInvoiceParams{ID: id, TenantID: req.TenantID,
			Kind: store.BillingInvoiceKindOneOff, SourceKey: req.SourceKey, CountryCode: profile.CountryCode,
			Currency: profile.Currency, PeriodStart: pgDate(period.Start), PeriodEnd: pgDate(period.End), BillTo: billTo})
		if err != nil {
			return fmt.Errorf("the invoice for %s: %w", req.SourceKey, err)
		}
		if err := q.SetInvoicePaymentTerms(ctx, store.SetInvoicePaymentTermsParams{Days: int16(req.PaymentTermsDays), ID: inv.ID}); err != nil { //nolint:gosec // 1 to 90
			return err
		}
		line, err := lineParams(inv, profile, pack, pendingLine{itemType: "one_off", description: strings.TrimSpace(req.Description),
			price: req.AmountMinor, inclusive: req.PricesIncludeTax, taxable: true, revenueCode: req.RevenueCode, period: period}, 1)
		if err != nil {
			return err
		}
		line.ItemID = pgtype.UUID{} // one-off lines name no item
		if _, err := q.AddInvoiceLineOnce(ctx, line); err != nil {
			return err
		}
		if err := q.RecomputeDraftTotals(ctx, inv.ID); err != nil {
			return err
		}
		if err := s.issue(ctx, q, inv, pack, store.BillingInvoiceKindOneOff, now); err != nil {
			return err
		}
		issued, err := q.GetInvoice(ctx, inv.ID)
		if err != nil {
			return err
		}
		out = IssuedSource{InvoiceID: issued.ID, Number: issued.Number.String}
		return nil
	})
	if err != nil {
		return IssuedSource{}, err
	}
	if s.ledger != nil {
		if err := s.postInvoice(ctx, req.TenantID, out.InvoiceID); err != nil {
			s.logger.WarnContext(ctx, "billing: posting a source invoice failed; the sweeper retries", "invoice_id", out.InvoiceID, "error", err)
		}
	}
	return out, nil
}

// CreditSourceInvoice clears a source's unpaid invoice when its payment
// window lapses (OQ-54): a full credit note billing raises and issues
// itself, numbered, sent to eTIMS as a refund and posted like any other.
// Once anything is paid it's ErrInvoicePaid; a second call answers the
// first's note.
func (s *Service) CreditSourceInvoice(ctx context.Context, tenant uuid.UUID, sourceKey, reason string) (uuid.UUID, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return uuid.Nil, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	var noteID uuid.UUID
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		found, err := q.GetInvoiceBySourceKey(ctx, sourceKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no invoice for %s", ErrNotFound, sourceKey)
		}
		if err != nil {
			return err
		}
		inv, err := q.GetInvoiceForUpdate(ctx, found.ID)
		if err != nil {
			return err
		}
		if id, err := q.FindLapseCreditNote(ctx, inv.ID); err == nil {
			noteID = id
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if inv.PaidMinor > 0 {
			return ErrInvoicePaid
		}
		if !domain.Creditable(string(inv.Kind), string(inv.Status)) {
			return fmt.Errorf("%w: the invoice is %s", ErrCannotCredit, inv.Status)
		}
		noteID, err = s.raiseLapseNote(ctx, q, tx, inv, reason)
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	s.logger.InfoContext(ctx, "billing: a lapsed payment window's invoice was credited", "tenant_id", tenant,
		"source_key", sourceKey, "credit_note_id", noteID)
	if s.ledger != nil {
		if err := s.postCreditNote(ctx, tenant, noteID); err != nil {
			s.logger.WarnContext(ctx, "billing: posting a credit note failed; the sweeper retries", "credit_note_id", noteID, "error", err)
		}
	}
	return noteID, nil
}

// raiseLapseNote credits what's left of every line of an unpaid invoice,
// issues the note and applies it, under the invoice's lock.
func (s *Service) raiseLapseNote(ctx context.Context, q *store.Queries, tx pgx.Tx, inv store.BillingInvoice, reason string) (uuid.UUID, error) {
	pack, ok := s.packs[inv.CountryCode]
	if !ok || pack.Billing == nil {
		return uuid.Nil, fmt.Errorf("%w: %s", ErrNoBillingRules, inv.CountryCode)
	}
	lines, err := q.ListInvoiceLines(ctx, inv.ID)
	if err != nil {
		return uuid.Nil, err
	}
	taken, err := q.CreditedByLine(ctx, store.CreditedByLineParams{InvoiceID: inv.ID, WithPending: true})
	if err != nil {
		return uuid.Nil, err
	}
	credited := map[uuid.UUID]store.CreditedByLineRow{}
	for _, c := range taken {
		credited[c.InvoiceLineID] = c
	}
	type planned struct {
		line     uuid.UUID
		net, tax int64
	}
	var plan []planned
	var net, tax int64
	for _, l := range lines {
		c := credited[l.ID]
		left := l.NetMinor - c.NetMinor
		if left <= 0 {
			continue
		}
		t, err := domain.CreditLineTax(domain.CreditableLine{NetMinor: l.NetMinor, TaxMinor: l.TaxMinor, CreditedNet: c.NetMinor,
			CreditedTax: c.TaxMinor}, left)
		if err != nil {
			return uuid.Nil, fmt.Errorf("%w: line %d: %w", ErrOverCredit, l.LineNo, err)
		}
		plan = append(plan, planned{l.ID, left, t})
		net, tax = net+left, tax+t
	}
	if net == 0 {
		return uuid.Nil, fmt.Errorf("%w: nothing is left to credit", ErrOverCredit)
	}
	id, err := ids.New()
	if err != nil {
		return uuid.Nil, err
	}
	if _, err := q.CreateLapseCreditNote(ctx, store.CreateLapseCreditNoteParams{ID: id, TenantID: inv.TenantID, InvoiceID: inv.ID,
		Reason: reason, NetMinor: net, TaxMinor: tax, ReceivableMinor: net + tax}); err != nil {
		return uuid.Nil, err
	}
	for _, p := range plan {
		lid, err := ids.New()
		if err != nil {
			return uuid.Nil, err
		}
		if err := q.InsertCreditNoteLine(ctx, store.InsertCreditNoteLineParams{ID: lid, CreditNoteID: id, TenantID: inv.TenantID,
			InvoiceLineID: p.line, NetMinor: p.net, TaxMinor: p.tax}); err != nil {
			return uuid.Nil, err
		}
	}
	n, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: inv.CountryCode, DocType: docCreditNote})
	if err != nil {
		return uuid.Nil, fmt.Errorf("the credit note series for %s: %w", inv.CountryCode, err)
	}
	etims := "not_required"
	if pack.Billing.ETIMS {
		etims = "pending"
	}
	now := s.clock.Now().UTC()
	if _, err := q.IssueCreditNote(ctx, store.IssueCreditNoteParams{ID: id, Number: pgtype.Text{String: fmt.Sprintf("%s%06d", n.Prefix, n.Value), Valid: true},
		At: pgtype.Timestamptz{Time: now, Valid: true}, EtimsStatus: pgtype.Text{String: etims, Valid: true},
		ReceivableMinor: net + tax, WalletCreditMinor: 0}); err != nil {
		return uuid.Nil, err
	}
	state := domain.InvoiceState{Status: string(inv.Status), TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor}
	paid, creditedTotal, status := domain.Credited(state, net+tax, 0)
	row, err := q.ApplyCreditToInvoice(ctx, store.ApplyCreditToInvoiceParams{ID: inv.ID, PaidMinor: paid, CreditedMinor: creditedTotal,
		Status: store.BillingInvoiceStatus(status), At: now})
	if err != nil {
		return uuid.Nil, err
	}
	if status == "paid" {
		if err := q.MarkPayLinksUsed(ctx, inv.ID); err != nil {
			return uuid.Nil, err
		}
		if err := s.releaseHolds(ctx, q, tx, row); err != nil {
			return uuid.Nil, err
		}
	}
	return id, nil
}
