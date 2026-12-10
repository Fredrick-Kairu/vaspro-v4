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

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// Reasons the client is told.
const (
	lapseReason     = "Payment window lapsed"
	lapsedItem      = "Not paid within the payment window"
	unpaidSuspended = "Suspended for an unpaid invoice"
)

// sourceKey is the item's key in billing (task 10.5).
func sourceKey(item uuid.UUID) string { return "application_item:" + item.String() }

// revenueOf is billing's revenue line for a kind.
var revenueOf = map[domain.Kind]string{domain.KindSenderID: "sender_id", domain.KindShortcode: "shortcode", domain.KindUSSDCode: "ussd"}

// RunPayments, on every replica: invoices live approved networks' setup
// fees through billing (once per item: billing answers a source's own
// invoice again), then lapses windows that ended unpaid (OQ-54): billing
// clears the invoice with a credit note, then the item lapses and its
// option is released. An account billing has no profile for, billing
// down, or an invoice with a payment waits for the next sweep.
func (s *Service) RunPayments(ctx context.Context) (int, error) {
	now := s.Clock.Now().UTC()
	var toInvoice, due []store.ApplicationsApplicationItem
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if toInvoice, err = q.ListAwaitingInvoice(ctx, sweepBatch); err != nil {
			return err
		}
		due, err = q.ListWindowsDue(ctx, store.ListWindowsDueParams{Now: now, Max: sweepBatch})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("app: finding payments' work: %w", err)
	}
	done := 0
	for _, it := range toInvoice {
		if err := s.invoice(ctx, it); err != nil {
			s.Logger.WarnContext(ctx, "applications: invoicing a setup fee failed; the next sweep tries again",
				"tenant_id", it.TenantID, "item_id", it.ID, "error", err)
			continue
		}
		done++
	}
	for _, it := range due {
		ok, err := s.lapse(ctx, it, now)
		if err != nil {
			s.Logger.WarnContext(ctx, "applications: lapsing a payment window failed; the next sweep tries again",
				"tenant_id", it.TenantID, "item_id", it.ID, "error", err)
			continue
		}
		if ok {
			done++
		}
	}
	return done, nil
}

// invoice asks billing for the item's setup fee's invoice and records it.
func (s *Service) invoice(ctx context.Context, it store.ApplicationsApplicationItem) error {
	var row store.ApplicationsApplication
	var opt store.ApplicationsMnoOption
	err := s.Pool.WithTenantTx(ctx, it.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if row, err = q.GetApplication(ctx, it.ApplicationID); err != nil {
			return err
		}
		opt, err = q.GetOption(ctx, uuid.UUID(it.ChosenOptionID.Bytes))
		return err
	})
	if err != nil {
		return fmt.Errorf("reading the item: %w", err)
	}
	window := 0
	if p, ok := s.Packs[row.CountryCode]; ok && p.Applications != nil {
		window = p.Applications.PaymentWindowDays
	}
	invoice, err := s.Billing.IssueSourceInvoice(ctx, adapters.SourceInvoice{TenantID: it.TenantID, SourceKey: sourceKey(it.ID),
		Description: fmt.Sprintf("%s %s on %s: setup fee", kindName[domain.Kind(row.Kind)], opt.Code, it.Network),
		AmountMinor: opt.SetupFeeMinor, PricesIncludeTax: opt.PricesIncludeTax, RevenueCode: revenueOf[domain.Kind(row.Kind)],
		Currency: opt.Currency, PaymentTermsDays: window})
	if errors.Is(err, adapters.ErrNoBillingProfile) {
		s.Logger.InfoContext(ctx, "applications: billing has no profile for the account yet; invoicing waits", "tenant_id", it.TenantID)
		return nil
	}
	if err != nil {
		return err
	}
	return s.Pool.WithTenantTx(ctx, it.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).SetItemInvoice(ctx, store.SetItemInvoiceParams{InvoiceID: invoice, ID: it.ID})
		return err
	})
}

var kindName = map[domain.Kind]string{domain.KindSenderID: "Sender ID", domain.KindShortcode: "Shortcode", domain.KindUSSDCode: "USSD code"}

// lapse clears an ended window's invoice and lapses its item; an invoice
// with a payment waits for invoice.paid.
func (s *Service) lapse(ctx context.Context, it store.ApplicationsApplicationItem, now time.Time) (bool, error) {
	err := s.Billing.CreditSourceInvoice(ctx, it.TenantID, sourceKey(it.ID), lapseReason)
	if errors.Is(err, adapters.ErrInvoicePaid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lapsed := false
	err = s.Pool.WithTenantTx(ctx, it.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, Caller{}, it.ApplicationID)
		if err != nil {
			return err
		}
		i := indexOfNetwork(items, it.Network)
		if i < 0 || items[i].State != store.ApplicationsItemStateApprovedAwaitingPayment {
			return nil
		}
		ref, err := reference(ctx, q, row.ID)
		if err != nil {
			return err
		}
		if _, err := q.ReleaseOptions(ctx, it.ID); err != nil {
			return err
		}
		why := lapsedItem
		m := s.newMover(tx, q, row, items, ref, now)
		if err := m.move(ctx, i, domain.EventLapse, domain.ActorSystem, uuid.Nil, &why); err != nil {
			return err
		}
		lapsed = true
		return nil
	})
	return lapsed, err
}

// activate moves items[i] to active on payment and, for a live
// application, announces the billable asset to billing in the same
// transaction (data model §13): its recurring fee, from the client's
// date of payment.
func (m *mover) activate(ctx context.Context, i int) error {
	if err := m.move(ctx, i, domain.EventPay, domain.ActorSystem, uuid.Nil, nil); err != nil {
		return err
	}
	if m.app.Environment != EnvLive {
		return nil
	}
	it := m.items[i]
	opt, err := m.q.GetOption(ctx, uuid.UUID(it.ChosenOptionID.Bytes))
	if err != nil {
		return fmt.Errorf("app: reading the chosen option: %w", err)
	}
	network := it.Network
	data := map[string]any{
		"tenant_id": it.TenantID, "asset_type": "application_item", "source_id": it.ID, "kind": string(m.app.Kind),
		"label": opt.Code, "country_code": m.app.CountryCode, "operator_code": &network,
		"revenue_code": revenueOf[domain.Kind(m.app.Kind)], "currency": opt.Currency, "fee_minor": opt.RecurringFeeMinor,
		"prices_include_tax": opt.PricesIncludeTax, "interval": opt.Interval,
		"billing_starts_on": m.now.In(m.loc).Format(time.DateOnly),
	}
	env, err := events.New(newID(), "billable_asset.activated", 1, it.TenantID, m.now, "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, m.tx, "application_item", it.ID, env)
}

// HandleBillingEvent applies one of billing's events, once (the inbox), to
// the network item it's about: an invoice's delivery starts the window,
// its payment activates, an asset's suspension and reactivation move it.
// An unreadable event, or one about something else, is acknowledged.
func (s *Service) HandleBillingEvent(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil || env.TenantID == uuid.Nil {
		s.Logger.WarnContext(ctx, "applications: dropping an unreadable billing event")
		return nil
	}
	var d struct {
		TenantID      uuid.UUID `json:"tenant_id"`
		InvoiceID     uuid.UUID `json:"invoice_id"`
		DueAt         time.Time `json:"due_at"`
		TotalMinor    int64     `json:"total_minor"`
		PaidMinor     int64     `json:"paid_minor"`
		CreditedMinor int64     `json:"credited_minor"`
		SourceType    string    `json:"source_type"`
		SourceID      uuid.UUID `json:"source_id"`
	}
	if err := json.Unmarshal(env.Data, &d); err != nil || d.TenantID != env.TenantID {
		s.Logger.WarnContext(ctx, "applications: dropping a billing event that doesn't name its account consistently", "event_id", env.ID)
		return nil
	}
	var item uuid.UUID
	switch env.Type {
	case "invoice.issued", "invoice.paid":
		found, err := s.itemByInvoice(ctx, d.InvoiceID)
		if err != nil || found == uuid.Nil {
			return err
		}
		item = found
	case "asset.suspended", "asset.reactivated":
		if d.SourceType != "application_item" {
			return nil
		}
		item = d.SourceID
	default:
		return nil
	}
	return s.Pool.WithTenantTx(ctx, env.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		seen, err := inbox.MarkProcessed(ctx, tx, env.ID)
		if err != nil || seen {
			return err
		}
		it, err := q.GetItemForUpdate(ctx, item)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // not this account's
		}
		if err != nil {
			return err
		}
		if env.Type == "invoice.issued" {
			_, err := q.SetPaymentDue(ctx, store.SetPaymentDueParams{DueAt: d.DueAt, ID: it.ID})
			return err
		}
		if env.Type == "invoice.paid" && (d.PaidMinor <= 0 || d.CreditedMinor >= d.TotalMinor) {
			return nil // cleared by a credit note, not paid
		}
		row, items, err := lockApplication(ctx, q, Caller{}, it.ApplicationID)
		if err != nil {
			return err
		}
		i := indexOfNetwork(items, it.Network)
		ref, err := reference(ctx, q, row.ID)
		if err != nil {
			return err
		}
		m := s.newMover(tx, q, row, items, ref, s.Clock.Now().UTC())
		state := domain.State(items[i].State)
		switch {
		case env.Type == "invoice.paid" && state == domain.StateAwaitingPayment:
			return m.activate(ctx, i)
		case env.Type == "asset.suspended" && state == domain.StateActive:
			why := unpaidSuspended
			return m.move(ctx, i, domain.EventSuspend, domain.ActorSystem, uuid.Nil, &why)
		case env.Type == "asset.reactivated" && state == domain.StateSuspended:
			by, err := m.suspendedBy(ctx, i)
			if err != nil {
				return err
			}
			if by != domain.ActorSystem {
				s.Logger.InfoContext(ctx, "applications: billing reactivated an asset staff suspended; it stays suspended",
					"tenant_id", it.TenantID, "item_id", it.ID)
				return nil // staff's suspension is staff's to lift (OQ-56)
			}
			return m.move(ctx, i, domain.EventReactivate, domain.ActorSystem, uuid.Nil, nil)
		}
		if env.Type == "invoice.paid" {
			s.Logger.WarnContext(ctx, "applications: an invoice was paid for an item no longer awaiting payment",
				"tenant_id", it.TenantID, "item_id", it.ID, "state", state)
		}
		return nil
	})
}

// itemByInvoice finds the item an invoice is for, across clients; none is
// uuid.Nil (another service's invoice).
func (s *Service) itemByInvoice(ctx context.Context, invoice uuid.UUID) (uuid.UUID, error) {
	var item uuid.UUID
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		it, err := store.New(tx).FindItemByInvoice(ctx, pgtype.UUID{Bytes: invoice, Valid: true})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		item = it.ID
		return nil
	})
	return item, err
}
