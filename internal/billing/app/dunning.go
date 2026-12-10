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
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// ErrNotQueued: the asset isn't in the due-for-suspension queue (VAL-4033).
var ErrNotQueued = errors.New("app: the asset isn't due for suspension")

// dunningBatch is how many invoices a pass of each kind takes.
const dunningBatch = 200

// Dunning outcomes (data model §6).
const (
	outcomeSent       = "sent"
	outcomeSkipPaid   = "skipped_paid"
	outcomeSkipVoid   = "skipped_void"
	outcomeSuperseded = "superseded"
	outcomeQueued     = "queued_for_staff"
	outcomeSuspended  = "suspended"
	outcomeNoAssets   = "no_assets"
	outcomeFailed     = "failed"
)

// DunningSummary is what one pass did.
type DunningSummary struct {
	Scheduled int // invoices given their steps
	Invoices  int // invoices whose due steps ran
}

// RunDunning is dunning's sweep (task 9.8, your answers of 7 Dec), on
// every replica: it gives each open invoice with a due date its steps
// from its country's pack, then runs every step that's due, each
// invoice in its client's transaction under the invoice's lock, so a
// step runs once whichever replica gets there. One invoice's failure is
// logged and the rest carry on.
func (s *Service) RunDunning(ctx context.Context) (DunningSummary, error) {
	var sum DunningSummary
	var toSchedule []store.ListInvoicesToScheduleRow
	var due []store.ListInvoicesWithDueStepsRow
	now := s.clock.Now().UTC()
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if toSchedule, err = q.ListInvoicesToSchedule(ctx, dunningBatch); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return sum, fmt.Errorf("app: finding invoices to schedule: %w", err)
	}
	var first error
	note := func(err error, msg string, tenant, invoice uuid.UUID) {
		s.logger.WarnContext(ctx, msg, "tenant_id", tenant, "invoice_id", invoice, "error", err)
		if first == nil {
			first = err
		}
	}
	for _, r := range toSchedule {
		if err := s.scheduleDunning(ctx, r.TenantID, r.ID); err != nil {
			note(err, "billing: scheduling dunning failed; the next pass retries", r.TenantID, r.ID)
			continue
		}
		sum.Scheduled++
	}
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListInvoicesWithDueSteps(ctx, store.ListInvoicesWithDueStepsParams{Now: now, Max: dunningBatch})
		return err
	}); err != nil {
		return sum, fmt.Errorf("app: finding due steps: %w", err)
	}
	for _, r := range due {
		if err := s.dunInvoice(ctx, r.TenantID, r.InvoiceID); err != nil {
			note(err, "billing: a dunning step failed; the next pass retries", r.TenantID, r.InvoiceID)
			continue
		}
		sum.Invoices++
	}
	return sum, first
}

// scheduleDunning writes an invoice's steps once, in the client's zone
// from its pack's days.
func (s *Service) scheduleDunning(ctx context.Context, tenant, id uuid.UUID) error {
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if !inv.DueAt.Valid {
			return nil
		}
		profile, err := q.GetBillingProfile(ctx, tenant)
		if err != nil {
			return err
		}
		pack, ok := s.packs[inv.CountryCode]
		if !ok || pack.Billing == nil {
			return fmt.Errorf("%w: %s", ErrNoBillingRules, inv.CountryCode)
		}
		zone, err := time.LoadLocation(profile.Timezone)
		if err != nil {
			return fmt.Errorf("app: the client's time zone: %w", err)
		}
		d := pack.Billing.Dunning
		for _, st := range domain.DunningSchedule(inv.DueAt.Time, zone, domain.DunningDays{ReminderBefore: d.ReminderBeforeDays,
			ReminderAfter: d.ReminderAfterDays, FinalNotice: d.FinalNoticeDays, SuspendAfter: d.SuspendAfterDays}) {
			sid, err := ids.New()
			if err != nil {
				return err
			}
			if err := q.ScheduleDunningStep(ctx, store.ScheduleDunningStepParams{ID: sid, InvoiceID: id, TenantID: tenant,
				Step: st.Step, ScheduledFor: st.At}); err != nil {
				return err
			}
		}
		return nil
	})
}

// open says whether an invoice still owes something and can be paid.
func open(inv store.BillingInvoice) bool {
	switch inv.Status {
	case store.BillingInvoiceStatusIssued, store.BillingInvoiceStatusPartiallyPaid, store.BillingInvoiceStatusOverdue:
		return inv.TotalMinor-inv.PaidMinor-inv.CreditedMinor > 0
	}
	return false
}

// dueSteps reads an invoice's due, undone steps, unlocked.
func (s *Service) dueSteps(ctx context.Context, tenant, id uuid.UUID, now time.Time) ([]string, error) {
	var out []string
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListDunningSteps(ctx, id)
		for _, r := range rows {
			if !r.DoneAt.Valid && !r.ScheduledFor.After(now) {
				out = append(out, r.Step)
			}
		}
		return err
	})
	return out, err
}

// reminderToSend is a claimed reminder, sent after the transaction.
type reminderToSend struct {
	stepID uuid.UUID
	r      adapters.Reminder
}

// dunInvoice runs an invoice's due steps. Auto-pay is tried again first
// where the latest due reminder says so (outside the invoice's lock: the
// ledger is called). Then, under the lock: a paid or void invoice's
// steps are skipped; earlier reminders are superseded by the latest; the
// overdue change and the suspension are applied; the reminder is
// claimed. The reminder is emailed after commit, with a fresh Pay now
// link, at most once: a failed email is recorded, not retried.
func (s *Service) dunInvoice(ctx context.Context, tenant, id uuid.UUID) error {
	now := s.clock.Now().UTC()
	due, err := s.dueSteps(ctx, tenant, id, now)
	if err != nil || len(due) == 0 {
		return err
	}
	run, _ := domain.DueSteps(due)
	for _, step := range run {
		if domain.RetriesAutoPay(step) {
			if err := s.retryAutoPay(ctx, tenant, id, step); err != nil {
				s.logger.WarnContext(ctx, "billing: dunning's auto-pay retry failed", "tenant_id", tenant, "invoice_id", id, "step", step, "error", err)
			}
		}
	}
	var send *reminderToSend
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		inv, err := q.GetInvoiceForUpdate(ctx, id)
		if err != nil {
			return err
		}
		undone, err := q.ListUndoneDunningSteps(ctx, id)
		if err != nil {
			return err
		}
		finish := func(stepID uuid.UUID, outcome string) error {
			_, err := q.FinishDunningStep(ctx, store.FinishDunningStepParams{ID: stepID,
				DoneAt: pgtype.Timestamptz{Time: now, Valid: true}, Outcome: pgtype.Text{String: outcome, Valid: true}})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if !open(inv) {
			outcome := outcomeSkipPaid
			if inv.Status == store.BillingInvoiceStatusVoid {
				outcome = outcomeSkipVoid
			}
			for _, st := range undone {
				if err := finish(st.ID, outcome); err != nil {
					return err
				}
			}
			return nil
		}
		var dueNow []store.BillingDunningStep
		for _, st := range undone {
			if !st.ScheduledFor.After(now) {
				dueNow = append(dueNow, st)
			}
		}
		names := make([]string, len(dueNow))
		for i, st := range dueNow {
			names[i] = st.Step
		}
		_, superseded := domain.DueSteps(names)
		for _, st := range dueNow {
			switch {
			case contains(superseded, st.Step):
				if err := finish(st.ID, outcomeSuperseded); err != nil {
					return err
				}
			case st.Step == domain.StepOverdue:
				if err := s.markOverdue(ctx, q, tx, inv); err != nil {
					return err
				}
				if err := finish(st.ID, outcomeSent); err != nil {
					return err
				}
			case st.Step == domain.StepSuspend:
				outcome, err := s.suspendAssets(ctx, q, tx, inv, now)
				if err != nil {
					return err
				}
				if err := finish(st.ID, outcome); err != nil {
					return err
				}
			case domain.SendsReminder(st.Step):
				r, err := s.reminder(ctx, q, inv, st.Step)
				if err != nil {
					return err
				}
				if err := finish(st.ID, outcomeSent); err != nil {
					return err
				}
				send = &reminderToSend{stepID: st.ID, r: r}
			}
		}
		return nil
	})
	if err != nil || send == nil {
		return err
	}
	outcome := outcomeSent
	link, err := s.newPayLink(ctx, tenant, id)
	if err == nil {
		send.r.PayURL = link.URL
		err = s.mailer.SendReminder(ctx, send.r)
	}
	if err != nil {
		outcome = outcomeFailed
		s.logger.WarnContext(ctx, "billing: a dunning reminder couldn't be sent; it isn't sent again", "alert", "billing_reminder_failed",
			"tenant_id", tenant, "invoice_id", id, "step", send.r.Step, "error", err)
	}
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		return store.New(tx).SetDunningOutcome(ctx, store.SetDunningOutcomeParams{ID: send.stepID, Outcome: pgtype.Text{String: outcome, Valid: true}})
	})
}

// reminder is a reminder's content, the link added after commit.
func (s *Service) reminder(ctx context.Context, q *store.Queries, inv store.BillingInvoice, step string) (adapters.Reminder, error) {
	if s.mailer == nil {
		return adapters.Reminder{}, errors.New("app: no mailer for dunning's reminders")
	}
	profile, err := q.GetBillingProfile(ctx, inv.TenantID)
	if err != nil {
		return adapters.Reminder{}, err
	}
	zone, err := time.LoadLocation(profile.Timezone)
	if err != nil {
		return adapters.Reminder{}, err
	}
	cur := money.Currency{Code: inv.Currency, Exponent: 2}
	if p, ok := s.packs[inv.CountryCode]; ok && p.Currency.Code == inv.Currency {
		cur = p.Currency
	}
	return adapters.Reminder{To: profile.BillingEmail, BillingName: profile.BillingName, Number: inv.Number.String, Step: step,
		Owed: money.New(inv.TotalMinor-inv.PaidMinor-inv.CreditedMinor, cur).String(), DueOn: inv.DueAt.Time.In(zone).Format(time.DateOnly)}, nil
}

// markOverdue moves an open invoice to overdue, with invoice.overdue.
func (s *Service) markOverdue(ctx context.Context, q *store.Queries, tx pgx.Tx, inv store.BillingInvoice) error {
	row, err := q.MarkInvoiceOverdue(ctx, inv.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // overdue already
	}
	if err != nil {
		return err
	}
	return s.invoiceEvent(ctx, tx, "invoice.overdue", row, map[string]any{
		"tenant_id": row.TenantID, "environment": "live", "invoice_id": row.ID, "number": row.Number.String, "currency": row.Currency,
		"due_at": row.DueAt.Time.UTC().Format(time.RFC3339), "outstanding_minor": row.TotalMinor - row.PaidMinor - row.CreditedMinor,
	})
}

func (s *Service) invoiceEvent(ctx context.Context, tx pgx.Tx, eventType string, inv store.BillingInvoice, data map[string]any) error {
	eventID, err := ids.New()
	if err != nil {
		return err
	}
	env, err := events.New(eventID, eventType, 1, inv.TenantID, s.clock.Now().UTC(), "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, tx, "invoice", inv.ID, env)
}

// suspendAssets is the last step: each unreleased asset the invoice
// bills that isn't held already is suspended (the pack's auto_suspend)
// or put in staff's queue; one held by another invoice stays held by
// it. The outcome is what holds them, or no_assets.
func (s *Service) suspendAssets(ctx context.Context, q *store.Queries, tx pgx.Tx, inv store.BillingInvoice, now time.Time) (string, error) {
	assets, err := q.ListInvoiceAssetsForUpdate(ctx, inv.ID)
	if err != nil {
		return "", err
	}
	if len(assets) == 0 {
		return outcomeNoAssets, nil
	}
	pack, ok := s.packs[inv.CountryCode]
	auto := ok && pack.Billing != nil && pack.Billing.AutoSuspend
	at := pgtype.Timestamptz{Time: now, Valid: true}
	invoice := pgtype.UUID{Bytes: inv.ID, Valid: true}
	for _, a := range assets {
		if a.Status != "active" || a.SuspensionDueAt.Valid {
			continue // held already
		}
		if auto {
			row, err := q.SuspendAsset(ctx, store.SuspendAssetParams{ID: a.ID, At: at, InvoiceID: invoice})
			if err != nil {
				return "", err
			}
			if err := s.assetEvent(ctx, tx, "asset.suspended", row, map[string]any{"invoice_id": inv.ID,
				"suspended_at": now.Format(time.RFC3339), "suspended_by": nil}); err != nil {
				return "", err
			}
			continue
		}
		row, err := q.QueueAssetForSuspension(ctx, store.QueueAssetForSuspensionParams{ID: a.ID, Since: at, InvoiceID: invoice})
		if err != nil {
			return "", err
		}
		if err := s.internalAssetEvent(ctx, tx, "asset.due_for_suspension", row, map[string]any{
			"tenant_id": row.TenantID, "asset_id": row.ID, "kind": row.Kind, "invoice_id": inv.ID, "since": now.Format(time.RFC3339),
			"source_type": row.SourceType, "source_id": row.SourceID}); err != nil {
			return "", err
		}
	}
	if auto {
		return outcomeSuspended, nil
	}
	return outcomeQueued, nil
}

// internalAssetEvent writes an internal event about an asset.
func (s *Service) internalAssetEvent(ctx context.Context, tx pgx.Tx, eventType string, a store.BillingBillableAsset, data map[string]any) error {
	id, err := ids.New()
	if err != nil {
		return err
	}
	env, err := events.New(id, eventType, 1, a.TenantID, s.clock.Now().UTC(), "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, tx, "billable_asset", a.ID, env)
}

// releaseHolds runs when an invoice is paid or voided, under its lock:
// each asset it holds is held by another open invoice past its
// suspension step that bills it, if there is one; otherwise it leaves
// the queue, or is reactivated with asset.reactivated, at once.
func (s *Service) releaseHolds(ctx context.Context, q *store.Queries, tx pgx.Tx, inv store.BillingInvoice) error {
	held, err := q.ListAssetsHeldBy(ctx, pgtype.UUID{Bytes: inv.ID, Valid: true})
	if err != nil {
		return err
	}
	for _, a := range held {
		other, err := q.FindOtherHoldingInvoice(ctx, store.FindOtherHoldingInvoiceParams{Exclude: inv.ID, AssetID: pgtype.UUID{Bytes: a.ID, Valid: true}})
		switch {
		case err == nil:
			if err := q.HoldAssetFor(ctx, store.HoldAssetForParams{ID: a.ID, InvoiceID: pgtype.UUID{Bytes: other, Valid: true}}); err != nil {
				return err
			}
			s.logger.InfoContext(ctx, "billing: an asset stays held by another unpaid invoice", "tenant_id", a.TenantID, "asset_id", a.ID,
				"paid_invoice_id", inv.ID, "invoice_id", other)
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		row, err := q.ReactivateAsset(ctx, a.ID)
		if err != nil {
			return err
		}
		if a.Status == "suspended" {
			if err := s.assetEvent(ctx, tx, "asset.reactivated", row, map[string]any{"invoice_id": inv.ID,
				"reactivated_at": s.clock.Now().UTC().Format(time.RFC3339)}); err != nil {
				return err
			}
		}
	}
	return nil
}

// retryAutoPay is dunning trying auto-pay again (your answer of 7 Dec):
// the main wallet, all or nothing (never for a top-up request), then the
// saved card, asked once for this step.
func (s *Service) retryAutoPay(ctx context.Context, tenant, id uuid.UUID, step string) error {
	var profile store.BillingBillingProfile
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		profile, err = store.New(tx).GetBillingProfile(ctx, tenant)
		return err
	}); err != nil || !profile.AutoPay || s.ledger == nil {
		return err
	}
	for _, src := range profile.AutoPaySources {
		switch src {
		case "main_wallet":
			err := s.payFromWallet(ctx, tenant, id, sourceAutoPayWallet, nil, true)
			if err == nil {
				return nil
			}
			if !errors.Is(err, ErrInsufficientBalance) && !errors.Is(err, ErrCannotPay) {
				return err
			}
		case "card":
			asked, err := s.requestCardCharge(ctx, tenant, id, step)
			if err != nil || asked {
				return err
			}
		}
	}
	return nil
}

// QueuedAsset is an asset in staff's due-for-suspension queue.
type QueuedAsset struct {
	Asset         Asset
	TenantID      uuid.UUID
	InvoiceID     uuid.UUID
	InvoiceNumber string
	Currency      string
	OwedMinor     int64
	Since         time.Time
}

// SuspensionCursor is where a page of the queue continues.
type SuspensionCursor struct {
	Since time.Time
	ID    uuid.UUID
}

// SuspensionPage is one page of the queue.
type SuspensionPage struct {
	Items []QueuedAsset
	Next  *SuspensionCursor
}

// ListSuspensionQueue is staff's due-for-suspension queue (task 9.8),
// oldest first, across clients, with each invoice's number and balance.
func (s *Service) ListSuspensionQueue(ctx context.Context, staff uuid.UUID, after *SuspensionCursor, limit int) (SuspensionPage, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return SuspensionPage{}, err
	}
	if limit < 1 || limit > 100 {
		return SuspensionPage{}, fmt.Errorf("%w: a page is 1 to 100", ErrValidation)
	}
	params := store.ListSuspensionQueueParams{Max: int32(limit + 1)} //nolint:gosec // G115: at most 101
	if after != nil {
		params.AfterSince, params.AfterID = after.Since, after.ID
	}
	var rows []store.ListSuspensionQueueRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListSuspensionQueue(ctx, params)
		return err
	}); err != nil {
		return SuspensionPage{}, err
	}
	var out SuspensionPage
	for i, r := range rows {
		if i == limit {
			last := out.Items[limit-1]
			out.Next = &SuspensionCursor{Since: last.Since, ID: last.Asset.ID}
			break
		}
		a := store.BillingBillableAsset{ID: r.ID, TenantID: r.TenantID, Kind: r.Kind, Label: r.Label, CountryCode: r.CountryCode,
			OperatorCode: r.OperatorCode, SourceType: r.SourceType, SourceID: r.SourceID, RevenueCode: r.RevenueCode, FeeMinor: r.FeeMinor,
			Currency: r.Currency, PricesIncludeTax: r.PricesIncludeTax, Interval: r.Interval, Status: r.Status,
			BillingStartsOn: r.BillingStartsOn, NextBillOn: r.NextBillOn, ReleasedOn: r.ReleasedOn}
		out.Items = append(out.Items, QueuedAsset{Asset: toAsset(a), TenantID: r.TenantID, InvoiceID: uuid.UUID(r.SuspensionInvoiceID.Bytes),
			InvoiceNumber: r.InvoiceNumber.String, Currency: r.InvoiceCurrency, OwedMinor: r.InvoiceOwedMinor, Since: r.SuspensionDueAt.Time})
	}
	return out, nil
}

// ConfirmSuspension suspends a queued asset (staff, fresh step-up, a
// reason; task 9.8), with asset.suspended naming the staff member.
func (s *Service) ConfirmSuspension(ctx context.Context, staff, session, assetID uuid.UUID, reason string) (Asset, error) {
	return s.decideSuspension(ctx, staff, session, assetID, reason, true)
}

// DismissSuspension takes an asset out of the queue and keeps it
// running (staff, fresh step-up, a reason).
func (s *Service) DismissSuspension(ctx context.Context, staff, session, assetID uuid.UUID, reason string) (Asset, error) {
	return s.decideSuspension(ctx, staff, session, assetID, reason, false)
}

func (s *Service) decideSuspension(ctx context.Context, staff, session, assetID uuid.UUID, reason string, suspend bool) (Asset, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return Asset{}, err
	}
	if err := s.requireStepUp(ctx, staff, session); err != nil {
		return Asset{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return Asset{}, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	var tenant uuid.UUID
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		tenant, err = store.New(tx).FindAssetTenant(ctx, assetID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, fmt.Errorf("%w: asset %s", ErrNotFound, assetID)
	}
	if err != nil {
		return Asset{}, err
	}
	var out Asset
	var invoice uuid.UUID
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		a, err := q.GetAssetForUpdate(ctx, assetID)
		if err != nil {
			return err
		}
		if !a.SuspensionDueAt.Valid {
			return fmt.Errorf("%w: it is %s and not queued", ErrNotQueued, a.Status)
		}
		invoice = uuid.UUID(a.SuspensionInvoiceID.Bytes)
		now := s.clock.Now().UTC()
		if !suspend {
			row, err := q.ReactivateAsset(ctx, assetID)
			out = toAsset(row)
			return err
		}
		row, err := q.SuspendAsset(ctx, store.SuspendAssetParams{ID: assetID, At: pgtype.Timestamptz{Time: now, Valid: true}, InvoiceID: a.SuspensionInvoiceID})
		if err != nil {
			return err
		}
		out = toAsset(row)
		return s.assetEvent(ctx, tx, "asset.suspended", row, map[string]any{"invoice_id": invoice,
			"suspended_at": now.Format(time.RFC3339), "suspended_by": staff})
	})
	if err != nil {
		return Asset{}, err
	}
	msg := "billing: staff dismissed an asset's suspension"
	if suspend {
		msg = "billing: staff suspended an asset"
	}
	s.logger.InfoContext(ctx, msg, "staff_id", staff, "asset_id", assetID, "tenant_id", tenant, "invoice_id", invoice, "reason", reason)
	return out, nil
}
