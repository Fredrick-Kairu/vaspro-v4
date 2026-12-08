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

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

// pendingLine is one line the run means to add.
type pendingLine struct {
	itemType    string // asset, subscription, topup
	itemID      uuid.UUID
	description string
	price       int64
	inclusive   bool
	taxable     bool
	revenueCode string // "" on a top-up
	period      domain.Period
}

// advance moves one item's next billing date once its invoice took it.
type advance struct {
	asset bool
	id    uuid.UUID
	next  time.Time
}

// invoiceGroup is one invoice the run writes for a client's cycle.
type invoiceGroup struct {
	key      string
	kind     store.BillingInvoiceKind
	lines    []pendingLine
	advances []advance
}

var assetNames = map[store.BillingAssetKind]string{
	store.BillingAssetKindUssdCode:           "USSD code",
	store.BillingAssetKindUssdSharedChannel:  "Shared USSD channel",
	store.BillingAssetKindUssdExtensionRange: "USSD extension range",
	store.BillingAssetKindShortcode:          "Shortcode",
	store.BillingAssetKindSenderID:           "Sender ID",
}

// billClient bills one client's cycle in its own transaction, under a
// lock on the client: its due assets and plans on the cycle's rental
// invoice, its recurring top-ups on the cycle's top-up request (OQ-47).
// It returns how many invoices it created.
func (s *Service) billClient(ctx context.Context, tenant uuid.UUID, at time.Time) (int, error) {
	created := 0
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockClientBilling(ctx, tenant); err != nil {
			return err
		}
		profile, err := q.GetBillingProfile(ctx, tenant)
		if err != nil {
			return fmt.Errorf("reading the billing profile: %w", err)
		}
		pack, ok := s.packs[profile.CountryCode]
		if !ok {
			return fmt.Errorf("%w: %s", ErrNoPack, profile.CountryCode)
		}
		if pack.Billing == nil {
			return fmt.Errorf("%w: %s", ErrNoBillingRules, profile.CountryCode)
		}
		if pack.Currency.Code != profile.Currency {
			return fmt.Errorf("the profile's currency %s isn't %s's %s", profile.Currency, pack.CountryCode, pack.Currency.Code)
		}
		zone, err := time.LoadLocation(profile.Timezone)
		if err != nil {
			return fmt.Errorf("the profile's time zone: %w", err)
		}
		day := int(profile.BillingDay)
		cycle, cycleEnd := domain.Cycle(domain.LocalDate(at, zone), day)

		groups, err := s.dueGroups(ctx, q, profile, cycle, day)
		if err != nil {
			return err
		}
		billTo, err := billToOf(profile)
		if err != nil {
			return err
		}
		for _, g := range groups {
			n, took, err := s.writeInvoice(ctx, tx, profile, pack, g, cycle, cycleEnd, billTo, at)
			if err != nil {
				return err
			}
			created += n
			if !took {
				continue
			}
			for _, a := range g.advances {
				if a.asset {
					err = q.SetAssetNextBill(ctx, store.SetAssetNextBillParams{ID: a.id, NextBillOn: pgDate(a.next)})
				} else {
					err = q.SetSubscriptionNextBill(ctx, store.SetSubscriptionNextBillParams{ID: a.id, NextBillOn: pgDate(a.next)})
				}
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("billing client %s: %w", tenant, err)
	}
	return created, nil
}

// billToOf is who an invoice is to, as the profile says at issue.
func billToOf(profile store.BillingBillingProfile) ([]byte, error) {
	return json.Marshal(map[string]string{
		"name": profile.BillingName, "email": profile.BillingEmail,
		"tax_pin": profile.TaxPin.String, "postal_address": profile.PostalAddress.String,
	})
}

// dueGroups reads the client's due items, locked, and works out each
// one's periods on this cycle's invoices.
func (s *Service) dueGroups(ctx context.Context, q *store.Queries, profile store.BillingBillingProfile, cycle time.Time, day int) ([]*invoiceGroup, error) {
	rental := &invoiceGroup{key: domain.RecurringKey(cycle), kind: store.BillingInvoiceKindRecurring}
	topup := &invoiceGroup{key: domain.TopupKey(cycle), kind: store.BillingInvoiceKindTopupRequest}

	assets, err := q.ListDueAssets(ctx, pgDate(cycle))
	if err != nil {
		return nil, err
	}
	for _, a := range assets {
		if a.Currency != profile.Currency {
			return nil, fmt.Errorf("asset %s is in %s, the client in %s", a.ID, a.Currency, profile.Currency)
		}
		var released *time.Time
		if a.ReleasedOn.Valid {
			released = &a.ReleasedOn.Time
		}
		periods, next, err := domain.DuePeriods(domain.Item{Interval: a.Interval, NextBillOn: a.NextBillOn.Time, ReleasedOn: released}, cycle, day)
		if err != nil {
			return nil, err
		}
		for _, p := range periods {
			rental.lines = append(rental.lines, pendingLine{itemType: "asset", itemID: a.ID, description: assetNames[a.Kind] + " " + a.Label,
				price: a.FeeMinor, inclusive: a.PricesIncludeTax, taxable: true, revenueCode: a.RevenueCode, period: p})
		}
		if len(periods) > 0 {
			rental.advances = append(rental.advances, advance{asset: true, id: a.ID, next: next})
		}
	}

	subs, err := q.ListDueSubscriptions(ctx, pgDate(cycle))
	if err != nil {
		return nil, err
	}
	for _, sub := range subs {
		g, line, interval := rental, pendingLine{itemType: "subscription", itemID: sub.ID, taxable: true, revenueCode: "plan"}, "month"
		if sub.Kind == "recurring_topup" {
			g, line = topup, pendingLine{itemType: "topup", itemID: sub.ID, description: "Top-up", price: sub.TopupMinor.Int64}
		} else {
			if sub.PlanCurrency.String != profile.Currency {
				return nil, fmt.Errorf("plan of subscription %s is in %s, the client in %s", sub.ID, sub.PlanCurrency.String, profile.Currency)
			}
			line.description, line.price, line.inclusive, interval = sub.PlanName.String, sub.PlanPriceMinor.Int64, sub.PlanPricesIncludeTax.Bool, sub.PlanInterval.String
		}
		var periods []domain.Period
		var next time.Time
		if sub.Kind == "recurring_topup" {
			// Whole, once, for the current cycle only (OQ-49).
			p, n, ok := domain.TopupDue(sub.NextBillOn.Time, cycle, day)
			if ok {
				periods = []domain.Period{p}
			}
			next = n
		} else {
			periods, next, err = domain.DuePeriods(domain.Item{Interval: interval, NextBillOn: sub.NextBillOn.Time}, cycle, day)
			if err != nil {
				return nil, err
			}
		}
		for _, p := range periods {
			l := line
			l.period = p
			g.lines = append(g.lines, l)
		}
		if len(periods) > 0 {
			g.advances = append(g.advances, advance{id: sub.ID, next: next})
		}
	}

	var out []*invoiceGroup
	for _, g := range []*invoiceGroup{rental, topup} {
		if len(g.lines) > 0 {
			out = append(out, g)
		}
	}
	return out, nil
}

// writeInvoice adds a group's lines to the cycle's draft, creating it if
// needed, and issues it with the next number of its series (OQ-48), in a
// savepoint. A period already billed is skipped and logged. When the
// cycle's invoice is no longer a draft, nothing is added and took is
// false, so the items wait for the next cycle. A new invoice that ends up
// with no lines isn't kept, and one that gained no line isn't issued.
func (s *Service) writeInvoice(ctx context.Context, tx pgx.Tx, profile store.BillingBillingProfile, pack *packs.Pack,
	g *invoiceGroup, cycle, cycleEnd time.Time, billTo []byte, at time.Time) (created int, took bool, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	q := store.New(sp)

	id, err := ids.New()
	if err != nil {
		return 0, false, err
	}
	isNew := true
	inv, err := q.CreateDraftInvoice(ctx, store.CreateDraftInvoiceParams{
		ID: id, TenantID: profile.TenantID, Kind: g.kind, SourceKey: g.key, CountryCode: profile.CountryCode,
		Currency: profile.Currency, PeriodStart: pgDate(cycle), PeriodEnd: pgDate(cycleEnd), BillTo: billTo,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		isNew = false
		inv, err = q.GetInvoiceBySourceKey(ctx, g.key)
	}
	if err != nil {
		return 0, false, fmt.Errorf("the invoice for %s: %w", g.key, err)
	}
	if inv.Status != store.BillingInvoiceStatusDraft {
		s.logger.InfoContext(ctx, "the cycle's invoice is already issued; its due items wait for the next cycle",
			"tenant_id", profile.TenantID, "invoice_id", inv.ID, "source_key", g.key)
		return 0, false, nil
	}

	lineNo, err := q.NextLineNo(ctx, inv.ID)
	if err != nil {
		return 0, false, err
	}
	added := 0
	for _, l := range g.lines {
		params, err := lineParams(inv, profile, pack, l, lineNo)
		if err != nil {
			return 0, false, err
		}
		n, err := q.AddInvoiceLineOnce(ctx, params)
		if err != nil {
			return 0, false, fmt.Errorf("a line of %s: %w", g.key, err)
		}
		if n == 0 {
			s.logger.WarnContext(ctx, "a period already billed was skipped",
				"tenant_id", profile.TenantID, "item_id", l.itemID, "item_type", l.itemType,
				"period_start", l.period.Start.Format(time.DateOnly), "period_end", l.period.End.Format(time.DateOnly))
			continue
		}
		added++
		lineNo++
	}
	if added == 0 {
		return 0, true, nil // the savepoint rolls back: no empty invoice, nothing issued
	}
	if err := q.RecomputeDraftTotals(ctx, inv.ID); err != nil {
		return 0, false, err
	}
	if err := s.issue(ctx, q, inv, pack, g.kind, at); err != nil {
		return 0, false, err
	}
	if err := sp.Commit(ctx); err != nil {
		return 0, false, err
	}
	if isNew {
		created = 1
	}
	return created, true, nil
}

// issue numbers a draft from its series in this transaction, so a
// rollback leaves no gap: the invoice series for tax invoices, its own
// for a top-up request, which isn't one and needs no eTIMS (OQ-48).
func (s *Service) issue(ctx context.Context, q *store.Queries, inv store.BillingInvoice, pack *packs.Pack, kind store.BillingInvoiceKind, at time.Time) error {
	doc, etims := docInvoice, "not_required"
	if pack.Billing.ETIMS {
		etims = "pending"
	}
	if kind == store.BillingInvoiceKindTopupRequest {
		doc, etims = docTopupRequest, "not_required"
	}
	n, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: inv.CountryCode, DocType: doc})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no %s number series for %s", doc, inv.CountryCode)
	}
	if err != nil {
		return err
	}
	number := fmt.Sprintf("%s%06d", n.Prefix, n.Value)
	if s.afterNumber != nil {
		if err := s.afterNumber(inv.TenantID, number); err != nil {
			return err
		}
	}
	if _, err := q.IssueInvoice(ctx, store.IssueInvoiceParams{ID: inv.ID, Number: number, IssuedAt: at, EtimsStatus: etims}); err != nil {
		return fmt.Errorf("issuing %s: %w", number, err)
	}
	return nil
}

// lineParams prices one line: a part-period's share of the price as
// quoted (OQ-48), then its net and VAT from the pack. The unit price is
// the whole period's net.
func lineParams(inv store.BillingInvoice, profile store.BillingBillingProfile, pack *packs.Pack, l pendingLine, lineNo int16) (store.AddInvoiceLineOnceParams, error) {
	rate := pack.Tax.VATRateBasisPoints
	cur := money.Currency{Code: profile.Currency, Exponent: pack.Currency.Exponent}
	charge, share, err := domain.Prorate(l.price, l.period)
	if err != nil {
		return store.AddInvoiceLineOnceParams{}, err
	}
	unit, _, err := domain.LineAmounts(l.price, l.inclusive, l.taxable, rate, cur)
	if err != nil {
		return store.AddInvoiceLineOnceParams{}, err
	}
	net, tax, err := domain.LineAmounts(charge, l.inclusive, l.taxable, rate, cur)
	if err != nil {
		return store.AddInvoiceLineOnceParams{}, err
	}
	id, err := ids.New()
	if err != nil {
		return store.AddInvoiceLineOnceParams{}, err
	}
	p := store.AddInvoiceLineOnceParams{
		ID: id, InvoiceID: inv.ID, TenantID: inv.TenantID, LineNo: lineNo, ItemType: l.itemType,
		ItemID: pgtype.UUID{Bytes: l.itemID, Valid: true}, Description: l.description, Quantity: numeric("1"),
		UnitPriceMinor: unit, Proration: numeric(share), NetMinor: net, TaxMinor: tax,
		ServicePeriod: pgtype.Range[pgtype.Date]{Lower: pgDate(l.period.Start), Upper: pgDate(l.period.End),
			LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true},
	}
	if l.taxable {
		p.TaxCode = pgtype.Text{String: "VAT", Valid: true}
		p.TaxRate = numeric(domain.TaxRate(rate))
	}
	if l.revenueCode != "" {
		p.RevenueCode = pgtype.Text{String: l.revenueCode, Valid: true}
	}
	return p, nil
}

func pgDate(t time.Time) pgtype.Date { return pgtype.Date{Time: t, Valid: true} }

// numeric is a constant decimal as a numeric column; s is always a valid
// decimal written here.
func numeric(s string) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(s)
	return n
}
