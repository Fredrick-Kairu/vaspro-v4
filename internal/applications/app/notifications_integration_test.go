//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// offered is a live shortcode with Safaricom's options offered by staff
// (a move the client is emailed about); Airtel is withdrawn.
func (h *harness) offered(t *testing.T, a account, c app.Caller) app.Application {
	t.Helper()
	ctx := context.Background()
	st := h.newStaff()
	req := app.NewApplication{}
	req.Kind, req.Networks, req.Purpose, req.DocumentIDs = "shortcode", []string{"SAFARICOM", "AIRTEL_KE"}, "Meter readings", []uuid.UUID{a.cert}
	x, err := h.svc.Create(ctx, c, a.id, req)
	if err != nil {
		t.Fatal(err)
	}
	if x, err = h.svc.Submit(ctx, c, a.id, x.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Withdraw(ctx, c, a.id, x.ID, []string{"AIRTEL_KE"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.StartSourcing(ctx, st, x.ID, "SAFARICOM"); err != nil {
		t.Fatal(err)
	}
	tk, err := h.svc.OfferOptions(ctx, st, x.ID, "SAFARICOM", twoOptions("30"))
	if err != nil {
		t.Fatal(err)
	}
	return tk.Application
}

func (h *harness) emailStatuses(t *testing.T, tenant uuid.UUID) map[string]int {
	t.Helper()
	rows, err := h.super.Query(context.Background(), `SELECT email_status, count(*) FROM notifications WHERE tenant_id = $1 GROUP BY 1`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			t.Fatal(err)
		}
		out[s] = n
	}
	return out
}

// TestNotifications_OnePerChange: every move is one dashboard
// notification and one application.status_changed, in its transaction;
// the moves the client didn't make that need its action are emailed to
// the application's creator, once each, however often billing's payment
// is delivered and however often the sweep runs (task 10.6, OQ-55).
func TestNotifications_OnePerChange(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	h.identity.AddUser(a.manager, "manager@example.com", "Ada Manager")
	x := h.approvedShortcode(t, a, fee)
	saf := item(t, x, "SAFARICOM")
	if _, err := h.svc.RunPayments(ctx); err != nil {
		t.Fatal(err)
	}
	id, _, _ := h.billing.Invoice(sourceKey(saf))
	paid := billingEvent(t, "invoice.paid", a.id, map[string]any{"invoice_id": id, "total_minor": 500000, "paid_minor": 500000, "credited_minor": 0})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.svc.HandleBillingEvent(ctx, paid); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	// submitted twice, Airtel withdrawn, sourcing, offered, chosen,
	// approved, paid.
	changes := h.count(t, `SELECT count(*) FROM state_changes WHERE tenant_id = $1`, a.id)
	if changes != 8 {
		t.Fatalf("%d changes", changes)
	}
	if n := h.count(t, `SELECT count(*) FROM notifications WHERE tenant_id = $1`, a.id); n != changes {
		t.Fatalf("%d notifications for %d changes", n, changes)
	}
	evs := h.events(t, "application.status_changed")
	if len(evs) != changes {
		t.Fatalf("%d application.status_changed for %d changes", len(evs), changes)
	}
	for _, e := range evs {
		assertEventValid(t, e)
	}
	if got := h.emailStatuses(t, a.id); got["pending"] != 3 || got["none"] != 5 {
		t.Fatalf("email statuses %v, want 3 pending (offered, approved, active) and 5 none", got)
	}

	for range 3 {
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sent := h.mailer.Sent()
	if len(sent) != 3 {
		t.Fatalf("%d emails, want 3: %+v", len(sent), sent)
	}
	states := map[string]bool{}
	for _, e := range sent {
		states[e.ToState] = true
		if e.To != "manager@example.com" || e.Name != "Ada Manager" || e.Reference != *x.Reference || e.Kind != "shortcode" ||
			e.Network != "SAFARICOM" || e.Link != dashboardURL+"/applications/app_"+x.ID.String() {
			t.Errorf("email %+v", e)
		}
		if e.ToState != "client_choosing" && e.Label != "29001" {
			t.Errorf("%s's label %q", e.ToState, e.Label)
		}
	}
	for _, s := range []string{"client_choosing", "approved_awaiting_payment", "active"} {
		if !states[s] {
			t.Errorf("no email for %s", s)
		}
	}
	if got := h.emailStatuses(t, a.id); got["sent"] != 3 || got["none"] != 5 {
		t.Fatalf("after the sweeps %v", got)
	}
	if logs := h.logs.String(); strings.Contains(logs, "manager@example.com") || strings.Contains(logs, "Ada Manager") {
		t.Fatal("the recipient is in the logs")
	}
}

// TestNotifications_Recipient: the creator's email, else the account's
// billing email (an API client's application), else none (skipped);
// identity down waits for the next try.
func TestNotifications_Recipient(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("an API client's application goes to the billing email", func(t *testing.T) {
		a := h.newAccount("business")
		h.accounts.SetTenant(a.id, adapters.Tenant{CountryCode: "KE", Currency: "KES", Status: "active", Tier: "business", BillingEmail: "billing@example.com"})
		h.offered(t, a, a.asClient(app.EnvLive))
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
		sent := h.mailer.Sent()
		if len(sent) != 1 || sent[0].To != "billing@example.com" || sent[0].Name != "" || sent[0].ToState != "client_choosing" {
			t.Fatalf("sent %+v", sent)
		}
	})
	t.Run("with neither, skipped", func(t *testing.T) {
		b := h.newAccount("business")
		before := len(h.mailer.Sent())
		h.offered(t, b, b.asClient(app.EnvLive))
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
		if len(h.mailer.Sent()) != before {
			t.Fatal("sent to nobody")
		}
		if got := h.emailStatuses(t, b.id); got["skipped"] != 1 || got["pending"] != 0 {
			t.Fatalf("statuses %v", got)
		}
	})
	t.Run("identity down: tried again later", func(t *testing.T) {
		c := h.newAccount("business")
		h.identity.AddUser(c.manager, "c@example.com", "")
		h.offered(t, c, c.asManager())
		h.identity.FailWith(errors.New("identity is down"))
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
		h.identity.FailWith(nil)
		if got := h.emailStatuses(t, c.id); got["pending"] != 1 {
			t.Fatalf("statuses %v", got)
		}
		h.clock.Advance(time.Minute)
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
		if got := h.emailStatuses(t, c.id); got["sent"] != 1 {
			t.Fatalf("statuses %v", got)
		}
	})
}

// TestNotifications_Retries: a failed email is tried again 1, 5 and 15
// minutes on, then hourly, not a second early; it's sent once it can be,
// and given up with an alert 24 hours after it was first due.
func TestNotifications_Retries(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	h.identity.AddUser(a.manager, "manager@example.com", "")
	h.offered(t, a, a.asManager())
	attempts := func() int {
		return h.count(t, `SELECT coalesce(sum(email_attempts), 0)::int FROM notifications WHERE tenant_id = $1`, a.id)
	}
	h.mailer.FailWith(errors.New("smtp: 451 manager@example.com try later"))
	run := func() {
		t.Helper()
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run()
	for _, wait := range []time.Duration{time.Minute, 5 * time.Minute} {
		before := attempts()
		h.clock.Advance(wait - time.Second)
		run()
		if attempts() != before {
			t.Fatalf("tried a second before %s", wait)
		}
		h.clock.Advance(time.Second)
		run()
		if attempts() != before+1 {
			t.Fatalf("not tried at %s", wait)
		}
	}
	h.mailer.FailWith(nil)
	h.clock.Advance(15 * time.Minute)
	run()
	run()
	if len(h.mailer.Sent()) != 1 || h.emailStatuses(t, a.id)["sent"] != 1 || attempts() != 4 {
		t.Fatalf("sent %d, statuses %v, attempts %d", len(h.mailer.Sent()), h.emailStatuses(t, a.id), attempts())
	}

	t.Run("given up after a day", func(t *testing.T) {
		b := h.newAccount("business")
		h.identity.AddUser(b.manager, "b@example.com", "")
		h.offered(t, b, b.asManager())
		h.mailer.FailWith(errors.New("smtp down"))
		defer h.mailer.FailWith(nil)
		start := h.clock.Now()
		// Each try at its time: 0, 1, 6 and 21 minutes, then hourly.
		for i := 0; ; i++ {
			if i > 40 {
				t.Fatal("never given up")
			}
			run()
			var next *time.Time
			if err := h.super.QueryRow(ctx, `SELECT email_next_at FROM notifications WHERE tenant_id = $1 AND email_status = 'pending'`, b.id).Scan(&next); err != nil {
				break // no longer pending
			}
			h.clock.Advance(next.Sub(h.clock.Now()))
		}
		if n := h.count(t, `SELECT email_attempts FROM notifications WHERE tenant_id = $1 AND email_status = 'failed'`, b.id); n != 28 {
			t.Fatalf("%d attempts, want 28 (4, then hourly to a day)", n)
		}
		if h.emailStatuses(t, b.id)["failed"] != 1 {
			t.Fatalf("statuses %v", h.emailStatuses(t, b.id))
		}
		if h.clock.Now().Sub(start) < domain.EmailRetention {
			t.Fatalf("given up after %s", h.clock.Now().Sub(start))
		}
		logs := h.logs.String()
		if !strings.Contains(logs, "applications_notification_failed") {
			t.Fatal("no alert")
		}
		if strings.Contains(logs, "@example.com") {
			t.Fatal("an address is in the logs")
		}
	})
}

// TestNotifications_ConcurrentSweeps: four sweeps at once, each send
// slow enough that they overlap, send each email once.
func TestNotifications_ConcurrentSweeps(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for range 5 {
		a := h.newAccount("business")
		h.identity.AddUser(a.manager, "m@example.com", "")
		h.offered(t, a, a.asManager())
	}
	h.mailer.Delay(200 * time.Millisecond)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.svc.RunNotifications(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(h.mailer.Sent()); n != 5 {
		t.Fatalf("%d emails for 5 notifications", n)
	}
}

// TestNotifications_SandboxNeverEmails: a sandbox application's moves are
// on the dashboard and its webhooks, never emailed.
func TestNotifications_SandboxNeverEmails(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sb := h.newAccount("sandbox")
	h.identity.AddUser(sb.manager, "dev@example.com", "")
	req := sb.senderID()
	req.DocumentIDs, req.Networks, req.Environment = nil, []string{"SAFARICOM"}, app.EnvSandbox
	x, err := h.svc.Create(ctx, sb.asManager(), sb.id, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Submit(ctx, sb.asManager(), sb.id, x.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.clock.Advance(sandboxDelay)
		if _, err := h.svc.RunSandbox(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.RunNotifications(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := h.svc.Get(ctx, sb.asManager(), sb.id, x.ID)
	if s := item(t, got, "SAFARICOM").State; s != domain.StateActive {
		t.Fatalf("ends %s", s)
	}
	changes := h.count(t, `SELECT count(*) FROM state_changes WHERE tenant_id = $1`, sb.id)
	if st := h.emailStatuses(t, sb.id); st["none"] != changes || len(st) != 1 {
		t.Fatalf("statuses %v for %d changes", st, changes)
	}
	if len(h.mailer.Sent()) != 0 {
		t.Fatal("a sandbox application was emailed")
	}
}

// TestNotifications_List: the dashboard's list, newest first, paged,
// filtered, read per account; only the account's own members see it.
func TestNotifications_List(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x := h.approvedShortcode(t, a, fee)
	other := h.newAccount("business")
	h.offered(t, other, other.asManager())

	var all []app.Notification
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("paging never ends")
		}
		p, err := h.svc.ListNotifications(ctx, a.asReader(), a.id, app.NotificationFilter{Cursor: cursor, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p.Notifications...)
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	if len(all) != 7 {
		t.Fatalf("%d notifications, want 7", len(all))
	}
	seen := map[uuid.UUID]bool{}
	for i, n := range all {
		if seen[n.ID] || n.ApplicationID != x.ID {
			t.Fatalf("notification %d: %+v", i, n)
		}
		seen[n.ID] = true
		if i > 0 && n.ChangedAt.After(all[i-1].ChangedAt) {
			t.Fatal("not newest first")
		}
	}
	newest := all[0]
	if newest.ToState != domain.StateAwaitingPayment || newest.FromState != domain.StateApplying || newest.Event != "approve" ||
		newest.Network != "SAFARICOM" || newest.Kind != "shortcode" || newest.Environment != app.EnvLive ||
		newest.Label == nil || *newest.Label != "29001" || newest.Reference == nil || *newest.Reference != *x.Reference || newest.ReadAt != nil {
		t.Fatalf("newest %+v", newest)
	}

	t.Run("read per account", func(t *testing.T) {
		if err := h.svc.MarkNotificationRead(ctx, a.asReader(), a.id, newest.ID); err != nil {
			t.Fatal(err)
		}
		if err := h.svc.MarkNotificationRead(ctx, a.asManager(), a.id, newest.ID); err != nil {
			t.Fatalf("again: %v", err)
		}
		p, err := h.svc.ListNotifications(ctx, a.asManager(), a.id, app.NotificationFilter{Unread: true})
		if err != nil || len(p.Notifications) != 6 {
			t.Fatalf("unread %d, %v", len(p.Notifications), err)
		}
		p, _ = h.svc.ListNotifications(ctx, a.asManager(), a.id, app.NotificationFilter{Limit: 1})
		if p.Notifications[0].ReadAt == nil {
			t.Fatal("read_at not shown")
		}
	})
	t.Run("by environment", func(t *testing.T) {
		p, err := h.svc.ListNotifications(ctx, a.asReader(), a.id, app.NotificationFilter{Environment: app.EnvSandbox})
		if err != nil || len(p.Notifications) != 0 {
			t.Fatalf("sandbox %d, %v", len(p.Notifications), err)
		}
		p, _ = h.svc.ListNotifications(ctx, a.asReader(), a.id, app.NotificationFilter{Environment: app.EnvLive})
		if len(p.Notifications) != 7 {
			t.Fatalf("live %d", len(p.Notifications))
		}
	})
	t.Run("another account's", func(t *testing.T) {
		p, err := h.svc.ListNotifications(ctx, other.asReader(), other.id, app.NotificationFilter{})
		if err != nil || len(p.Notifications) != 5 {
			t.Fatalf("the other account sees %d, %v", len(p.Notifications), err)
		}
		for _, n := range p.Notifications {
			if n.ApplicationID == x.ID {
				t.Fatal("sees another account's")
			}
		}
		if err := h.svc.MarkNotificationRead(ctx, other.asManager(), other.id, newest.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("marked another account's: %v", err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		stranger := app.Caller{User: uuid.New(), Session: uuid.New()}
		if _, err := h.svc.ListNotifications(ctx, stranger, a.id, app.NotificationFilter{}); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
		if err := h.svc.MarkNotificationRead(ctx, stranger, a.id, newest.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a stranger marks: %v", err)
		}
		if _, err := h.svc.ListNotifications(ctx, a.asClient(app.EnvLive), a.id, app.NotificationFilter{}); !errors.Is(err, app.ErrPermissionDenied) {
			t.Fatalf("an API client: %v", err)
		}
		if err := h.svc.MarkNotificationRead(ctx, a.asReader(), a.id, uuid.New()); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("an unknown one: %v", err)
		}
		for name, f := range map[string]app.NotificationFilter{
			"a bad cursor": {Cursor: "nope"}, "101 a page": {Limit: 101}, "an unknown environment": {Environment: "staging"},
		} {
			_, err := h.svc.ListNotifications(ctx, a.asReader(), a.id, f)
			var p *problem.Problem
			if !errors.As(err, &p) || p.Code != problem.VAL4000 {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}
