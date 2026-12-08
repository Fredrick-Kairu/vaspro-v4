//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

// Nairobi is UTC+3: 21:30 UTC is 00:30 the next day there.
func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

const dec1 = "2026-11-30T21:30:00Z" // 1 Dec 00:30 in Nairobi

func run(t *testing.T, h *harness, when string) app.RunSummary {
	t.Helper()
	sum, err := h.svc.RunBilling(context.Background(), at(when))
	if err != nil {
		t.Fatalf("run at %s: %v", when, err)
	}
	return sum
}

func wantInvoices(t *testing.T, got []invoice, want []invoice) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d invoices, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Kind != w.Kind || g.Status != w.Status || g.SourceKey != w.SourceKey || g.Subtotal != w.Subtotal ||
			g.Tax != w.Tax || g.Total != w.Total || g.PeriodStart != w.PeriodStart || g.PeriodEnd != w.PeriodEnd ||
			strings.Join(g.Lines, " | ") != strings.Join(w.Lines, " | ") {
			t.Fatalf("invoice %d\n got %+v\nwant %+v", i, g, w)
		}
	}
}

// TestRun_TwiceForOneDay: the billing run's idempotency. The second run
// for a day doesn't run; a later day's run finds nothing more to bill;
// each client has one rental invoice and one top-up request per cycle.
func TestRun_TwiceForOneDay(t *testing.T) {
	h := newHarness(t)
	a := h.client(t, "KE", 1)
	b := h.client(t, "KE", 1)
	ussd := h.asset(t, a, "*384*12#", 1000000, true, "2026-12-01")
	sub := h.subscribe(t, a, h.plan(t, "Support", "month", 500000), "2026-12-01")
	top := h.recurringTopup(t, a, 1000000, "2026-12-01")
	h.asset(t, b, "*384*99#", 1000000, false, "2026-12-01")

	wantA := []invoice{
		{Kind: "recurring", Status: "issued", SourceKey: "recurring:2026-12-01", PeriodStart: "2026-12-01", PeriodEnd: "2027-01-01",
			Subtotal: 1293103, Tax: 206897, Total: 1500000, Lines: []string{
				"asset [2026-12-01,2027-01-01) 862069+137931",
				"subscription [2026-12-01,2027-01-01) 431034+68966",
			}},
		{Kind: "topup_request", Status: "issued", SourceKey: "topup:2026-12-01", PeriodStart: "2026-12-01", PeriodEnd: "2027-01-01",
			Subtotal: 1000000, Tax: 0, Total: 1000000, Lines: []string{"topup [2026-12-01,2027-01-01) 1000000+0"}},
	}
	wantB := []invoice{
		{Kind: "recurring", Status: "issued", SourceKey: "recurring:2026-12-01", PeriodStart: "2026-12-01", PeriodEnd: "2027-01-01",
			Subtotal: 1000000, Tax: 160000, Total: 1160000, Lines: []string{"asset [2026-12-01,2027-01-01) 1000000+160000"}},
	}

	first := run(t, h, dec1)
	if !first.Ran || !first.Finished || first.ClientsBilled != 2 || first.ClientsFailed != 0 || first.InvoicesCreated != 3 {
		t.Fatalf("the first run: %+v", first)
	}
	if !first.RunDate.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("run date %s, want the UTC date", first.RunDate)
	}
	wantInvoices(t, h.invoices(t, a), wantA)
	wantInvoices(t, h.invoices(t, b), wantB)
	if n := h.count(t, `SELECT count(*) FROM billable_assets WHERE id = $1 AND next_bill_on = '2027-01-01'`, ussd); n != 1 {
		t.Fatal("the asset's next billing date didn't move to 1 Jan")
	}
	if n := h.count(t, `SELECT count(*) FROM subscriptions WHERE id IN ($1, $2) AND next_bill_on = '2027-01-01'`, sub, top); n != 2 {
		t.Fatal("the subscriptions' next billing dates didn't move to 1 Jan")
	}

	// Issued at once, numbered: the two rental invoices from the invoice
	// series, the top-up request from its own.
	numbers := func() map[string]string {
		got := map[string]string{}
		for _, c := range []client{a, b} {
			for _, inv := range h.invoices(t, c) {
				got[c.id.String()+" "+inv.SourceKey] = inv.Number
			}
		}
		return got
	}
	issued := numbers()
	rental := []string{issued[a.id.String()+" recurring:2026-12-01"], issued[b.id.String()+" recurring:2026-12-01"]}
	if !(rental[0] == "VKE-INV-000001" && rental[1] == "VKE-INV-000002" || rental[0] == "VKE-INV-000002" && rental[1] == "VKE-INV-000001") ||
		issued[a.id.String()+" topup:2026-12-01"] != "VKE-TR-000001" {
		t.Fatalf("numbers %v", issued)
	}
	if n := h.count(t, `SELECT count(*) FROM invoices WHERE etims_status = 'pending' AND kind = 'recurring'`); n != 2 {
		t.Fatal("KE's rental invoices aren't pending eTIMS")
	}
	if n := h.count(t, `SELECT count(*) FROM invoices WHERE etims_status = 'not_required' AND kind = 'topup_request'`); n != 1 {
		t.Fatal("the top-up request isn't eTIMS not_required")
	}

	again := run(t, h, dec1)
	if again.Ran {
		t.Fatalf("a second run for the same day ran: %+v", again)
	}
	next := run(t, h, "2026-12-01T21:30:00Z")
	if !next.Ran || next.ClientsBilled != 0 || next.InvoicesCreated != 0 {
		t.Fatalf("the next day's run: %+v", next)
	}
	wantInvoices(t, h.invoices(t, a), wantA)
	wantInvoices(t, h.invoices(t, b), wantB)

	if after := numbers(); len(after) != len(issued) || after[a.id.String()+" topup:2026-12-01"] != issued[a.id.String()+" topup:2026-12-01"] ||
		after[b.id.String()+" recurring:2026-12-01"] != issued[b.id.String()+" recurring:2026-12-01"] {
		t.Fatalf("renumbered: %v, then %v", issued, after)
	}
	evs := h.events(t, "billing.run_completed")
	if len(evs) != 2 {
		t.Fatalf("%d billing.run_completed events, want one per run that ran", len(evs))
	}
	for _, e := range evs {
		assertEventValid(t, e)
	}
	var data struct {
		RunDate         string `json:"run_date"`
		InvoicesCreated int    `json:"invoices_created"`
		ClientsBilled   int    `json:"clients_billed"`
	}
	_ = json.Unmarshal(evs[0].Data, &data)
	if data.RunDate != "2026-11-30" || data.InvoicesCreated != 3 || data.ClientsBilled != 2 {
		t.Fatalf("the first run's event %s", evs[0].Data)
	}
	if n := h.count(t, `SELECT count(*) FROM billing_runs WHERE status = 'completed' AND finished_at IS NOT NULL`); n != 2 {
		t.Fatalf("%d completed runs, want 2", n)
	}
	if strings.Contains(h.logs.String(), "billing@example.com") || strings.Contains(h.logs.String(), "P051234567X") {
		t.Fatal("a billing email or tax PIN in the logs")
	}
}

// TestRun_ConcurrentRuns: replicas running the same day at once make one
// run; runs for two days at once (each claiming its own date) still bill
// each client once, by the client lock and the unique keys.
func TestRun_ConcurrentRuns(t *testing.T) {
	h := newHarness(t)
	var clients []client
	for range 6 {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*1#", 100000, true, "2026-12-01")
		h.subscribe(t, c, h.plan(t, "Support", "month", 50000), "2026-12-01")
		clients = append(clients, c)
	}
	warmPool(t, h.app, 10)

	var wg sync.WaitGroup
	start := make(chan struct{})
	sums := make([]app.RunSummary, 8)
	errs := make([]error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			when := at(dec1)
			if i%2 == 1 {
				when = at("2026-12-01T21:30:00Z") // the next day's run, overlapping
			}
			sums[i], errs[i] = h.svc.RunBilling(context.Background(), when)
		}()
	}
	close(start)
	wg.Wait()
	ran := map[bool]int{}
	created := 0
	for i := range 8 {
		if errs[i] != nil {
			t.Fatalf("run %d: %v", i, errs[i])
		}
		if sums[i].Ran {
			ran[i%2 == 1]++
			created += sums[i].InvoicesCreated
		}
	}
	if ran[false] != 1 || ran[true] != 1 {
		t.Fatalf("runs that ran: %v, want one per day", ran)
	}
	if created != 6 {
		t.Fatalf("%d invoices created, want 6", created)
	}
	for _, c := range clients {
		inv := h.invoices(t, c)
		if len(inv) != 1 || len(inv[0].Lines) != 2 {
			t.Fatalf("client's invoices %+v", inv)
		}
	}
}

// TestRun_CrashMidway: a run that dies after billing two clients leaves
// its row running. It isn't taken over at 10 minutes; at 61 minutes it
// is, and the new run bills only the third.
func TestRun_CrashMidway(t *testing.T) {
	h := newHarness(t)
	for range 3 {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*2#", 100000, true, "2026-12-01")
	}
	ctx, cancel := context.WithCancel(context.Background())
	seen := 0
	app.SetBeforeClient(h.svc, func(_ context.Context, _ uuid.UUID) error {
		seen++
		if seen == 3 {
			cancel()
		}
		return nil
	})
	if _, err := h.svc.RunBilling(ctx, at(dec1)); err == nil {
		t.Fatal("a run cut short reported no error")
	}
	app.SetBeforeClient(h.svc, nil)
	if n := h.count(t, `SELECT count(*) FROM invoices`); n != 2 {
		t.Fatalf("%d invoices after the crash, want 2", n)
	}
	if n := h.count(t, `SELECT count(*) FROM billing_runs WHERE status = 'running'`); n != 1 {
		t.Fatal("the crashed run's row isn't left running")
	}
	if early := run(t, h, "2026-11-30T21:40:00Z"); early.Ran {
		t.Fatalf("taken over at 10 minutes: %+v", early)
	}
	late := run(t, h, "2026-11-30T22:31:00Z")
	if !late.Ran || !late.Finished || late.InvoicesCreated != 1 || late.ClientsBilled != 1 {
		t.Fatalf("the run taking over: %+v", late)
	}
	if n := h.count(t, `SELECT count(*) FROM invoices`); n != 3 {
		t.Fatalf("%d invoices, want 3", n)
	}
	if n := len(h.events(t, "billing.run_completed")); n != 1 {
		t.Fatalf("%d run_completed events, want 1", n)
	}
}

// TestRun_StaleRunWakingLater: a run taken over that wakes and finishes
// before the run that took it over records nothing and publishes
// nothing; the run that took over finishes it; every client is billed
// once.
func TestRun_StaleRunWakingLater(t *testing.T) {
	h := newHarness(t)
	for range 3 {
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*3#", 100000, true, "2026-12-01")
	}
	// The stale run pauses at its first client, the run taking over at
	// its first; every later call goes straight through.
	pausedStale, resumeStale := make(chan struct{}), make(chan struct{})
	pausedTaker, resumeTaker := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	app.SetBeforeClient(h.svc, func(_ context.Context, _ uuid.UUID) error {
		switch calls.Add(1) {
		case 1:
			close(pausedStale)
			<-resumeStale
		case 2:
			close(pausedTaker)
			<-resumeTaker
		}
		return nil
	})
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s never reached a client", what)
		}
	}
	type result struct {
		sum app.RunSummary
		err error
	}
	staleDone, takerDone := make(chan result, 1), make(chan result, 1)
	go func() {
		sum, err := h.svc.RunBilling(context.Background(), at(dec1))
		staleDone <- result{sum, err}
	}()
	wait(pausedStale, "the first run")
	go func() {
		sum, err := h.svc.RunBilling(context.Background(), at("2026-11-30T22:31:00Z"))
		takerDone <- result{sum, err}
	}()
	wait(pausedTaker, "the run taking over")

	close(resumeStale)
	stale := <-staleDone
	if stale.err != nil || !stale.sum.Ran || stale.sum.Finished || stale.sum.InvoicesCreated != 3 {
		t.Fatalf("the stale run: %+v, %v", stale.sum, stale.err)
	}
	if n := len(h.events(t, "billing.run_completed")); n != 0 {
		t.Fatal("the stale run published billing.run_completed")
	}
	if n := h.count(t, `SELECT count(*) FROM billing_runs WHERE status = 'running'`); n != 1 {
		t.Fatal("the stale run finished the run it no longer held")
	}

	close(resumeTaker)
	taker := <-takerDone
	if taker.err != nil || !taker.sum.Ran || !taker.sum.Finished || taker.sum.InvoicesCreated != 0 {
		t.Fatalf("the run taking over: %+v, %v", taker.sum, taker.err)
	}
	if n := h.count(t, `SELECT count(*) FROM invoices`); n != 3 {
		t.Fatalf("%d invoices, want 3", n)
	}
	if n := len(h.events(t, "billing.run_completed")); n != 1 {
		t.Fatalf("%d run_completed events, want 1", n)
	}
}

// TestRun_OneClientFails: a client that can't be billed is recorded in
// the run's errors and the others are billed; the next run bills it.
func TestRun_OneClientFails(t *testing.T) {
	h := newHarness(t)
	good := h.client(t, "KE", 1)
	h.asset(t, good, "*384*4#", 100000, true, "2026-12-01")
	flaky := h.client(t, "KE", 1)
	h.asset(t, flaky, "*384*5#", 100000, true, "2026-12-01")
	nopack := h.client(t, "TZ", 1)
	h.asset(t, nopack, "*150*1#", 100000, true, "2026-12-01")
	app.SetBeforeClient(h.svc, func(_ context.Context, tenant uuid.UUID) error {
		if tenant == flaky.id {
			return errors.New("a passing failure")
		}
		return nil
	})
	sum := run(t, h, dec1)
	if !sum.Finished || sum.ClientsBilled != 1 || sum.ClientsFailed != 2 || sum.InvoicesCreated != 1 {
		t.Fatalf("the run: %+v", sum)
	}
	var errs []map[string]string
	var raw []byte
	if err := h.super.QueryRow(context.Background(), `SELECT errors FROM billing_runs`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &errs); err != nil || len(errs) != 2 {
		t.Fatalf("the run's errors %s", raw)
	}
	for _, e := range errs {
		if e["tenant_id"] != flaky.id.String() && e["tenant_id"] != nopack.id.String() || e["error"] == "" {
			t.Fatalf("an error %v", e)
		}
	}
	if len(h.invoices(t, flaky)) != 0 || len(h.invoices(t, nopack)) != 0 {
		t.Fatal("a failed client has an invoice")
	}
	evs := h.events(t, "billing.run_completed")
	assertEventValid(t, evs[0])

	app.SetBeforeClient(h.svc, nil)
	next := run(t, h, "2026-12-01T21:30:00Z")
	if next.ClientsBilled != 1 || next.ClientsFailed != 1 || next.InvoicesCreated != 1 {
		t.Fatalf("the next run: %+v", next)
	}
	inv := h.invoices(t, flaky)
	if len(inv) != 1 || inv[0].SourceKey != "recurring:2026-12-01" || len(inv[0].Lines) != 1 {
		t.Fatalf("the flaky client's invoices %+v", inv)
	}
	if len(h.invoices(t, good)) != 1 {
		t.Fatal("the good client billed again")
	}
}

// TestRun_WhoIsDue: the client's own date decides, and only items due by
// its cycle's start are billed.
func TestRun_WhoIsDue(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	due := h.asset(t, c, "*384*6#", 100000, true, "2026-12-01")
	h.asset(t, c, "*384*7#", 100000, true, "2026-12-10") // starts mid-cycle
	released := h.asset(t, c, "*384*8#", 100000, true, "2026-12-01")
	h.exec(t, `UPDATE billable_assets SET status = 'released', released_on = '2026-12-01' WHERE id = $1`, released)
	cancelled := h.subscribe(t, c, h.plan(t, "Gone", "month", 1000), "2026-12-01")
	h.exec(t, `UPDATE subscriptions SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, cancelled)
	paused := h.subscribe(t, c, h.plan(t, "Paused", "month", 1000), "2026-12-01")
	h.exec(t, `UPDATE subscriptions SET status = 'paused' WHERE id = $1`, paused)

	// 00:30 on 30 Nov in Nairobi: November's cycle, nothing due. Then
	// 21:00 UTC on 30 Nov, which is already 1 Dec there: due, though it's
	// still 30 Nov in UTC.
	if sum := run(t, h, "2026-11-29T21:30:00Z"); sum.ClientsBilled != 0 || len(h.invoices(t, c)) != 0 {
		t.Fatalf("billed on 30 Nov in Nairobi: %+v", sum)
	}
	if sum := run(t, h, "2026-11-30T21:00:00Z"); sum.ClientsBilled != 1 || sum.InvoicesCreated != 1 {
		t.Fatalf("1 Dec 00:00 in Nairobi: %+v", sum)
	}
	inv := h.invoices(t, c)
	if len(inv) != 1 || len(inv[0].Lines) != 1 || !strings.HasPrefix(inv[0].Lines[0], "asset [2026-12-01,2027-01-01)") {
		t.Fatalf("invoices %+v", inv)
	}
	if n := h.count(t, `SELECT count(*) FROM invoice_lines WHERE item_id = $1`, due); n != 1 {
		t.Fatal("the due asset isn't the one billed")
	}
}

// TestRun_MidCycleAndMissedCycles: an asset that started mid-cycle waits
// for the next cycle and comes as its part-period and the cycle ahead;
// missed cycles each come as their own line on the current invoice.
func TestRun_MidCycleAndMissedCycles(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*9#", 100000, true, "2026-12-10")
	behind := h.client(t, "KE", 1)
	h.asset(t, behind, "*384*10#", 100000, true, "2026-10-01")
	run(t, h, dec1)
	if len(h.invoices(t, c)) != 0 {
		t.Fatal("a mid-cycle asset billed on the cycle it started in")
	}
	wantInvoices(t, h.invoices(t, behind), []invoice{{Kind: "recurring", Status: "issued", SourceKey: "recurring:2026-12-01",
		PeriodStart: "2026-12-01", PeriodEnd: "2027-01-01", Subtotal: 258621, Tax: 41379, Total: 300000, Lines: []string{
			"asset [2026-10-01,2026-11-01) 86207+13793",
			"asset [2026-11-01,2026-12-01) 86207+13793",
			"asset [2026-12-01,2027-01-01) 86207+13793",
		}}})
	run(t, h, "2026-12-31T21:30:00Z") // 1 Jan in Nairobi
	inv := h.invoices(t, c)
	if len(inv) != 1 || inv[0].SourceKey != "recurring:2027-01-01" ||
		strings.Join(inv[0].Lines, " | ") != "asset [2026-12-10,2027-01-01) 61179+9789 | asset [2027-01-01,2027-02-01) 86207+13793" {
		t.Fatalf("the mid-cycle asset's first invoice %+v", inv)
	}
}

// TestRun_NeverTwiceForAPeriod: a billing-day change bills the gap to the
// new day and the new cycle; and an item whose next billing date was lost
// is never billed again for any day already billed: it's skipped and
// logged.
func TestRun_NeverTwiceForAPeriod(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	ussd := h.asset(t, c, "*384*11#", 100000, true, "2026-12-01")
	run(t, h, dec1)
	h.exec(t, `UPDATE billing_profiles SET billing_day = 15 WHERE tenant_id = $1`, c.id)
	run(t, h, "2026-12-14T21:30:00Z") // 15 Dec: next billing 1 Jan, not due
	run(t, h, "2027-01-14T21:30:00Z") // 15 Jan
	inv := h.invoices(t, c)
	if len(inv) != 2 || inv[1].SourceKey != "recurring:2027-01-15" ||
		strings.Join(inv[1].Lines, " | ") != "asset [2027-01-01,2027-01-15) 38932+6229 | asset [2027-01-15,2027-02-15) 86207+13793" {
		t.Fatalf("after the billing-day change %+v", inv)
	}

	// The fault: the next billing date goes back a month.
	h.exec(t, `UPDATE billable_assets SET next_bill_on = '2027-01-15' WHERE id = $1`, ussd)
	run(t, h, "2027-02-14T21:30:00Z") // 15 Feb
	inv = h.invoices(t, c)
	if len(inv) != 3 || strings.Join(inv[2].Lines, " | ") != "asset [2027-02-15,2027-03-15) 86207+13793" {
		t.Fatalf("after the lost date, invoices %+v", inv)
	}
	if !strings.Contains(h.logs.String(), "already billed") || !strings.Contains(h.logs.String(), ussd.String()) {
		t.Fatal("the skipped period wasn't logged")
	}

	// Again, with every due period already billed: the new cycle's
	// invoice isn't kept empty.
	h.exec(t, `UPDATE billable_assets SET next_bill_on = '2027-02-15' WHERE id = $1`, ussd)
	h.exec(t, `UPDATE billing_profiles SET billing_day = 1 WHERE tenant_id = $1`, c.id)
	if sum := run(t, h, "2027-02-28T21:30:00Z"); sum.InvoicesCreated != 0 || sum.ClientsFailed != 0 { // 1 Mar
		t.Fatalf("a run with only billed periods: %+v", sum)
	}
	if inv := h.invoices(t, c); len(inv) != 3 {
		t.Fatalf("an empty invoice kept: %+v", inv)
	}
}

// TestRun_IssuedInvoiceIsLeftAlone: an item that comes due for a cycle
// whose invoice the run already issued (a back-dated asset) waits for the
// next cycle's invoice; nothing is added to an issued one.
func TestRun_IssuedInvoiceIsLeftAlone(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*12#", 100000, true, "2026-12-01")
	run(t, h, dec1) // issues December's invoice
	late := h.asset(t, c, "*384*13#", 100000, true, "2026-11-20")
	if sum := run(t, h, "2026-12-05T21:30:00Z"); sum.ClientsFailed != 0 {
		t.Fatalf("the run failed the client rather than leaving the issued invoice alone: %+v", sum)
	}
	inv := h.invoices(t, c)
	if len(inv) != 1 || len(inv[0].Lines) != 1 {
		t.Fatalf("the issued invoice changed: %+v", inv)
	}
	if n := h.count(t, `SELECT count(*) FROM billable_assets WHERE id = $1 AND next_bill_on = '2026-11-20'`, late); n != 1 {
		t.Fatal("the late asset's next billing date moved without billing it")
	}
	run(t, h, "2026-12-31T21:30:00Z")
	inv = h.invoices(t, c)
	if len(inv) != 2 || strings.Join(inv[1].Lines, " | ") !=
		"asset [2026-11-20,2026-12-01) 31609+5058 | asset [2026-12-01,2027-01-01) 86207+13793 | asset [2027-01-01,2027-02-01) 86207+13793 | asset [2027-01-01,2027-02-01) 86207+13793" {
		t.Fatalf("January's invoice %+v", inv)
	}
}

// TestRun_Yearly: a yearly plan is billed a year at a time.
func TestRun_Yearly(t *testing.T) {
	h := newHarness(t)
	c := h.client(t, "KE", 1)
	sub := h.subscribe(t, c, h.plan(t, "Annual support", "year", 1160000), "2026-12-01")
	run(t, h, dec1)
	inv := h.invoices(t, c)
	if len(inv) != 1 || strings.Join(inv[0].Lines, "") != "subscription [2026-12-01,2027-12-01) 1000000+160000" {
		t.Fatalf("invoices %+v", inv)
	}
	if n := h.count(t, `SELECT count(*) FROM subscriptions WHERE id = $1 AND next_bill_on = '2027-12-01'`, sub); n != 1 {
		t.Fatal("next billing isn't a year on")
	}
	run(t, h, "2026-12-31T21:30:00Z")
	if len(h.invoices(t, c)) != 1 {
		t.Fatal("billed again before the year is up")
	}
}

// TestRun_RecurringTopups: a top-up request is whole, once per cycle,
// for the current cycle only (OQ-49): missed cycles aren't requested
// again, and a billing-day change never splits one.
func TestRun_RecurringTopups(t *testing.T) {
	h := newHarness(t)
	behind := h.client(t, "KE", 1)
	h.recurringTopup(t, behind, 500000, "2026-09-01")
	moved := h.client(t, "KE", 1)
	h.recurringTopup(t, moved, 500000, "2026-12-01")
	run(t, h, dec1)
	for _, c := range []client{behind, moved} {
		inv := h.invoices(t, c)
		if len(inv) != 1 || strings.Join(inv[0].Lines, "") != "topup [2026-12-01,2027-01-01) 500000+0" {
			t.Fatalf("December's request %+v", inv)
		}
	}
	h.exec(t, `UPDATE billing_profiles SET billing_day = 15 WHERE tenant_id = $1`, moved.id)
	run(t, h, "2027-01-14T21:30:00Z") // 15 Jan
	inv := h.invoices(t, moved)
	if len(inv) != 2 || inv[1].SourceKey != "topup:2027-01-15" || strings.Join(inv[1].Lines, "") != "topup [2027-01-15,2027-02-15) 500000+0" {
		t.Fatalf("after the billing-day change %+v", inv)
	}
}
