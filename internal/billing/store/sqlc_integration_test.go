//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
)

// TestQueries_RoundTrip: the starter queries in a client's transaction,
// each idempotent where the data model says it must be.
func TestQueries_RoundTrip(t *testing.T) {
	db := newBillingDB(t)
	ctx := context.Background()
	tn := uuid.New()
	mustInsert(t, db.super, "number_series", row{"country_code": "KE", "doc_type": "invoice", "prefix": "VKE-INV-", "next_value": 1})

	inTenant := func(fn func(q *store.Queries) error) error {
		return asTenant(ctx, db.app, tn, func(tx pgx.Tx) error { return fn(store.New(tx)) })
	}
	date := pgtype.Date{Time: today, Valid: true}

	t.Run("a profile once", func(t *testing.T) {
		p := store.CreateBillingProfileParams{TenantID: tn, Currency: "KES", CountryCode: "KE", Timezone: "Africa/Nairobi",
			BillingEmail: "billing@example.com", BillingName: "Example Ltd"}
		wantCode(t, inTenant(func(q *store.Queries) error { _, err := q.CreateBillingProfile(ctx, p); return err }), "")
		err := inTenant(func(q *store.Queries) error { _, err := q.CreateBillingProfile(ctx, p); return err })
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a second profile: %v, want ErrNoRows", err)
		}
	})

	t.Run("an asset once per source", func(t *testing.T) {
		p := store.CreateBillableAssetParams{ID: uuid.New(), TenantID: tn, Kind: store.BillingAssetKindUssdCode, Label: "*384*12#",
			CountryCode: "KE", SourceType: "ussd_code", SourceID: uuid.New(), RevenueCode: "ussd", FeeMinor: 1000000,
			Currency: "KES", PricesIncludeTax: true, Interval: "month", BillingStartsOn: date}
		wantCode(t, inTenant(func(q *store.Queries) error { _, err := q.CreateBillableAsset(ctx, p); return err }), "")
		p.ID = uuid.New()
		if err := inTenant(func(q *store.Queries) error { _, err := q.CreateBillableAsset(ctx, p); return err }); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("the same source again: %v, want ErrNoRows", err)
		}
	})

	var invoice uuid.UUID
	t.Run("one invoice per source key", func(t *testing.T) {
		p := store.CreateDraftInvoiceParams{ID: uuid.New(), TenantID: tn, Kind: store.BillingInvoiceKindRecurring,
			SourceKey: "recurring:2026-12-01", CountryCode: "KE", Currency: "KES", BillTo: []byte(`{"name":"Example Ltd"}`)}
		wantCode(t, inTenant(func(q *store.Queries) error { _, err := q.CreateDraftInvoice(ctx, p); return err }), "")
		invoice = p.ID
		p.ID = uuid.New()
		if err := inTenant(func(q *store.Queries) error { _, err := q.CreateDraftInvoice(ctx, p); return err }); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("the same source key again: %v, want ErrNoRows", err)
		}
	})

	t.Run("lines, then issued with the next number", func(t *testing.T) {
		err := inTenant(func(q *store.Queries) error {
			if _, err := q.AddInvoiceLine(ctx, store.AddInvoiceLineParams{ID: uuid.New(), InvoiceID: invoice, TenantID: tn,
				LineNo: 1, ItemType: "one_off", Description: "Setup fee", Quantity: numeric(t, "1"), UnitPriceMinor: 1000,
				Proration: numeric(t, "1"), NetMinor: 1000, TaxCode: pgtype.Text{String: "VAT", Valid: true},
				TaxRate: numeric(t, "0.16"), TaxMinor: 160, RevenueCode: pgtype.Text{String: "ussd", Valid: true}}); err != nil {
				return err
			}
			n, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: "KE", DocType: "invoice"})
			if err != nil {
				return err
			}
			if err := q.RecomputeDraftTotals(ctx, invoice); err != nil {
				return err
			}
			inv, err := q.IssueInvoice(ctx, store.IssueInvoiceParams{ID: invoice, Number: fmt.Sprintf("%s%06d", n.Prefix, n.Value),
				IssuedAt: now, EtimsStatus: "pending"})
			if err != nil {
				return err
			}
			if inv.Number.String != "VKE-INV-000001" || inv.TotalMinor != 1160 {
				return fmt.Errorf("numbered %q, total %d", inv.Number.String, inv.TotalMinor)
			}
			return nil
		})
		wantCode(t, err, "")
	})

	t.Run("a rolled-back issue leaves no gap", func(t *testing.T) {
		_ = inTenant(func(q *store.Queries) error {
			if _, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: "KE", DocType: "invoice"}); err != nil {
				t.Fatal(err)
			}
			return errRollback
		})
		var got int64
		_ = inTenant(func(q *store.Queries) error {
			n, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: "KE", DocType: "invoice"})
			got = n.Value
			if err != nil {
				t.Fatal(err)
			}
			return errRollback
		})
		if got != 2 {
			t.Fatalf("after a rollback the next number is %d, want 2", got)
		}
	})

	t.Run("20 numbers at once are 2 to 21", func(t *testing.T) {
		var mu sync.Mutex
		seen := map[int64]bool{}
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = inTenant(func(q *store.Queries) error {
					n, err := q.NextDocumentNumber(ctx, store.NextDocumentNumberParams{CountryCode: "KE", DocType: "invoice"})
					if err != nil {
						t.Error(err)
						return err
					}
					mu.Lock()
					seen[n.Value] = true
					mu.Unlock()
					return nil
				})
			}()
		}
		wg.Wait()
		for v := int64(2); v <= 21; v++ {
			if !seen[v] {
				t.Errorf("number %d never given; got %v", v, seen)
			}
		}
	})

	t.Run("a payment once per ledger posting", func(t *testing.T) {
		p := store.RecordInvoicePaymentParams{ID: uuid.New(), InvoiceID: invoice, TenantID: tn, Source: "wallet",
			AmountMinor: 1160, LedgerTransactionID: uuid.New(), PaidAt: now}
		wantCode(t, inTenant(func(q *store.Queries) error { _, err := q.RecordInvoicePayment(ctx, p); return err }), "")
		p.ID = uuid.New()
		if err := inTenant(func(q *store.Queries) error { _, err := q.RecordInvoicePayment(ctx, p); return err }); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("the same posting again: %v, want ErrNoRows", err)
		}
	})

	t.Run("usage accrues", func(t *testing.T) {
		month := pgtype.Date{Time: today.AddDate(0, 0, 1-today.Day()), Valid: true}
		var rows []store.BillingUsageAccrual
		err := inTenant(func(q *store.Queries) error {
			for _, tokens := range []string{"380", "20.5"} {
				if err := q.AddUsageAccrual(ctx, store.AddUsageAccrualParams{TenantID: tn, PeriodMonth: month, ServiceCode: "sms",
					Currency: "KES", Tokens: numeric(t, tokens), NetMinor: 26207, TaxMinor: 4193}); err != nil {
					return err
				}
			}
			var err error
			rows, err = q.ListUsageAccruals(ctx, month)
			return err
		})
		wantCode(t, err, "")
		if len(rows) != 1 || rows[0].Batches != 2 || rows[0].NetMinor != 52414 || rows[0].TaxMinor != 8386 {
			t.Fatalf("accruals %+v", rows)
		}
		var tokens string
		if err := db.super.QueryRow(ctx, `SELECT tokens::text FROM usage_accruals WHERE tenant_id = $1`, tn).Scan(&tokens); err != nil {
			t.Fatal(err)
		}
		if tokens != "400.500000" {
			t.Fatalf("tokens %s", tokens)
		}
	})

	t.Run("a day's run claimed once", func(t *testing.T) {
		p := store.ClaimBillingRunParams{ID: uuid.New(), RunDate: date, StartedAt: now}
		if _, err := store.New(db.app).ClaimBillingRun(ctx, p); err != nil {
			t.Fatal(err)
		}
		p.ID = uuid.New()
		if _, err := store.New(db.app).ClaimBillingRun(ctx, p); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a second claim: %v, want ErrNoRows", err)
		}
	})

	t.Run("billing_system finds a pay link by its hash; another client sees nothing", func(t *testing.T) {
		hash := []byte("0123456789abcdef0123456789abcdef")
		wantCode(t, inTenant(func(q *store.Queries) error {
			_, err := q.CreatePayLink(ctx, store.CreatePayLinkParams{ID: uuid.New(), InvoiceID: invoice, TenantID: tn, TokenHash: hash, ExpiresAt: now})
			return err
		}), "")
		wantCode(t, asRole(ctx, db.app, systemRole, func(tx pgx.Tx) error {
			l, err := store.New(tx).FindPayLink(ctx, hash)
			if err == nil && l.InvoiceID != invoice {
				err = fmt.Errorf("found invoice %s", l.InvoiceID)
			}
			return err
		}), "")
		err := asTenant(ctx, db.app, uuid.New(), func(tx pgx.Tx) error {
			_, err := store.New(tx).GetInvoice(ctx, invoice)
			return err
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("another client reading the invoice: %v", err)
		}
	})
}

func numeric(t *testing.T, s string) pgtype.Numeric {
	t.Helper()
	var n pgtype.Numeric
	if err := n.Scan(s); err != nil {
		t.Fatal(err)
	}
	return n
}
