package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// postBatch is how many invoices one sweep posts at most.
const postBatch = 100

// PostInvoices is the posting sweeper (data model §6, task 9.6): every
// issued rental invoice the ledger hasn't got gets its issue posting,
// and every voided one its void, the issue first. Postings are made
// after billing's own transactions commit, keyed so a repeat is the
// ledger's replay, so any number of sweeps may run at once. One that
// fails is logged and left for the next sweep. It returns how many
// invoices it posted, and the first failure.
func (s *Service) PostInvoices(ctx context.Context) (int, error) {
	if s.ledger == nil {
		return 0, errors.New("app: no ledger adapter for postings")
	}
	var due []store.ListInvoicesToPostRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListInvoicesToPost(ctx, postBatch)
		return err
	}); err != nil {
		return 0, fmt.Errorf("app: finding invoices to post: %w", err)
	}
	posted := 0
	var first error
	for _, d := range due {
		if err := s.postInvoice(ctx, d.TenantID, d.ID); err != nil {
			s.logger.WarnContext(ctx, "posting an invoice to the ledger failed; the sweeper retries",
				"tenant_id", d.TenantID, "invoice_id", d.ID, "error", err)
			if first == nil {
				first = err
			}
			continue
		}
		posted++
	}
	// Credit notes, once their invoice's issue is posted (task 9.9).
	n, err := s.postCreditNotes(ctx)
	if first == nil {
		first = err
	}
	return posted + n, first
}

// postInvoice makes the postings an invoice is missing: its issue
// (key invoice:<invoice>), then, when voided, the issue's mirror (key
// invoice_void:<invoice>), each recorded on the invoice once.
func (s *Service) postInvoice(ctx context.Context, tenant, id uuid.UUID) error {
	var inv store.BillingInvoice
	var rows []store.BillingInvoiceLine
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if inv, err = q.GetInvoice(ctx, id); err != nil {
			return err
		}
		rows, err = q.ListInvoiceLines(ctx, id)
		return err
	}); err != nil {
		return fmt.Errorf("app: reading invoice %s: %w", id, err)
	}
	if inv.Kind != store.BillingInvoiceKindRecurring || inv.Status == store.BillingInvoiceStatusDraft {
		return nil // usage invoices and top-up requests aren't posted (§6)
	}
	lines := make([]domain.InvoiceLine, len(rows))
	for i, r := range rows {
		lines[i] = domain.InvoiceLine{RevenueCode: r.RevenueCode.String, NetMinor: r.NetMinor, TaxMinor: r.TaxMinor, TaxCode: r.TaxCode.String}
	}
	issue, err := domain.IssuePosting(lines)
	if err != nil {
		return fmt.Errorf("app: invoice %s: %w", id, err)
	}
	p := adapters.Posting{TenantID: tenant, Description: inv.Number.String, ReferenceType: "invoice", ReferenceID: id, Currency: inv.Currency}

	issueID := uuid.UUID(inv.LedgerTransactionID.Bytes)
	if !inv.LedgerTransactionID.Valid {
		p.Key, p.Type, p.Lines = "invoice:"+id.String(), "invoice", issue
		if issueID, err = s.ledger.Post(ctx, p); err != nil {
			return err
		}
		if err := s.recordPosting(ctx, tenant, func(q *store.Queries) (int64, error) {
			return q.SetInvoicePosting(ctx, store.SetInvoicePostingParams{ID: id, LedgerTransactionID: pgtype.UUID{Bytes: issueID, Valid: true}})
		}); err != nil {
			return err
		}
	}
	if inv.Status != store.BillingInvoiceStatusVoid || inv.VoidTransactionID.Valid {
		return nil
	}
	p.Key, p.Type, p.Lines, p.Voids = "invoice_void:"+id.String(), "reversal", domain.VoidPosting(issue), &issueID
	voidID, err := s.ledger.Post(ctx, p)
	if err != nil {
		return err
	}
	return s.recordPosting(ctx, tenant, func(q *store.Queries) (int64, error) {
		return q.SetInvoiceVoidPosting(ctx, store.SetInvoiceVoidPostingParams{ID: id, VoidTransactionID: pgtype.UUID{Bytes: voidID, Valid: true}})
	})
}

func (s *Service) recordPosting(ctx context.Context, tenant uuid.UUID, set func(q *store.Queries) (int64, error)) error {
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := set(store.New(tx)) // 0 rows: a concurrent sweep recorded the same (replayed) posting
		return err
	})
}

// VoidedInvoice is an invoice as voided.
type VoidedInvoice struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	Number     string
	Status     string
	VoidReason string
	VoidedBy   uuid.UUID
	VoidedAt   time.Time
}

// VoidInvoice voids an issued invoice (OQ-45; your answers of 7 Dec):
// staff only, with a fresh step-up and a reason; only while nothing is
// paid or credited and before eTIMS has accepted it, otherwise a credit
// note corrects it (ErrCannotVoid). invoice.voided goes to the client
// in the same transaction; the void posting follows after commit, and
// the sweeper retries it if the ledger is down.
func (s *Service) VoidInvoice(ctx context.Context, staff, session, id uuid.UUID, reason string) (VoidedInvoice, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return VoidedInvoice{}, err
	}
	if err := s.requireStepUp(ctx, staff, session); err != nil {
		return VoidedInvoice{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return VoidedInvoice{}, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	var tenant uuid.UUID
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		tenant, err = store.New(tx).FindInvoiceTenant(ctx, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return VoidedInvoice{}, fmt.Errorf("%w: invoice %s", ErrNotFound, id)
	}
	if err != nil {
		return VoidedInvoice{}, err
	}

	var out VoidedInvoice
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case inv.Status != store.BillingInvoiceStatusIssued && inv.Status != store.BillingInvoiceStatusOverdue:
			return fmt.Errorf("%w: it is %s", ErrCannotVoid, inv.Status)
		case inv.PaidMinor > 0 || inv.CreditedMinor > 0:
			return fmt.Errorf("%w: part of it is paid or credited; correct it with a credit note", ErrCannotVoid)
		case inv.EtimsStatus.String == "accepted":
			return fmt.Errorf("%w: KRA has accepted it; correct it with a credit note", ErrCannotVoid)
		}
		now := s.clock.Now().UTC()
		row, err := q.VoidInvoice(ctx, store.VoidInvoiceParams{
			ID: id, VoidedAt: pgtype.Timestamptz{Time: now, Valid: true}, VoidReason: pgtype.Text{String: reason, Valid: true},
			VoidedBy: pgtype.UUID{Bytes: staff, Valid: true},
		})
		if err != nil {
			return err
		}
		if err := q.RevokeActivePayLinks(ctx, id); err != nil {
			return err
		}
		if err := s.releaseHolds(ctx, q, tx, row); err != nil { // task 9.8
			return err
		}
		out = VoidedInvoice{ID: row.ID, TenantID: row.TenantID, Number: row.Number.String, Status: string(row.Status),
			VoidReason: reason, VoidedBy: staff, VoidedAt: now}
		eventID, err := ids.New()
		if err != nil {
			return err
		}
		env, err := events.New(eventID, "invoice.voided", 1, tenant, now, "", map[string]any{
			"tenant_id": tenant, "environment": "live", "invoice_id": id, "number": out.Number,
			"reason": reason, "voided_by": staff, "voided_at": now.Format(time.RFC3339),
		})
		if err != nil {
			return err
		}
		return outbox.Write(ctx, tx, "invoice", id, env)
	})
	if err != nil {
		return VoidedInvoice{}, err
	}
	s.logger.InfoContext(ctx, "billing: staff voided an invoice", "staff_id", staff, "invoice_id", id, "tenant_id", tenant)
	if s.ledger != nil {
		if err := s.postInvoice(ctx, tenant, id); err != nil {
			s.logger.WarnContext(ctx, "posting a void to the ledger failed; the sweeper retries",
				"tenant_id", tenant, "invoice_id", id, "error", err)
		}
	}
	return out, nil
}
