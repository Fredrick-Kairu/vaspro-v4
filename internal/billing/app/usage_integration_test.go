//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
)

// batch is a usage.posted a test sends.
type batch struct {
	env         string // live or sandbox
	currency    string
	service     string
	windowStart string // RFC 3339
	tokens      string
	revenue     int64
	vat         int64
	toReceivabe int64 // VAT-exclusive: what the main wallet couldn't cover
	inclusive   bool
}

func usagePosted(t *testing.T, tenant uuid.UUID, b batch) []byte {
	t.Helper()
	if b.env == "" {
		b.env = "live"
	}
	if b.currency == "" {
		b.currency = "KES"
	}
	if b.service == "" {
		b.service = "sms"
	}
	start, err := time.Parse(time.RFC3339, b.windowStart)
	if err != nil {
		t.Fatal(err)
	}
	value := b.revenue + b.vat
	if !b.inclusive {
		value = b.revenue
	}
	env, err := events.New(uuid.New(), "usage.posted", 1, tenant, start.Add(5*time.Minute), "", map[string]any{
		"tenant_id": tenant, "environment": b.env, "account_id": uuid.New(), "batch_id": uuid.New(), "transaction_id": uuid.New(),
		"service_code": b.service, "currency": b.currency, "window_start": start.Format(time.RFC3339),
		"window_end": start.Add(5 * time.Minute).Format(time.RFC3339), "events": 380, "tokens": b.tokens,
		"value_minor": value, "revenue_minor": b.revenue, "vat_minor": b.vat, "vat_inclusive": b.inclusive,
		"vat_from_main_minor":     map[bool]int64{true: 0, false: b.vat - b.toReceivabe}[b.inclusive],
		"vat_to_receivable_minor": b.toReceivabe, "holds": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(env)
	return raw
}

type accrualRow struct {
	Tokens               string
	Net, Tax, Receivable int64
	Batches              int
	Events               int64
}

func (h *harness) accrual(t *testing.T, tenant uuid.UUID, month, service string) (accrualRow, bool) {
	t.Helper()
	var a accrualRow
	err := h.super.QueryRow(context.Background(), `SELECT tokens::text, net_minor, tax_minor, receivable_minor, batches, events
		FROM usage_accruals WHERE tenant_id = $1 AND period_month = $2 AND service_code = $3`, tenant, month, service).
		Scan(&a.Tokens, &a.Net, &a.Tax, &a.Receivable, &a.Batches, &a.Events)
	if err != nil {
		return accrualRow{}, false
	}
	return a, true
}

// TestUsage_Accruals: usage.posted adds each settlement batch once to
// its month in the client's zone (data model §6, task 9.5); sandbox is
// ignored; what can't be applied is retried, writing nothing.
func TestUsage_Accruals(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)

	t.Run("a redelivered event counts once", func(t *testing.T) {
		ev := usagePosted(t, c.id, batch{windowStart: "2026-11-30T20:55:00Z", tokens: "380", revenue: 26207, vat: 4193, inclusive: true})
		for range 3 {
			if err := h.svc.HandleUsagePosted(ctx, ev); err != nil {
				t.Fatal(err)
			}
		}
		got, ok := h.accrual(t, c.id, "2026-11-01", "sms")
		if !ok || got != (accrualRow{Tokens: "380.000000", Net: 26207, Tax: 4193, Batches: 1, Events: 380}) {
			t.Fatalf("November's accrual %+v", got)
		}
		again := usagePosted(t, c.id, batch{windowStart: "2026-11-15T10:00:00Z", tokens: "2.5", revenue: 172, vat: 28, inclusive: true})
		warmPool(t, h.app, 10)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := h.svc.HandleUsagePosted(ctx, again); err != nil {
					t.Errorf("concurrent copy: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
		got, _ = h.accrual(t, c.id, "2026-11-01", "sms")
		if got != (accrualRow{Tokens: "382.500000", Net: 26379, Tax: 4221, Batches: 2, Events: 760}) {
			t.Fatalf("after 20 copies of a second batch: %+v", got)
		}
	})

	t.Run("months in the client's zone", func(t *testing.T) {
		// 21:00 UTC on 30 Nov is already 1 Dec in Nairobi.
		if err := h.svc.HandleUsagePosted(ctx, usagePosted(t, c.id, batch{windowStart: "2026-11-30T21:00:00Z", tokens: "1", revenue: 69, vat: 11, inclusive: true})); err != nil {
			t.Fatal(err)
		}
		if got, ok := h.accrual(t, c.id, "2026-12-01", "sms"); !ok || got.Net != 69 {
			t.Fatalf("December's accrual %+v, %v", got, ok)
		}
		if got, _ := h.accrual(t, c.id, "2026-11-01", "sms"); got.Net != 26379 {
			t.Fatalf("the batch went to November too: %+v", got)
		}
	})

	t.Run("sandbox is ignored", func(t *testing.T) {
		ev := usagePosted(t, c.id, batch{env: "sandbox", currency: "XTS", windowStart: "2026-11-20T10:00:00Z", tokens: "5", revenue: 400, inclusive: true})
		if err := h.svc.HandleUsagePosted(ctx, ev); err != nil {
			t.Fatal(err)
		}
		if n := h.count(t, `SELECT count(*) FROM usage_accruals WHERE currency = 'XTS'`); n != 0 {
			t.Fatal("sandbox usage accrued")
		}
		var e events.Envelope
		_ = json.Unmarshal(ev, &e)
		if n := h.count(t, `SELECT count(*) FROM processed_events WHERE event_id = $1`, e.ID); n != 1 {
			t.Fatal("the sandbox event isn't recorded as processed")
		}
	})

	t.Run("refusals write nothing", func(t *testing.T) {
		before := h.count(t, `SELECT count(*) FROM usage_accruals`)
		stranger := uuid.New()
		noProfile := usagePosted(t, stranger, batch{windowStart: "2026-11-20T10:00:00Z", tokens: "1", revenue: 69, vat: 11, inclusive: true})
		if err := h.svc.HandleUsagePosted(ctx, noProfile); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("no billing profile: %v, want a retry", err)
		}
		if err := h.svc.HandleUsagePosted(ctx, usagePosted(t, c.id, batch{currency: "UGX", windowStart: "2026-11-20T10:00:00Z",
			tokens: "1", revenue: 69, inclusive: true})); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("another currency: %v", err)
		}
		if got := h.count(t, `SELECT count(*) FROM usage_accruals`); got != before {
			t.Fatal("a refused event accrued")
		}
		// A malformed event, or one naming another account than its
		// envelope, is dropped.
		if err := h.svc.HandleUsagePosted(ctx, []byte("{")); err != nil {
			t.Fatalf("malformed: %v", err)
		}
		var e events.Envelope
		_ = json.Unmarshal(usagePosted(t, c.id, batch{windowStart: "2026-11-20T10:00:00Z", tokens: "1", revenue: 69, vat: 11, inclusive: true}), &e)
		e.TenantID = uuid.New()
		mismatched, _ := json.Marshal(e)
		if err := h.svc.HandleUsagePosted(ctx, mismatched); err != nil {
			t.Fatalf("mismatched: %v", err)
		}
		if got := h.count(t, `SELECT count(*) FROM usage_accruals`); got != before {
			t.Fatal("a dropped event accrued")
		}
		// Retried once the profile exists, it accrues.
		h.exec(t, `INSERT INTO billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name)
			VALUES ($1, 'KES', 'KE', 'Africa/Nairobi', 'billing@example.com', 'Example Ltd')`, stranger)
		if err := h.svc.HandleUsagePosted(ctx, noProfile); err != nil {
			t.Fatal(err)
		}
		if _, ok := h.accrual(t, stranger, "2026-11-01", "sms"); !ok {
			t.Fatal("the retry didn't accrue")
		}
	})
}

// TestUsage_MonthlyInvoice: the run issues a month's usage invoice from
// the 2nd of the next month in the client's zone (your answers of 7
// Dec): one line per service, issued paid, never posted to the ledger;
// partially paid while VAT is left in the receivable; once.
func TestUsage_MonthlyInvoice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	inclusive, exclusive, idle := h.client(t, "KE", 15), h.client(t, "KE", 15), h.client(t, "KE", 15)
	send := func(c client, b batch) {
		t.Helper()
		if err := h.svc.HandleUsagePosted(ctx, usagePosted(t, c.id, b)); err != nil {
			t.Fatal(err)
		}
	}
	send(inclusive, batch{windowStart: "2026-11-03T08:00:00Z", tokens: "380", revenue: 26207, vat: 4193, inclusive: true})
	send(inclusive, batch{windowStart: "2026-11-30T20:55:00Z", tokens: "100", revenue: 6897, vat: 1103, inclusive: true})
	send(inclusive, batch{service: "whatsapp", windowStart: "2026-11-10T08:00:00Z", tokens: "12.5", revenue: 1078, vat: 172, inclusive: true})
	send(exclusive, batch{windowStart: "2026-11-03T08:00:00Z", tokens: "380", revenue: 30400, vat: 4864, toReceivabe: 3864})
	// December's first batch doesn't belong on November's invoice.
	send(inclusive, batch{windowStart: "2026-11-30T21:00:00Z", tokens: "1", revenue: 69, vat: 11, inclusive: true})

	run(t, h, dec1) // 1 Dec in Nairobi: too early
	if n := h.count(t, `SELECT count(*) FROM invoices WHERE kind = 'usage'`); n != 0 {
		t.Fatalf("%d usage invoices on 1 Dec", n)
	}
	run(t, h, "2026-12-01T21:30:00Z") // 00:30 on 2 Dec in Nairobi
	wantInvoices(t, h.invoices(t, inclusive), []invoice{{Kind: "usage", Status: "paid", SourceKey: "usage:2026-11",
		PeriodStart: "2026-11-01", PeriodEnd: "2026-12-01", Subtotal: 34182, Tax: 5468, Total: 39650,
		Lines: []string{"usage [2026-11-01,2026-12-01) 33104+5296", "usage [2026-11-01,2026-12-01) 1078+172"}}})
	wantInvoices(t, h.invoices(t, exclusive), []invoice{{Kind: "usage", Status: "partially_paid", SourceKey: "usage:2026-11",
		PeriodStart: "2026-11-01", PeriodEnd: "2026-12-01", Subtotal: 30400, Tax: 4864, Total: 35264,
		Lines: []string{"usage [2026-11-01,2026-12-01) 30400+4864"}}})
	if got := h.invoices(t, idle); len(got) != 0 {
		t.Fatalf("a client with no usage was invoiced: %+v", got)
	}

	inv := h.invoices(t, inclusive)[0]
	var paid int64
	var paidAt *time.Time
	var etims, numberPrefix string
	if err := h.super.QueryRow(ctx, `SELECT paid_minor, paid_at, etims_status, left(number, 8) FROM invoices WHERE id = $1`, inv.ID).
		Scan(&paid, &paidAt, &etims, &numberPrefix); err != nil {
		t.Fatal(err)
	}
	if paid != 39650 || paidAt == nil || etims != "pending" || numberPrefix != "VKE-INV-" {
		t.Fatalf("paid %d at %v, eTIMS %s, number %s", paid, paidAt, etims, numberPrefix)
	}
	var lines []string
	rows, err := h.super.Query(ctx, `SELECT description || '|' || quantity::text || '|' || revenue_code || '|' || tax_code
		FROM invoice_lines WHERE invoice_id = $1 ORDER BY line_no`, inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		lines = append(lines, s)
	}
	rows.Close()
	if strings.Join(lines, "; ") != "SMS usage, November 2026|480.000000|sms|VAT; WhatsApp usage, November 2026|12.500000|whatsapp|VAT" {
		t.Fatalf("lines %v", lines)
	}
	var exPaid int64
	var exPaidAt *time.Time
	if err := h.super.QueryRow(ctx, `SELECT paid_minor, paid_at FROM invoices WHERE tenant_id = $1`, exclusive.id).Scan(&exPaid, &exPaidAt); err != nil {
		t.Fatal(err)
	}
	if exPaid != 31400 || exPaidAt != nil {
		t.Fatalf("partially paid: %d at %v, want 31400 and no paid time", exPaid, exPaidAt)
	}
	if n, err := h.svc.PostInvoices(ctx); err != nil || n != 0 || len(h.ledger.Postings()) != 0 {
		t.Fatalf("a usage invoice was posted: %d, %v, %+v", n, err, h.ledger.Postings())
	}
	if n := h.count(t, `SELECT count(*) FROM invoice_payments`); n != 0 {
		t.Fatalf("%d payment rows for usage invoices", n)
	}

	// Later runs issue nothing more for November.
	run(t, h, "2026-12-02T21:30:00Z")
	if n := h.count(t, `SELECT count(*) FROM invoices WHERE kind = 'usage'`); n != 2 {
		t.Fatalf("%d usage invoices after a later run", n)
	}

	t.Run("a late batch goes to the next month", func(t *testing.T) {
		send(inclusive, batch{windowStart: "2026-11-29T10:00:00Z", tokens: "10", revenue: 690, vat: 110, inclusive: true})
		if got, _ := h.accrual(t, inclusive.id, "2026-11-01", "sms"); got.Net != 33104 {
			t.Fatalf("November's accrual changed after its invoice: %+v", got)
		}
		if got, _ := h.accrual(t, inclusive.id, "2026-12-01", "sms"); got.Net != 69+690 || got.Batches != 2 {
			t.Fatalf("December's accrual %+v, want the late batch added", got)
		}
		if !strings.Contains(h.logs.String(), "usage for a month already invoiced") {
			t.Fatal("the late batch isn't logged")
		}
	})
}
