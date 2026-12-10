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
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

var (
	// ErrCannotCredit: a top-up request, a draft or a void invoice (VAL-4014).
	ErrCannotCredit = errors.New("app: the invoice can't be credited")
	// ErrOverCredit: nothing, or more than is left of a line (VAL-4034).
	ErrOverCredit = errors.New("app: more than is left to credit")
	// ErrFinanceLeadRequired: at or above the pack's threshold only a
	// finance lead approves (AUTH-4026).
	ErrFinanceLeadRequired = errors.New("app: a finance lead must approve this")
)

// CreditNoteLineRequest credits net of an invoice's line, by its number.
type CreditNoteLineRequest struct {
	LineNo   int
	NetMinor int64
}

// CreditNoteRequest is a credit note as staff raise it.
type CreditNoteRequest struct {
	InvoiceID uuid.UUID
	Reason    string
	Lines     []CreditNoteLineRequest
}

// CreditNoteLine is one line of a credit note.
type CreditNoteLine struct {
	LineNo      int
	Description string
	NetMinor    int64
	TaxMinor    int64
}

// CreditNote is a credit note as staff and clients read it.
type CreditNote struct {
	ID, TenantID, InvoiceID uuid.UUID
	InvoiceNumber           string
	Number                  string
	Reason                  string
	Status                  string
	NetMinor, TaxMinor      int64
	ReceivableMinor         int64
	WalletCreditMinor       int64
	CreatedBy               uuid.UUID
	ApprovedBy, RejectedBy  *uuid.UUID
	RejectionReason         string
	CreatedAt               time.Time
	IssuedAt                *time.Time
	Lines                   []CreditNoteLine
}

// CreditNoteCursor is where a page of credit notes continues.
type CreditNoteCursor struct {
	At time.Time
	ID uuid.UUID
}

// CreditNotePage is one page of credit notes.
type CreditNotePage struct {
	Items []CreditNote
	Next  *CreditNoteCursor
}

func toCreditNote(n store.BillingCreditNote, invoiceNumber string) CreditNote {
	out := CreditNote{ID: n.ID, TenantID: n.TenantID, InvoiceID: n.InvoiceID, InvoiceNumber: invoiceNumber, Number: n.Number.String,
		Reason: n.Reason, Status: n.Status, NetMinor: n.NetMinor, TaxMinor: n.TaxMinor, ReceivableMinor: n.ReceivableMinor,
		WalletCreditMinor: n.WalletCreditMinor, CreatedBy: uuid.UUID(n.CreatedBy.Bytes), RejectionReason: n.RejectionReason.String, CreatedAt: n.CreatedAt}
	if n.ApprovedBy.Valid {
		v := uuid.UUID(n.ApprovedBy.Bytes)
		out.ApprovedBy = &v
	}
	if n.RejectedBy.Valid {
		v := uuid.UUID(n.RejectedBy.Bytes)
		out.RejectedBy = &v
	}
	if n.IssuedAt.Valid {
		out.IssuedAt = &n.IssuedAt.Time
	}
	return out
}

func readCreditNoteLines(ctx context.Context, q *store.Queries, id uuid.UUID) ([]CreditNoteLine, error) {
	rows, err := q.ListCreditNoteLines(ctx, id)
	out := make([]CreditNoteLine, len(rows))
	for i, r := range rows {
		out[i] = CreditNoteLine{LineNo: int(r.LineNo), Description: r.Description, NetMinor: r.NetMinor, TaxMinor: r.TaxMinor}
	}
	return out, err
}

func (s *Service) staffAndStepUp(ctx context.Context, staff, session uuid.UUID) error {
	if err := s.requireStaff(ctx, staff); err != nil {
		return err
	}
	return s.requireStepUp(ctx, staff, session)
}

func (s *Service) tenantOf(ctx context.Context, find func(q *store.Queries) (uuid.UUID, error), what string) (uuid.UUID, error) {
	var tenant uuid.UUID
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		tenant, err = find(store.New(tx))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("%w: %s", ErrNotFound, what)
	}
	return tenant, err
}

// CreateCreditNote raises a credit note (task 9.9, your answers of 7
// Dec): staff with a fresh step-up and a reason, by invoice line, each
// line's VAT its own share (domain.CreditLineTax), never more than is
// left of a line once issued and pending credit notes are counted,
// under the invoice's lock. It waits for another staff member's
// approval.
func (s *Service) CreateCreditNote(ctx context.Context, staff, session uuid.UUID, req CreditNoteRequest) (CreditNote, error) {
	if err := s.staffAndStepUp(ctx, staff, session); err != nil {
		return CreditNote{}, err
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 500 {
		return CreditNote{}, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	if len(req.Lines) == 0 || len(req.Lines) > 100 {
		return CreditNote{}, fmt.Errorf("%w: 1 to 100 lines", ErrValidation)
	}
	seen := map[int]bool{}
	for _, l := range req.Lines {
		if seen[l.LineNo] {
			return CreditNote{}, fmt.Errorf("%w: line %d twice", ErrValidation, l.LineNo)
		}
		seen[l.LineNo] = true
	}
	tenant, err := s.tenantOf(ctx, func(q *store.Queries) (uuid.UUID, error) { return q.FindInvoiceTenant(ctx, req.InvoiceID) },
		"invoice "+req.InvoiceID.String())
	if err != nil {
		return CreditNote{}, err
	}
	var out CreditNote
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, req.InvoiceID)
		if err != nil {
			return err
		}
		if !domain.Creditable(string(inv.Kind), string(inv.Status)) {
			return fmt.Errorf("%w: a %s invoice that is %s", ErrCannotCredit, inv.Kind, inv.Status)
		}
		lines, err := q.ListInvoiceLines(ctx, inv.ID)
		if err != nil {
			return err
		}
		byNo := map[int]store.BillingInvoiceLine{}
		for _, l := range lines {
			byNo[int(l.LineNo)] = l
		}
		taken, err := q.CreditedByLine(ctx, store.CreditedByLineParams{InvoiceID: inv.ID, WithPending: true})
		if err != nil {
			return err
		}
		credited := map[uuid.UUID]store.CreditedByLineRow{}
		for _, c := range taken {
			credited[c.InvoiceLineID] = c
		}
		id, err := ids.New()
		if err != nil {
			return err
		}
		type planned struct {
			line     store.BillingInvoiceLine
			net, tax int64
		}
		var plan []planned
		var net, tax int64
		for _, r := range req.Lines {
			l, ok := byNo[r.LineNo]
			if !ok {
				return fmt.Errorf("%w: the invoice has no line %d", ErrValidation, r.LineNo)
			}
			c := credited[l.ID]
			t, err := domain.CreditLineTax(domain.CreditableLine{NetMinor: l.NetMinor, TaxMinor: l.TaxMinor, CreditedNet: c.NetMinor,
				CreditedTax: c.TaxMinor}, r.NetMinor)
			if err != nil {
				return fmt.Errorf("%w: line %d: %w", ErrOverCredit, r.LineNo, err)
			}
			plan = append(plan, planned{l, r.NetMinor, t})
			net, tax = net+r.NetMinor, tax+t
		}
		// Provisional: the split is decided at approval, under the lock.
		receivable, wallet := domain.CreditSplit(inv.TotalMinor-inv.PaidMinor-inv.CreditedMinor, net+tax)
		row, err := q.CreateCreditNote(ctx, store.CreateCreditNoteParams{ID: id, TenantID: tenant, InvoiceID: inv.ID, Reason: reason,
			NetMinor: net, TaxMinor: tax, ReceivableMinor: receivable, WalletCreditMinor: wallet, CreatedBy: pgtype.UUID{Bytes: staff, Valid: true}})
		if err != nil {
			return err
		}
		for _, p := range plan {
			lid, err := ids.New()
			if err != nil {
				return err
			}
			if err := q.InsertCreditNoteLine(ctx, store.InsertCreditNoteLineParams{ID: lid, CreditNoteID: id, TenantID: tenant,
				InvoiceLineID: p.line.ID, NetMinor: p.net, TaxMinor: p.tax}); err != nil {
				return err
			}
		}
		out = toCreditNote(row, inv.Number.String)
		out.Lines, err = readCreditNoteLines(ctx, q, id)
		return err
	})
	if err != nil {
		return CreditNote{}, err
	}
	s.logger.InfoContext(ctx, "billing: staff raised a credit note", "staff_id", staff, "credit_note_id", out.ID, "invoice_id", out.InvoiceID,
		"tenant_id", tenant, "net_minor", out.NetMinor, "tax_minor", out.TaxMinor, "reason", reason)
	return out, nil
}

// ApproveCreditNote issues a pending credit note (task 9.9): another
// staff member than its maker, with a fresh step-up; at or above the
// pack's reversal_finance_lead_minor only a finance lead (none: always,
// failing closed). Under the invoice's lock it's checked again against
// what's left once issued notes are counted, numbered from the credit
// note series, split between what's owed and the main wallet, and the
// invoice credited; an invoice left owing nothing releases dunning's
// holds. The ledger posting follows after commit.
func (s *Service) ApproveCreditNote(ctx context.Context, staff, session, id uuid.UUID) (CreditNote, error) {
	if err := s.staffAndStepUp(ctx, staff, session); err != nil {
		return CreditNote{}, err
	}
	tenant, err := s.tenantOf(ctx, func(q *store.Queries) (uuid.UUID, error) { return q.FindCreditNoteTenant(ctx, id) }, "credit note "+id.String())
	if err != nil {
		return CreditNote{}, err
	}
	var out CreditNote
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		head, err := q.GetCreditNote(ctx, id)
		if err != nil {
			return err
		}
		inv, err := q.GetInvoiceForUpdate(ctx, head.InvoiceID)
		if err != nil {
			return err
		}
		note, err := q.GetCreditNoteForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case note.Status != "pending_approval":
			return fmt.Errorf("%w: it is %s", ErrAlreadyDecided, note.Status)
		case note.CreatedBy.Valid && uuid.UUID(note.CreatedBy.Bytes) == staff:
			return ErrMakerCannotDecide
		case !domain.Creditable(string(inv.Kind), string(inv.Status)):
			return fmt.Errorf("%w: the invoice is %s", ErrCannotCredit, inv.Status)
		}
		pack, ok := s.packs[inv.CountryCode]
		if !ok || pack.Billing == nil {
			return fmt.Errorf("%w: %s", ErrNoBillingRules, inv.CountryCode)
		}
		gross := note.NetMinor + note.TaxMinor
		if pack.Ledger.ReversalFinanceLeadMinor == nil || gross >= *pack.Ledger.ReversalFinanceLeadMinor {
			lead, err := s.identity.IsFinanceLead(ctx, staff)
			if err != nil {
				return fmt.Errorf("app: checking a finance lead: %w", err)
			}
			if !lead {
				return ErrFinanceLeadRequired
			}
		}
		if err := s.checkCreditLeft(ctx, q, inv, note); err != nil {
			return err
		}
		n, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: inv.CountryCode, DocType: docCreditNote})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no credit note number series for %s", inv.CountryCode)
		}
		if err != nil {
			return err
		}
		etims := "not_required"
		if pack.Billing.ETIMS {
			etims = "pending"
		}
		now := s.clock.Now().UTC()
		state := domain.InvoiceState{Status: string(inv.Status), TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor}
		receivable, wallet := domain.CreditSplit(state.Outstanding(), gross)
		issued, err := q.IssueCreditNote(ctx, store.IssueCreditNoteParams{ID: id, Number: pgtype.Text{String: fmt.Sprintf("%s%06d", n.Prefix, n.Value), Valid: true},
			ApprovedBy: pgtype.UUID{Bytes: staff, Valid: true}, At: pgtype.Timestamptz{Time: now, Valid: true},
			EtimsStatus: pgtype.Text{String: etims, Valid: true}, ReceivableMinor: receivable, WalletCreditMinor: wallet})
		if err != nil {
			return err
		}
		paid, credited, status := domain.Credited(state, receivable, wallet)
		row, err := q.ApplyCreditToInvoice(ctx, store.ApplyCreditToInvoiceParams{ID: inv.ID, PaidMinor: paid, CreditedMinor: credited,
			Status: store.BillingInvoiceStatus(status), At: now})
		if err != nil {
			return err
		}
		if status == "paid" && inv.Status != store.BillingInvoiceStatusPaid {
			if err := q.MarkPayLinksUsed(ctx, inv.ID); err != nil {
				return err
			}
			if err := s.releaseHolds(ctx, q, tx, row); err != nil {
				return err
			}
		}
		out = toCreditNote(issued, inv.Number.String)
		out.Lines, err = readCreditNoteLines(ctx, q, id)
		return err
	})
	if err != nil {
		return CreditNote{}, err
	}
	s.logger.InfoContext(ctx, "billing: staff approved a credit note", "staff_id", staff, "credit_note_id", id, "tenant_id", tenant,
		"number", out.Number, "receivable_minor", out.ReceivableMinor, "wallet_credit_minor", out.WalletCreditMinor)
	if s.ledger != nil {
		if err := s.postCreditNote(ctx, tenant, id); err != nil {
			s.logger.WarnContext(ctx, "billing: posting a credit note failed; the sweeper retries", "credit_note_id", id, "error", err)
		}
	}
	return out, nil
}

// checkCreditLeft checks a pending note's lines again against what
// issued notes have taken since it was raised.
func (s *Service) checkCreditLeft(ctx context.Context, q *store.Queries, inv store.BillingInvoice, note store.BillingCreditNote) error {
	lines, err := q.ListInvoiceLines(ctx, inv.ID)
	if err != nil {
		return err
	}
	byID := map[uuid.UUID]store.BillingInvoiceLine{}
	for _, l := range lines {
		byID[l.ID] = l
	}
	taken, err := q.CreditedByLine(ctx, store.CreditedByLineParams{InvoiceID: inv.ID, WithPending: false, Exclude: note.ID})
	if err != nil {
		return err
	}
	credited := map[uuid.UUID]store.CreditedByLineRow{}
	for _, c := range taken {
		credited[c.InvoiceLineID] = c
	}
	mine, err := q.ListCreditNoteLines(ctx, note.ID)
	if err != nil {
		return err
	}
	for _, m := range mine {
		l, c := byID[m.InvoiceLineID], credited[m.InvoiceLineID]
		if m.NetMinor > l.NetMinor-c.NetMinor || m.TaxMinor > l.TaxMinor-c.TaxMinor {
			return fmt.Errorf("%w: line %d", ErrOverCredit, l.LineNo)
		}
	}
	return nil
}

// RejectCreditNote rejects a pending credit note: another staff member
// than its maker, with a fresh step-up and a reason.
func (s *Service) RejectCreditNote(ctx context.Context, staff, session, id uuid.UUID, reason string) (CreditNote, error) {
	if err := s.staffAndStepUp(ctx, staff, session); err != nil {
		return CreditNote{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return CreditNote{}, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	tenant, err := s.tenantOf(ctx, func(q *store.Queries) (uuid.UUID, error) { return q.FindCreditNoteTenant(ctx, id) }, "credit note "+id.String())
	if err != nil {
		return CreditNote{}, err
	}
	var out CreditNote
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		note, err := q.GetCreditNoteForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case note.Status != "pending_approval":
			return fmt.Errorf("%w: it is %s", ErrAlreadyDecided, note.Status)
		case note.CreatedBy.Valid && uuid.UUID(note.CreatedBy.Bytes) == staff:
			return ErrMakerCannotDecide
		}
		row, err := q.RejectCreditNote(ctx, store.RejectCreditNoteParams{ID: id, RejectedBy: pgtype.UUID{Bytes: staff, Valid: true},
			Reason: pgtype.Text{String: reason, Valid: true}, At: pgtype.Timestamptz{Time: s.clock.Now().UTC(), Valid: true}})
		if err != nil {
			return err
		}
		inv, err := q.GetInvoice(ctx, row.InvoiceID)
		if err != nil {
			return err
		}
		out = toCreditNote(row, inv.Number.String)
		out.Lines, err = readCreditNoteLines(ctx, q, id)
		return err
	})
	if err != nil {
		return CreditNote{}, err
	}
	s.logger.InfoContext(ctx, "billing: staff rejected a credit note", "staff_id", staff, "credit_note_id", id, "tenant_id", tenant, "reason", reason)
	return out, nil
}

// ListStaffCreditNotes is staff's list across clients, oldest first, by
// status (pending_approval, issued or rejected).
func (s *Service) ListStaffCreditNotes(ctx context.Context, staff uuid.UUID, status string, after *CreditNoteCursor, limit int) (CreditNotePage, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return CreditNotePage{}, err
	}
	if status != "pending_approval" && status != "issued" && status != "rejected" {
		return CreditNotePage{}, fmt.Errorf("%w: status is pending_approval, issued or rejected", ErrValidation)
	}
	if limit < 1 || limit > 100 {
		return CreditNotePage{}, fmt.Errorf("%w: a page is 1 to 100", ErrValidation)
	}
	params := store.ListStaffCreditNotesParams{Status: status, Max: int32(limit + 1)} //nolint:gosec // G115: at most 101
	if after != nil {
		params.AfterCreated, params.AfterID = after.At, after.ID
	}
	var rows []store.ListStaffCreditNotesRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListStaffCreditNotes(ctx, params)
		return err
	}); err != nil {
		return CreditNotePage{}, err
	}
	var out CreditNotePage
	for i, r := range rows {
		if i == limit {
			last := out.Items[limit-1]
			out.Next = &CreditNoteCursor{At: last.CreatedAt, ID: last.ID}
			break
		}
		out.Items = append(out.Items, toCreditNote(r.BillingCreditNote, r.InvoiceNumber.String))
	}
	return out, nil
}

// ListCreditNotes is a client's issued credit notes, newest first
// (billing:read).
func (s *Service) ListCreditNotes(ctx context.Context, user, tenant uuid.UUID, after *CreditNoteCursor, limit int) (CreditNotePage, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return CreditNotePage{}, err
	}
	if limit < 1 || limit > 100 {
		return CreditNotePage{}, fmt.Errorf("%w: a page is 1 to 100", ErrValidation)
	}
	params := store.ListTenantCreditNotesParams{FirstPage: after == nil, Max: int32(limit + 1)} //nolint:gosec // G115: at most 101
	if after != nil {
		params.AfterIssued, params.AfterID = after.At, after.ID
	}
	var out CreditNotePage
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		rows, err := q.ListTenantCreditNotes(ctx, params)
		if err != nil {
			return err
		}
		for i, r := range rows {
			if i == limit {
				last := out.Items[limit-1]
				out.Next = &CreditNoteCursor{At: *last.IssuedAt, ID: last.ID}
				break
			}
			n := toCreditNote(r.BillingCreditNote, r.InvoiceNumber.String)
			if n.Lines, err = readCreditNoteLines(ctx, q, n.ID); err != nil {
				return err
			}
			out.Items = append(out.Items, n)
		}
		return nil
	})
	return out, err
}

// PostCreditNotes is the sweeper's part for credit notes: each issued
// one the ledger hasn't got, once its invoice's issue posting is in.
func (s *Service) postCreditNotes(ctx context.Context) (int, error) {
	var due []store.ListCreditNotesToPostRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListCreditNotesToPost(ctx, postBatch)
		return err
	}); err != nil {
		return 0, fmt.Errorf("app: finding credit notes to post: %w", err)
	}
	posted := 0
	var first error
	for _, d := range due {
		if err := s.postCreditNote(ctx, d.TenantID, d.ID); err != nil {
			s.logger.WarnContext(ctx, "posting a credit note to the ledger failed; the sweeper retries", "tenant_id", d.TenantID,
				"credit_note_id", d.ID, "error", err)
			if first == nil {
				first = err
			}
			continue
		}
		posted++
	}
	return posted, first
}

// postCreditNote posts an issued credit note (data model §6): Dr revenue
// and tax payable as its lines, Cr receivable and the main wallet as
// split, type refund, key credit_note:<id>; recorded once. A rental
// invoice's credit waits for the invoice's issue posting.
func (s *Service) postCreditNote(ctx context.Context, tenant, id uuid.UUID) error {
	var note store.BillingCreditNote
	var inv store.BillingInvoice
	var rows []store.ListCreditNoteLinesRow
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if note, err = q.GetCreditNote(ctx, id); err != nil {
			return err
		}
		if inv, err = q.GetInvoice(ctx, note.InvoiceID); err != nil {
			return err
		}
		rows, err = q.ListCreditNoteLines(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if note.Status != "issued" || note.LedgerTransactionID.Valid ||
		(domain.Posted(string(inv.Kind)) && !inv.LedgerTransactionID.Valid) {
		return nil
	}
	lines := make([]domain.InvoiceLine, len(rows))
	for i, r := range rows {
		lines[i] = domain.InvoiceLine{RevenueCode: r.RevenueCode.String, NetMinor: r.NetMinor, TaxMinor: r.TaxMinor, TaxCode: r.TaxCode.String}
	}
	posting, err := domain.CreditNotePosting(lines, note.ReceivableMinor, note.WalletCreditMinor)
	if err != nil {
		return fmt.Errorf("app: credit note %s: %w", id, err)
	}
	txn, err := s.ledger.Post(ctx, adapters.Posting{TenantID: tenant, Key: "credit_note:" + id.String(), Type: "refund",
		Description: note.Number.String, ReferenceType: "credit_note", ReferenceID: id, Currency: inv.Currency, Lines: posting})
	if err != nil {
		return err
	}
	return s.recordPosting(ctx, tenant, func(q *store.Queries) (int64, error) {
		return q.SetCreditNotePosting(ctx, store.SetCreditNotePostingParams{ID: id, LedgerTransactionID: pgtype.UUID{Bytes: txn, Valid: true}})
	})
}
