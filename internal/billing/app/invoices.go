package app

import (
	"context"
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
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

var (
	// ErrInsufficientBalance: the main wallet can't pay all of it (BAL-4001).
	ErrInsufficientBalance = errors.New("app: not enough in the main wallet")
	// ErrCannotPay: the invoice isn't one the wallet pays: paid, void, a
	// top-up request (VAL-4014).
	ErrCannotPay = errors.New("app: the invoice can't be paid from the wallet")
)

// Invoice is an invoice as a client reads it.
type Invoice struct {
	ID               uuid.UUID
	Number           string
	Kind             string
	Status           string
	Currency         string
	PeriodStart      *time.Time
	PeriodEnd        *time.Time
	SubtotalMinor    int64
	TaxMinor         int64
	TotalMinor       int64
	PaidMinor        int64
	CreditedMinor    int64
	OutstandingMinor int64
	IssuedAt         time.Time
	DueAt            *time.Time
	PaidAt           *time.Time
	VoidedAt         *time.Time
	Lines            []InvoiceLine
	Payments         []InvoicePayment
	CreditNotes      []CreditNote // issued (task 9.9)
}

// InvoiceLine is one line of an invoice.
type InvoiceLine struct {
	LineNo      int // what a credit note names (task 9.9)
	Description string
	Quantity    string
	NetMinor    int64
	TaxMinor    int64
	TaxCode     string
	PeriodStart *time.Time
	PeriodEnd   *time.Time
}

// InvoicePayment is one payment of an invoice.
type InvoicePayment struct {
	Source      string
	AmountMinor int64
	PaidAt      time.Time
}

// InvoiceCursor is where a page of invoices continues.
type InvoiceCursor struct {
	IssuedAt time.Time
	ID       uuid.UUID
}

// InvoiceFilter narrows a list of invoices.
type InvoiceFilter struct {
	Status string
	Limit  int
	Cursor *InvoiceCursor
}

// InvoicePage is a page of invoices, newest first.
type InvoicePage struct {
	Items []Invoice
	Next  *InvoiceCursor
}

var invoiceStatuses = map[string]bool{"issued": true, "partially_paid": true, "paid": true, "overdue": true, "void": true}

// ListInvoices is the account's invoices, newest first (billing:read).
func (s *Service) ListInvoices(ctx context.Context, user, tenant uuid.UUID, f InvoiceFilter) (InvoicePage, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return InvoicePage{}, err
	}
	if f.Limit < 1 || f.Limit > 100 {
		return InvoicePage{}, fmt.Errorf("%w: a page is 1 to 100 invoices", ErrValidation)
	}
	params := store.ListInvoicesParams{PageSize: int32(f.Limit)} //nolint:gosec // G115: at most 100
	if f.Status != "" {
		if !invoiceStatuses[f.Status] {
			return InvoicePage{}, fmt.Errorf("%w: unknown status %q", ErrValidation, f.Status)
		}
		params.Status = store.NullBillingInvoiceStatus{BillingInvoiceStatus: store.BillingInvoiceStatus(f.Status), Valid: true}
	}
	if f.Cursor != nil {
		params.BeforeIssued = pgtype.Timestamptz{Time: f.Cursor.IssuedAt, Valid: true}
		params.BeforeID = pgtype.UUID{Bytes: f.Cursor.ID, Valid: true}
	}
	var page InvoicePage
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListInvoices(ctx, params)
		if err != nil {
			return err
		}
		for _, r := range rows {
			page.Items = append(page.Items, toInvoice(r))
		}
		if len(rows) == f.Limit {
			last := rows[len(rows)-1]
			page.Next = &InvoiceCursor{IssuedAt: last.IssuedAt.Time, ID: last.ID}
		}
		return nil
	})
	return page, err
}

// GetInvoice is one invoice with its lines and payments (billing:read).
func (s *Service) GetInvoice(ctx context.Context, user, tenant, id uuid.UUID) (Invoice, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return Invoice{}, err
	}
	var out Invoice
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = readInvoice(ctx, store.New(tx), id)
		return err
	})
	return out, err
}

func readInvoice(ctx context.Context, q *store.Queries, id uuid.UUID) (Invoice, error) {
	row, err := q.GetInvoice(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.Status == store.BillingInvoiceStatusDraft) {
		return Invoice{}, fmt.Errorf("%w: invoice %s", ErrNotFound, id)
	}
	if err != nil {
		return Invoice{}, err
	}
	out := toInvoice(row)
	lines, err := q.ListInvoiceLines(ctx, id)
	if err != nil {
		return Invoice{}, err
	}
	for _, l := range lines {
		qty, _ := l.Quantity.Value()
		qs, _ := qty.(string)
		line := InvoiceLine{LineNo: int(l.LineNo), Description: l.Description, Quantity: trimZeros(qs), NetMinor: l.NetMinor, TaxMinor: l.TaxMinor, TaxCode: l.TaxCode.String}
		if l.ServicePeriod.Valid {
			start, end := l.ServicePeriod.Lower.Time, l.ServicePeriod.Upper.Time
			line.PeriodStart, line.PeriodEnd = &start, &end
		}
		out.Lines = append(out.Lines, line)
	}
	pays, err := q.ListInvoicePayments(ctx, id)
	if err != nil {
		return Invoice{}, err
	}
	for _, p := range pays {
		out.Payments = append(out.Payments, InvoicePayment{Source: p.Source, AmountMinor: p.AmountMinor, PaidAt: p.PaidAt})
	}
	notes, err := q.ListInvoiceCreditNotes(ctx, id)
	if err != nil {
		return Invoice{}, err
	}
	for _, n := range notes {
		cn := toCreditNote(n, out.Number)
		if cn.Lines, err = readCreditNoteLines(ctx, q, n.ID); err != nil {
			return Invoice{}, err
		}
		out.CreditNotes = append(out.CreditNotes, cn)
	}
	return out, nil
}

func toInvoice(r store.BillingInvoice) Invoice {
	opt := func(t pgtype.Timestamptz) *time.Time {
		if !t.Valid {
			return nil
		}
		v := t.Time
		return &v
	}
	date := func(d pgtype.Date) *time.Time {
		if !d.Valid {
			return nil
		}
		v := d.Time
		return &v
	}
	return Invoice{ID: r.ID, Number: r.Number.String, Kind: string(r.Kind), Status: string(r.Status), Currency: r.Currency,
		PeriodStart: date(r.PeriodStart), PeriodEnd: date(r.PeriodEnd), SubtotalMinor: r.SubtotalMinor, TaxMinor: r.TaxMinor,
		TotalMinor: r.TotalMinor, PaidMinor: r.PaidMinor, CreditedMinor: r.CreditedMinor,
		OutstandingMinor: r.TotalMinor - r.PaidMinor - r.CreditedMinor, IssuedAt: r.IssuedAt.Time,
		DueAt: opt(r.DueAt), PaidAt: opt(r.PaidAt), VoidedAt: opt(r.VoidedAt)}
}

// Payment sources (invoice_payments.source).
const (
	sourceAutoPayWallet = "auto_pay_wallet"
	sourceWallet        = "wallet"
)

// PayInvoiceFromWallet pays an open invoice's balance from the main
// wallet (billing:manage; task 9.7), all or nothing: a wallet that can't
// pay it all is BAL-4001 and nothing is written. A rental invoice whose
// issue isn't in the ledger yet is posted first.
func (s *Service) PayInvoiceFromWallet(ctx context.Context, user, tenant, id uuid.UUID) (Invoice, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return Invoice{}, err
	}
	if s.ledger == nil {
		return Invoice{}, errors.New("app: no ledger adapter for payments")
	}
	var current store.BillingInvoice
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		current, err = store.New(tx).GetInvoice(ctx, id)
		return err
	}); errors.Is(err, pgx.ErrNoRows) {
		return Invoice{}, fmt.Errorf("%w: invoice %s", ErrNotFound, id)
	} else if err != nil {
		return Invoice{}, err
	}
	if current.Kind == store.BillingInvoiceKindRecurring && !current.LedgerTransactionID.Valid && current.Status != store.BillingInvoiceStatusDraft {
		if err := s.postInvoice(ctx, tenant, id); err != nil {
			return Invoice{}, fmt.Errorf("app: posting the invoice before paying it: %w", err)
		}
	}
	by := user
	if err := s.payFromWallet(ctx, tenant, id, sourceWallet, &by, false); err != nil {
		return Invoice{}, err
	}
	var out Invoice
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = readInvoice(ctx, store.New(tx), id)
		return err
	})
	return out, err
}

// AutoPayInvoices is auto-pay's sweep (task 9.7, your answers of 7
// Dec): each open invoice of a client paying from its main wallet
// automatically, once its issue posting is in, is paid in full, or left
// for Pay now if the wallet can't pay it all; either way it's tried once.
// The ledger down leaves it for the next sweep. It returns how many it paid.
func (s *Service) AutoPayInvoices(ctx context.Context) (int, error) {
	if s.ledger == nil {
		return 0, errors.New("app: no ledger adapter for auto-pay")
	}
	var due []store.ListInvoicesToAutoPayRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListInvoicesToAutoPay(ctx, postBatch)
		return err
	}); err != nil {
		return 0, fmt.Errorf("app: finding invoices to auto-pay: %w", err)
	}
	paid := 0
	var first error
	for _, d := range due {
		ok, err := s.autoPay(ctx, d.TenantID, d.ID)
		if err != nil {
			s.logger.WarnContext(ctx, "billing: auto-pay failed; the sweeper retries", "tenant_id", d.TenantID, "invoice_id", d.ID, "error", err)
			if first == nil {
				first = err
			}
			continue
		}
		if ok {
			paid++
		}
	}
	return paid, first
}

// autoPay tries the profile's sources in order (tasks 9.7, 9.7b): the
// main wallet, all or nothing (never for a top-up request); a saved
// card, by asking payments to charge it. If none takes it, it's tried
// once all the same and left for Pay now. It reports whether the wallet
// paid it.
func (s *Service) autoPay(ctx context.Context, tenant, id uuid.UUID) (bool, error) {
	var sources []string
	var kind store.BillingInvoiceKind
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		p, err := q.GetBillingProfile(ctx, tenant)
		if err != nil {
			return err
		}
		inv, err := q.GetInvoice(ctx, id)
		sources, kind = p.AutoPaySources, inv.Kind
		return err
	}); err != nil {
		return false, err
	}
	for _, src := range sources {
		switch {
		case src == "main_wallet" && kind != store.BillingInvoiceKindTopupRequest:
			err := s.payFromWallet(ctx, tenant, id, sourceAutoPayWallet, nil, false)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, ErrInsufficientBalance) && !errors.Is(err, ErrCannotPay) {
				return false, err
			}
		case src == "card":
			asked, err := s.requestCardCharge(ctx, tenant, id, "")
			if err != nil || asked {
				return false, err
			}
		}
	}
	s.logger.InfoContext(ctx, "billing: auto-pay couldn't pay the invoice; it falls back to Pay now", "tenant_id", tenant, "invoice_id", id)
	return false, s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		return store.New(tx).MarkAutoPayAttempted(ctx, store.MarkAutoPayAttemptedParams{
			ID: id, AutoPayAttemptedAt: pgtype.Timestamptz{Time: s.clock.Now().UTC(), Valid: true}})
	})
}

// requestCardCharge asks payments to charge the profile's saved card
// for an invoice's balance (task 9.7b), once: card_charge.requested and
// the attempt, together, under the invoice's lock. Payments answers with
// invoice_payment.posted when it's paid; a declined or unusable card
// answers nothing, leaving the invoice to Pay now. A dunning step's
// retry names its attempt (task 9.8), which payments charges once too.
func (s *Service) requestCardCharge(ctx context.Context, tenant, id uuid.UUID, attempt string) (bool, error) {
	asked := false
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, id)
		if err != nil {
			return err
		}
		p, err := q.GetBillingProfile(ctx, tenant)
		if err != nil {
			return err
		}
		owed := inv.TotalMinor - inv.PaidMinor - inv.CreditedMinor
		if (attempt == "" && inv.AutoPayAttemptedAt.Valid) || !p.AutoPay || !p.AutoPayCardID.Valid || owed <= 0 ||
			(inv.Status != store.BillingInvoiceStatusIssued && inv.Status != store.BillingInvoiceStatusPartiallyPaid &&
				inv.Status != store.BillingInvoiceStatusOverdue) {
			return nil
		}
		credits := "receivable"
		if inv.Kind == store.BillingInvoiceKindTopupRequest {
			credits = "main_wallet"
		}
		now := s.clock.Now().UTC()
		eventID, err := ids.New()
		if err != nil {
			return err
		}
		data := map[string]any{
			"tenant_id": tenant, "invoice_id": id, "number": inv.Number.String, "card_id": uuid.UUID(p.AutoPayCardID.Bytes),
			"amount_minor": owed, "currency": inv.Currency, "credits": credits,
		}
		if attempt != "" {
			data["attempt"] = attempt
		}
		env, err := events.New(eventID, "card_charge.requested", 1, tenant, now, "", data)
		if err != nil {
			return err
		}
		if err := outbox.Write(ctx, tx, "invoice", id, env); err != nil {
			return err
		}
		asked = true
		return q.MarkAutoPayAttempted(ctx, store.MarkAutoPayAttemptedParams{ID: id, AutoPayAttemptedAt: pgtype.Timestamptz{Time: now, Valid: true}})
	})
	return asked, err
}

// payFromWallet pays an invoice's whole balance from the main wallet,
// under the invoice's lock, so two payments never both take it: the
// ledger's posting, then the payment, the invoice's balance and
// invoice.paid or invoice.partially_paid in the client's transaction.
// The ledger call is made holding the lock: if billing's commit fails
// after it, the next try uses the same key and the ledger replays it.
// retry: dunning trying auto-pay again (task 9.8), past its first try.
func (s *Service) payFromWallet(ctx context.Context, tenant, id uuid.UUID, source string, by *uuid.UUID, retry bool) error {
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: invoice %s", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		state := domain.InvoiceState{Status: string(inv.Status), TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor}
		if !domain.WalletMayPay(string(inv.Kind), state.Status, state.Outstanding()) {
			return fmt.Errorf("%w: a %s invoice that is %s", ErrCannotPay, inv.Kind, inv.Status)
		}
		if source == sourceAutoPayWallet {
			profile, err := q.GetBillingProfile(ctx, tenant)
			if err != nil {
				return err
			}
			if (!retry && inv.AutoPayAttemptedAt.Valid) || !profile.AutoPay || !contains(profile.AutoPaySources, "main_wallet") {
				return fmt.Errorf("%w: auto-pay is off or already tried", ErrCannotPay)
			}
		}
		// One key per invoice (§6): the wallet pays all that's owed or
		// nothing, so it never pays an invoice twice, and a retry after a
		// failed commit is the ledger's replay.
		key := "invoice_payment:wallet:" + id.String()
		amount := state.Outstanding()
		txn, err := s.ledger.Post(ctx, adapters.Posting{
			TenantID: tenant, Key: key, Type: "invoice_payment", Description: inv.Number.String,
			ReferenceType: "invoice", ReferenceID: id, Currency: inv.Currency,
			Lines: []domain.LedgerLine{{AccountType: "main_wallet", Debit: true, AmountMinor: amount}, {AccountType: "receivable", AmountMinor: amount}},
		})
		if errors.Is(err, adapters.ErrInsufficientBalance) {
			return fmt.Errorf("%w: %d owed", ErrInsufficientBalance, amount)
		}
		if err != nil {
			return err
		}
		return s.recordPayment(ctx, q, tx, inv, source, amount, txn, pgtype.UUID{}, by)
	})
}

// recordPayment records one ledger-posted payment of an invoice, once
// per ledger transaction, and moves the invoice's balance.
func (s *Service) recordPayment(ctx context.Context, q *store.Queries, tx pgx.Tx, inv store.BillingInvoice, source string,
	amount int64, txn uuid.UUID, intent pgtype.UUID, by *uuid.UUID) error {
	now := s.clock.Now().UTC()
	pid, err := ids.New()
	if err != nil {
		return err
	}
	createdBy := pgtype.UUID{}
	if by != nil {
		createdBy = pgtype.UUID{Bytes: *by, Valid: true}
	}
	if _, err := q.RecordInvoicePayment(ctx, store.RecordInvoicePaymentParams{
		ID: pid, InvoiceID: inv.ID, TenantID: inv.TenantID, Source: source, AmountMinor: amount, PaymentIntentID: intent,
		LedgerTransactionID: txn, PaidAt: now, CreatedBy: createdBy,
	}); errors.Is(err, pgx.ErrNoRows) {
		return nil // already recorded: the same ledger posting
	} else if err != nil {
		return err
	}
	state := domain.InvoiceState{Status: string(inv.Status), TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor}
	paid, status, err := domain.ApplyPayment(state, amount)
	if err != nil {
		return err
	}
	row, err := q.ApplyInvoicePayment(ctx, store.ApplyInvoicePaymentParams{PaidMinor: paid, Status: store.BillingInvoiceStatus(status), At: now, ID: inv.ID})
	if err != nil {
		return err
	}
	if status == "paid" {
		// Its Pay now link has done its work, and what it held for
		// dunning goes (task 9.8).
		if err := q.MarkPayLinksUsed(ctx, inv.ID); err != nil {
			return err
		}
		if err := s.releaseHolds(ctx, q, tx, row); err != nil {
			return err
		}
	}
	if source == sourceAutoPayWallet {
		if err := q.MarkAutoPayAttempted(ctx, store.MarkAutoPayAttemptedParams{ID: inv.ID, AutoPayAttemptedAt: pgtype.Timestamptz{Time: now, Valid: true}}); err != nil {
			return err
		}
	}
	eventType := "invoice.paid"
	data := map[string]any{
		"tenant_id": inv.TenantID, "environment": "live", "invoice_id": inv.ID, "number": inv.Number.String, "currency": inv.Currency,
		"total_minor": row.TotalMinor, "paid_minor": row.PaidMinor, "credited_minor": row.CreditedMinor, "source": source,
		"paid_at": now.Format(time.RFC3339),
	}
	if status != "paid" {
		eventType = "invoice.partially_paid"
		data["outstanding_minor"] = row.TotalMinor - row.PaidMinor - row.CreditedMinor
	}
	eventID, err := ids.New()
	if err != nil {
		return err
	}
	env, err := events.New(eventID, eventType, 1, inv.TenantID, now, "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, tx, "invoice", inv.ID, env)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
