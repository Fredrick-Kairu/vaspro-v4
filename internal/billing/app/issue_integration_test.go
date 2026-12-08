//go:build integration

package app_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

// TestProration_OnInvoices: OQ-48 on the invoices the run issues. An
// asset added on 10 Dec is charged 22/31 on January's invoice, then the
// cycle ahead; one released on 20 Dec, 19/31 on December's.
func TestProration_OnInvoices(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	added := h.asset(t, c, "*384*20#", 1000000, true, "2026-12-10")
	gone := h.asset(t, c, "*384*21#", 1000000, true, "2026-12-01")
	h.exec(t, `UPDATE billable_assets SET status = 'released', released_on = '2026-12-20' WHERE id = $1`, gone)

	run(t, h, dec1)
	run(t, h, "2026-12-31T21:30:00Z")
	wantInvoices(t, h.invoices(t, c), []invoice{
		{Kind: "recurring", Status: "issued", SourceKey: "recurring:2026-12-01", PeriodStart: "2026-12-01", PeriodEnd: "2027-01-01",
			Subtotal: 528365, Tax: 84538, Total: 612903, Lines: []string{"asset [2026-12-01,2026-12-20) 528365+84538"}},
		{Kind: "recurring", Status: "issued", SourceKey: "recurring:2027-01-01", PeriodStart: "2027-01-01", PeriodEnd: "2027-02-01",
			Subtotal: 1473860, Tax: 235817, Total: 1709677, Lines: []string{
				"asset [2026-12-10,2027-01-01) 611791+97886",
				"asset [2027-01-01,2027-02-01) 862069+137931",
			}},
	})
	for item, want := range map[uuid.UUID]string{added: "0.709677,1.000000", gone: "0.612903"} {
		var got, units string
		if err := h.super.QueryRow(context.Background(), `SELECT string_agg(proration::text, ',' ORDER BY lower(service_period)),
			string_agg(unit_price_minor::text, ',' ORDER BY lower(service_period)) FROM invoice_lines WHERE item_id = $1`, item).Scan(&got, &units); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("shares %s, want %s", got, want)
		}
		// The unit price is the whole period's net; the line's net is its share.
		for _, u := range strings.Split(units, ",") {
			if u != "862069" {
				t.Errorf("unit price %s, want the whole period's 862069", u)
			}
		}
	}
}

// TestIssue_FiftyInParallel: 50 clients billed at once get consecutive
// numbers with no gaps and no duplicates.
func TestIssue_FiftyInParallel(t *testing.T) {
	h := newHarness(t)
	var clients []client
	for i := range 50 {
		c := h.client(t, "KE", 1)
		h.asset(t, c, fmt.Sprintf("*384*%d#", 100+i), 100000, true, "2026-12-01")
		clients = append(clients, c)
	}
	warmPool(t, h.app, 10) // the pool's size: 50 goroutines share it
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, len(clients))
	for i, c := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = app.BillClient(context.Background(), h.svc, c.id, at(dec1))
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
	}
	seen := map[string]bool{}
	for _, c := range clients {
		for _, inv := range h.invoices(t, c) {
			if seen[inv.Number] {
				t.Fatalf("%s given twice", inv.Number)
			}
			seen[inv.Number] = true
		}
	}
	for i := 1; i <= 50; i++ {
		if n := fmt.Sprintf("VKE-INV-%06d", i); !seen[n] {
			t.Fatalf("%s never given; got %d numbers", n, len(seen))
		}
	}
	if n := h.count(t, `SELECT next_value FROM number_series WHERE country_code = 'KE' AND doc_type = 'invoice'`); n != 51 {
		t.Fatalf("the series' next value is %d, want 51", n)
	}
}

// TestIssue_FailureLeavesNoGap: a client whose billing fails after it
// took its number rolls the number back; the next issued takes it.
func TestIssue_FailureLeavesNoGap(t *testing.T) {
	h := newHarness(t)
	var clients []client
	for range 3 {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*30#", 100000, true, "2026-12-01")
		clients = append(clients, c)
	}
	failing := clients[1].id
	app.SetAfterNumber(h.svc, func(tenant uuid.UUID, number string) error {
		if tenant == failing {
			return errors.New("failed after taking " + number)
		}
		return nil
	})
	sum := run(t, h, dec1)
	if sum.ClientsBilled != 2 || sum.ClientsFailed != 1 {
		t.Fatalf("the run: %+v", sum)
	}
	app.SetAfterNumber(h.svc, nil)
	run(t, h, "2026-12-01T21:30:00Z")
	var got []string
	for _, c := range clients {
		inv := h.invoices(t, c)
		if len(inv) != 1 {
			t.Fatalf("invoices %+v", inv)
		}
		got = append(got, inv[0].Number)
	}
	seen := map[string]bool{}
	for _, n := range got {
		seen[n] = true
	}
	if !seen["VKE-INV-000001"] || !seen["VKE-INV-000002"] || !seen["VKE-INV-000003"] {
		t.Fatalf("numbers %v, want 1, 2 and 3", got)
	}
	if n := h.count(t, `SELECT count(*) FROM invoices WHERE tenant_id = $1 AND number = 'VKE-INV-000003'`, failing); n != 1 {
		t.Fatalf("the failed client's invoice isn't the third: %v", got)
	}
}

// TestRun_CountryWithoutBillingRules: a client in a country whose pack
// has no billing block fails, recorded, with nothing issued and no
// number taken.
func TestRun_CountryWithoutBillingRules(t *testing.T) {
	h := newHarness(t)
	noBilling := *h.packs["KE"]
	noBilling.CountryCode, noBilling.Billing = "TZ", nil
	h.packs["TZ"] = &noBilling
	tz := h.client(t, "TZ", 1)
	h.asset(t, tz, "*150*2#", 100000, true, "2026-12-01")
	ke := h.client(t, "KE", 1)
	h.asset(t, ke, "*384*31#", 100000, true, "2026-12-01")
	sum := run(t, h, dec1)
	if sum.ClientsBilled != 1 || sum.ClientsFailed != 1 || len(h.invoices(t, tz)) != 0 {
		t.Fatalf("the run: %+v, TZ's invoices %+v", sum, h.invoices(t, tz))
	}
	if inv := h.invoices(t, ke); len(inv) != 1 || inv[0].Number != "VKE-INV-000001" {
		t.Fatalf("KE's invoices %+v", inv)
	}
}

// TestSyncNumberSeries: each pack's three series, seeded once; a second
// sync keeps the next value; a changed prefix applies to the next number.
func TestSyncNumberSeries(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if n := h.count(t, `SELECT count(*) FROM number_series WHERE country_code = 'KE' AND next_value = 1 AND
		(doc_type, prefix) IN (('invoice', 'VKE-INV-'), ('credit_note', 'VKE-CN-'), ('topup_request', 'VKE-TR-'))`); n != 3 {
		t.Fatalf("%d of KE's 3 series seeded", n)
	}
	h.exec(t, `UPDATE number_series SET next_value = 42 WHERE doc_type = 'invoice'`)
	changed := *h.packs["KE"]
	billingRules := *changed.Billing
	billingRules.InvoicePrefix = "VKE-I-"
	changed.Billing = &billingRules
	h.packs["KE"] = &changed
	if err := h.svc.SyncNumberSeries(ctx); err != nil {
		t.Fatal(err)
	}
	if n := h.count(t, `SELECT count(*) FROM number_series WHERE doc_type = 'invoice' AND next_value = 42 AND prefix = 'VKE-I-'`); n != 1 {
		t.Fatal("a second sync reset the next value or ignored the new prefix")
	}
}
