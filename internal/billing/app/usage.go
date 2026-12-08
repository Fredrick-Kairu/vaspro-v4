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
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"
)

// usagePosted is the ledger's usage.posted, as billing reads it.
type usagePosted struct {
	TenantID             uuid.UUID `json:"tenant_id"`
	Environment          string    `json:"environment"`
	BatchID              uuid.UUID `json:"batch_id"`
	ServiceCode          string    `json:"service_code"`
	Currency             string    `json:"currency"`
	WindowStart          time.Time `json:"window_start"`
	Events               int64     `json:"events"`
	Tokens               string    `json:"tokens"`
	RevenueMinor         int64     `json:"revenue_minor"`
	VATMinor             int64     `json:"vat_minor"`
	VATToReceivableMinor int64     `json:"vat_to_receivable_minor"`
}

// HandleUsagePosted adds one settlement batch to the client's month
// (data model §6, task 9.5), once per event through the inbox. Sandbox
// money is never billed: its events are recorded and ignored. A batch
// for a month already invoiced goes to the next month not yet invoiced,
// and is logged (your answer of 7 Dec). A malformed event is dropped;
// no billing profile yet, or another currency, is retried, writing
// nothing, and in the end dead-lettered.
func (s *Service) HandleUsagePosted(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		s.logger.WarnContext(ctx, "billing: dropping an unreadable usage event")
		return nil
	}
	var ev usagePosted
	if err := json.Unmarshal(env.Data, &ev); err != nil || ev.TenantID == uuid.Nil || ev.TenantID != env.TenantID {
		s.logger.WarnContext(ctx, "billing: dropping a usage event that doesn't name its account consistently", "event_id", env.ID)
		return nil
	}
	if ev.Environment != "live" {
		return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
			_, err := inbox.MarkProcessed(ctx, tx, env.ID)
			return err
		})
	}
	var tokens pgtype.Numeric
	if err := tokens.Scan(ev.Tokens); err != nil || ev.ServiceCode == "" || ev.WindowStart.IsZero() ||
		ev.RevenueMinor < 0 || ev.VATMinor < 0 || ev.VATToReceivableMinor < 0 || ev.VATToReceivableMinor > ev.VATMinor || ev.Events < 0 {
		return fmt.Errorf("%w: usage.posted %s isn't a settlement batch billing can count", ErrValidation, env.ID)
	}
	return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		already, err := inbox.MarkProcessed(ctx, tx, env.ID)
		if err != nil || already {
			return err
		}
		q := store.New(tx)
		// The run issues usage invoices under the same lock, so a batch
		// never lands in a month while its invoice is being written.
		if err := q.LockClientBilling(ctx, ev.TenantID); err != nil {
			return err
		}
		profile, err := q.GetBillingProfile(ctx, ev.TenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, ev.TenantID)
		}
		if err != nil {
			return err
		}
		if ev.Currency != profile.Currency {
			return fmt.Errorf("%w: usage in %s, the account bills in %s", ErrValidation, ev.Currency, profile.Currency)
		}
		zone, err := time.LoadLocation(profile.Timezone)
		if err != nil {
			return fmt.Errorf("the profile's time zone: %w", err)
		}
		month := domain.UsageMonth(ev.WindowStart, zone)
		for {
			invoiced, err := q.InvoiceExists(ctx, domain.UsageKey(month))
			if err != nil {
				return err
			}
			if !invoiced {
				break
			}
			s.logger.WarnContext(ctx, "billing: usage for a month already invoiced goes on the next month's invoice",
				"tenant_id", ev.TenantID, "batch_id", ev.BatchID, "invoiced_month", month.Format("2006-01"))
			month = month.AddDate(0, 1, 0)
		}
		return q.AddUsageAccrual(ctx, store.AddUsageAccrualParams{
			TenantID: ev.TenantID, PeriodMonth: pgDate(month), ServiceCode: ev.ServiceCode, Currency: ev.Currency,
			Tokens: tokens, NetMinor: ev.RevenueMinor, TaxMinor: ev.VATMinor, Events: ev.Events, ReceivableMinor: ev.VATToReceivableMinor,
		})
	})
}

// issueUsageInvoices issues every month's usage invoice that's due at
// the run's instant (from the 2nd of the next month in the client's
// zone), each in the client's own transaction under its lock. It
// returns how many it issued and the clients it couldn't.
func (s *Service) issueUsageInvoices(ctx context.Context, at time.Time) (int, []clientError, error) {
	var due []store.ListUsageToInvoiceRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListUsageToInvoice(ctx, at)
		return err
	}); err != nil {
		return 0, nil, fmt.Errorf("app: finding usage to invoice: %w", err)
	}
	created := 0
	var failures []clientError
	for _, d := range due {
		ok, err := s.issueUsage(ctx, d.TenantID, d.PeriodMonth.Time, at)
		if ctx.Err() != nil {
			return created, failures, ctx.Err()
		}
		if err != nil {
			failures = append(failures, clientError{TenantID: d.TenantID, Error: err.Error()})
			s.logger.WarnContext(ctx, "issuing a usage invoice failed; the next run retries",
				"tenant_id", d.TenantID, "month", d.PeriodMonth.Time.Format("2006-01"), "error", err)
			continue
		}
		if ok {
			created++
		}
	}
	return created, failures, nil
}

// issueUsage writes and issues one month's usage invoice (your answers
// of 7 Dec): one line per service, its quantity the tokens and its
// amounts as settled; paid for what the wallets paid, partially paid
// while VAT is in the receivable. It's never posted to the ledger and
// has no payment rows: the settlements were the postings.
func (s *Service) issueUsage(ctx context.Context, tenant uuid.UUID, month, at time.Time) (bool, error) {
	created := false
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockClientBilling(ctx, tenant); err != nil {
			return err
		}
		key := domain.UsageKey(month)
		if invoiced, err := q.InvoiceExists(ctx, key); err != nil || invoiced {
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
		rows, err := q.ListUsageAccruals(ctx, pgDate(month))
		if err != nil {
			return err
		}
		var accruals []domain.UsageAccrual
		for _, r := range rows {
			if r.Currency != profile.Currency {
				return fmt.Errorf("usage in %s, the account bills in %s", r.Currency, profile.Currency)
			}
			tokens, err := r.Tokens.Value()
			if err != nil {
				return err
			}
			str, _ := tokens.(string)
			accruals = append(accruals, domain.UsageAccrual{ServiceCode: r.ServiceCode, Tokens: trimZeros(str),
				NetMinor: r.NetMinor, TaxMinor: r.TaxMinor, ReceivableMinor: r.ReceivableMinor})
		}
		bill, err := domain.UsageInvoice(month, accruals)
		if err != nil {
			return err
		}
		billTo, err := billToOf(profile)
		if err != nil {
			return err
		}
		id, err := ids.New()
		if err != nil {
			return err
		}
		end := month.AddDate(0, 1, 0)
		inv, err := q.CreateDraftInvoice(ctx, store.CreateDraftInvoiceParams{
			ID: id, TenantID: tenant, Kind: store.BillingInvoiceKindUsage, SourceKey: key, CountryCode: profile.CountryCode,
			Currency: profile.Currency, PeriodStart: pgDate(month), PeriodEnd: pgDate(end), BillTo: billTo,
		})
		if err != nil {
			return fmt.Errorf("the invoice for %s: %w", key, err)
		}
		for i, l := range bill.Lines {
			lineID, err := ids.New()
			if err != nil {
				return err
			}
			if _, err := q.AddInvoiceLine(ctx, store.AddInvoiceLineParams{
				ID: lineID, InvoiceID: inv.ID, TenantID: tenant, LineNo: int16(i + 1), ItemType: "usage", //nolint:gosec // G115: one line per service
				Description: l.Description, Quantity: numeric(l.Tokens),
				// Tokens are priced by the lots they came from, so there's no
				// one unit price: the line's net stands in for it.
				UnitPriceMinor: l.NetMinor, Proration: numeric("1"), NetMinor: l.NetMinor, TaxMinor: l.TaxMinor,
				TaxCode: pgtype.Text{String: "VAT", Valid: true}, TaxRate: numeric(domain.TaxRate(pack.Tax.VATRateBasisPoints)),
				ServicePeriod: pgtype.Range[pgtype.Date]{Lower: pgDate(month), Upper: pgDate(end),
					LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true},
				RevenueCode: pgtype.Text{String: l.ServiceCode, Valid: true},
			}); err != nil {
				return fmt.Errorf("a line of %s: %w", key, err)
			}
		}
		if err := q.RecomputeDraftTotals(ctx, inv.ID); err != nil {
			return err
		}
		if err := s.issue(ctx, q, inv, pack, store.BillingInvoiceKindUsage, at); err != nil {
			return err
		}
		if err := q.SetIssuedUsagePaid(ctx, store.SetIssuedUsagePaidParams{
			PaidMinor: bill.PaidMinor, Status: store.BillingInvoiceStatus(bill.Status), At: at, ID: inv.ID,
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("usage invoice for %s: %w", tenant, err)
	}
	return created, nil
}

// trimZeros writes a numeric(18,6) as the shortest decimal: 12.500000
// as 12.5, 380.000000 as 380.
func trimZeros(s string) string {
	for i := len(s) - 1; i > 0; i-- {
		if s[i] == '.' {
			return s[:i]
		}
		if s[i] != '0' {
			for j := 0; j < i; j++ {
				if s[j] == '.' {
					return s[:i+1]
				}
			}
			return s
		}
	}
	return s
}
