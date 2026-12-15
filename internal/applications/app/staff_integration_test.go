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

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

func domainKind(k string) domain.Kind { return domain.Kind(k) }

var nairobi = func() *time.Location {
	l, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		panic(err)
	}
	return l
}()

func twoOptions(prefix string) []app.OptionInput {
	return []app.OptionInput{
		{Code: prefix + "1", SetupFeeMinor: 500000, RecurringFeeMinor: 100000, Interval: "month", PricesIncludeTax: true},
		{Code: prefix + "2", SetupFeeMinor: 750000, RecurringFeeMinor: 1200000, Interval: "year", PricesIncludeTax: true},
	}
}

func TestStaff_WhoMayAct(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x := h.submittedCode(t, a, "shortcode")
	client := app.Staff{User: a.manager, Session: uuid.New()}
	for name, call := range map[string]func(st app.Staff) error{
		"the queue":  func(st app.Staff) error { _, err := h.svc.Queue(ctx, st, app.QueueFilter{}); return err },
		"the ticket": func(st app.Staff) error { _, err := h.svc.Ticket(ctx, st, x.ID); return err },
		"sourcing":   func(st app.Staff) error { _, err := h.svc.StartSourcing(ctx, st, x.ID, "SAFARICOM"); return err },
		"approving":  func(st app.Staff) error { _, err := h.svc.Approve(ctx, st, x.ID, "SAFARICOM"); return err },
		"a note": func(st app.Staff) error {
			_, err := h.svc.AddNote(ctx, st, x.ID, app.NoteInput{Body: "x"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := call(client); !errors.Is(err, app.ErrStaffOnly) {
				t.Errorf("the account's own manager: %v", err)
			}
			h.identity.FailWith(errors.New("identity down"))
			err := call(h.newStaff())
			h.identity.FailWith(nil)
			if err == nil || errors.Is(err, app.ErrStaffOnly) {
				t.Errorf("identity down: %v, want a failure", err)
			}
		})
	}
	if got, _ := h.svc.Get(ctx, a.asReader(), a.id, x.ID); got.Items[0].State != domain.StateSubmitted || got.Items[1].State != domain.StateSubmitted {
		t.Fatalf("refused calls moved it: %+v", got)
	}
}

func TestStaff_ShortcodeWorkflow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	st := h.newStaff()
	// Wednesday 9 Dec 2026, 09:00 in Nairobi.
	x := h.submittedCode(t, a, "shortcode")

	tk, err := h.svc.Ticket(ctx, st, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Reference != *x.Reference || tk.ClosedAt != nil || tk.AssigneeID != nil {
		t.Fatalf("the ticket %+v", tk)
	}
	sourcing := running(tk, "SAFARICOM")
	if len(sourcing) != 1 || sourcing[0].Phase != "sourcing" ||
		!sourcing[0].WarnAt.Equal(time.Date(2026, 12, 11, 9, 0, 0, 0, nairobi)) ||
		!sourcing[0].BreachAt.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, nairobi)) {
		t.Fatalf("SAFARICOM's sourcing timer %+v (want warn Fri 11th, breach Mon 14th, 09:00)", sourcing)
	}

	t.Run("assigned, with notes", func(t *testing.T) {
		tk, err := h.svc.Assign(ctx, st, x.ID, &st.User)
		if err != nil || tk.AssigneeID == nil || *tk.AssigneeID != st.User {
			t.Fatalf("assigned %+v, %v", tk.AssigneeID, err)
		}
		if _, err := h.svc.AddNote(ctx, st, x.ID, app.NoteInput{Network: "SAFARICOM", Body: "Asked Safaricom for 5-digit codes"}); err != nil {
			t.Fatal(err)
		}
		tk, err = h.svc.AddNote(ctx, st, x.ID, app.NoteInput{Body: "Expect a week", VisibleToClient: true})
		if err != nil || len(tk.Notes) != 2 || tk.Notes[0].Network == nil || *tk.Notes[0].Network != "SAFARICOM" || !tk.Notes[1].VisibleToClient {
			t.Fatalf("notes %+v, %v", tk.Notes, err)
		}
		_, err = h.svc.AddNote(ctx, st, x.ID, app.NoteInput{Network: "TELKOM_KE", Body: "x"})
		wantCode(t, err, problem.VAL4000)
		_, err = h.svc.AddNote(ctx, st, x.ID, app.NoteInput{Body: " "})
		wantCode(t, err, problem.VAL4000)
	})

	t.Run("sourcing keeps its timer; options stop it", func(t *testing.T) {
		_, err := h.svc.OfferOptions(ctx, st, x.ID, "SAFARICOM", twoOptions("2900"))
		wantCode(t, err, problem.VAL4035) // not sourcing yet
		tk, err := h.svc.StartSourcing(ctx, st, x.ID, "SAFARICOM")
		if err != nil {
			t.Fatal(err)
		}
		if again := running(tk, "SAFARICOM"); len(again) != 1 || !again[0].StartedAt.Equal(sourcing[0].StartedAt) {
			t.Fatalf("the sourcing timer restarted: %+v", again)
		}
		for name, bad := range map[string][]app.OptionInput{
			"none":            nil,
			"a negative fee":  {{Code: "29001", SetupFeeMinor: -1, Interval: "month"}},
			"a weekly fee":    {{Code: "29001", Interval: "week"}},
			"no code":         {{Code: " ", Interval: "month"}},
			"one code twice":  {{Code: "29001", Interval: "month"}, {Code: "29001", Interval: "year"}},
			"a code too long": {{Code: strings.Repeat("9", 65), Interval: "month"}},
		} {
			_, err := h.svc.OfferOptions(ctx, st, x.ID, "SAFARICOM", bad)
			if p := new(problem.Problem); !errors.As(err, &p) || p.Code != problem.VAL4000 {
				t.Errorf("%s: %v", name, err)
			}
		}
		tk, err = h.svc.OfferOptions(ctx, st, x.ID, "SAFARICOM", twoOptions("2900"))
		if err != nil {
			t.Fatal(err)
		}
		if len(running(tk, "SAFARICOM")) != 0 {
			t.Fatalf("the sourcing timer still runs once options are offered")
		}
		got, err := h.svc.Get(ctx, a.asReader(), a.id, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		saf := item(t, got, "SAFARICOM")
		if saf.State != domain.StateClientChoosing || len(saf.Options) != 2 || saf.Options[0].Currency != "KES" ||
			saf.Options[1].Interval != "year" || saf.Options[0].Status != "offered" {
			t.Fatalf("the client's view %+v", saf)
		}
		if got.Status.State != domain.StateClientChoosing || !got.Status.Partly {
			t.Fatalf("the summary %+v", got.Status)
		}
	})

	t.Run("more options, then a choice", func(t *testing.T) {
		got, err := h.svc.Get(ctx, a.asReader(), a.id, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		first := item(t, got, "SAFARICOM").Options[0].ID
		if _, err := h.svc.RequestMoreOptions(ctx, a.asReader(), a.id, x.ID, "SAFARICOM"); !errors.Is(err, app.ErrPermissionDenied) {
			t.Fatalf("a reader asking for more: %v", err)
		}
		got, err = h.svc.RequestMoreOptions(ctx, a.asManager(), a.id, x.ID, "SAFARICOM")
		if err != nil {
			t.Fatal(err)
		}
		if saf := item(t, got, "SAFARICOM"); saf.State != domain.StateSourcingOptions || len(saf.Options) != 0 {
			t.Fatalf("after asking for more %+v", saf)
		}
		tk, _ := h.svc.Ticket(ctx, st, x.ID)
		if again := running(tk, "SAFARICOM"); len(again) != 1 || again[0].Phase != "sourcing" || !again[0].StartedAt.Equal(h.clock.Now()) {
			t.Fatalf("a new sourcing timer %+v", again)
		}
		if _, err := h.svc.OfferOptions(ctx, st, x.ID, "SAFARICOM", twoOptions("2910")); err != nil {
			t.Fatal(err)
		}
		_, err = h.svc.ChooseOption(ctx, a.asManager(), a.id, x.ID, "SAFARICOM", first)
		wantCode(t, err, problem.VAL4035) // superseded
		_, err = h.svc.ChooseOption(ctx, a.asManager(), a.id, x.ID, "SAFARICOM", uuid.New())
		wantCode(t, err, problem.VAL4000)
		if _, err := h.svc.StartSourcing(ctx, st, x.ID, "AIRTEL_KE"); err != nil {
			t.Fatal(err)
		}
		airtel, err := h.svc.OfferOptions(ctx, st, x.ID, "AIRTEL_KE", twoOptions("3900"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.svc.ChooseOption(ctx, a.asManager(), a.id, x.ID, "SAFARICOM", item(t, airtel.Application, "AIRTEL_KE").Options[0].ID)
		wantCode(t, err, problem.VAL4000) // another network's option

		got, _ = h.svc.Get(ctx, a.asReader(), a.id, x.ID)
		offered := item(t, got, "SAFARICOM").Options
		// Ten choices at once, of both options: one wins.
		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for i := range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := h.svc.ChooseOption(ctx, a.asManager(), a.id, x.ID, "SAFARICOM", offered[i%2].ID)
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		won := 0
		for err := range errs {
			if err == nil {
				won++
				continue
			}
			wantCode(t, err, problem.VAL4035)
		}
		if won != 1 {
			t.Fatalf("%d choices won", won)
		}
		got, _ = h.svc.Get(ctx, a.asReader(), a.id, x.ID)
		saf := item(t, got, "SAFARICOM")
		chosen := 0
		for _, o := range saf.Options {
			if o.Status == "chosen" {
				chosen++
				if saf.Label == nil || *saf.Label != o.Code {
					t.Errorf("the label %v isn't the chosen code %s", saf.Label, o.Code)
				}
			}
		}
		if saf.State != domain.StateApplying || chosen != 1 {
			t.Fatalf("after the choice %+v", saf)
		}
		tk, _ = h.svc.Ticket(ctx, st, x.ID)
		applying := running(tk, "SAFARICOM")
		if len(applying) != 1 || applying[0].Phase != "applying" ||
			!applying[0].BreachAt.Equal(time.Date(2026, 12, 23, 9, 0, 0, 0, nairobi)) {
			t.Fatalf("the applying timer %+v (want a breach 10 working days on, Wed 23rd)", applying)
		}
	})

	t.Run("approved with the operator's reference", func(t *testing.T) {
		if _, err := h.svc.SetMNOReference(ctx, st, x.ID, "SAFARICOM", "SAF-2026-0042"); err != nil {
			t.Fatal(err)
		}
		h.verified(t, st, x.ID)
		tk, err := h.svc.Approve(ctx, st, x.ID, "SAFARICOM")
		if err != nil {
			t.Fatal(err)
		}
		saf := item(t, tk.Application, "SAFARICOM")
		if saf.State != domain.StateAwaitingPayment || saf.MNOReference == nil || *saf.MNOReference != "SAF-2026-0042" || len(running(tk, "SAFARICOM")) != 0 {
			t.Fatalf("approved %+v, timers %+v", saf, tk.Timers)
		}
		var last app.Change
		for _, c := range tk.History {
			if c.Network == "SAFARICOM" {
				last = c
			}
		}
		if last.Event != "approve" || last.Actor != "staff" || last.ActorID == nil || *last.ActorID != st.User {
			t.Fatalf("the history's last move %+v", last)
		}
	})

	t.Run("rejected with step-up and a reason; the ticket closes with the last network", func(t *testing.T) {
		stale := app.Staff{User: st.User, Session: uuid.New()}
		if _, err := h.svc.Reject(ctx, stale, x.ID, "AIRTEL_KE", "Airtel has no 5-digit codes"); !errors.Is(err, app.ErrStepUpRequired) {
			t.Fatalf("a stale step-up: %v", err)
		}
		_, err := h.svc.Reject(ctx, st, x.ID, "AIRTEL_KE", " ")
		wantCode(t, err, problem.VAL4000)
		tk, err := h.svc.Reject(ctx, st, x.ID, "AIRTEL_KE", "Airtel has no 5-digit codes")
		if err != nil {
			t.Fatal(err)
		}
		air := item(t, tk.Application, "AIRTEL_KE")
		if air.State != domain.StateRejected || air.Reason == nil || len(air.Options) != 0 || tk.ClosedAt != nil {
			t.Fatalf("rejected %+v; closed %v", air, tk.ClosedAt)
		}
		if n := h.count(t, `SELECT count(*) FROM mno_options o JOIN application_items i ON i.id = o.item_id
			WHERE i.network = 'AIRTEL_KE' AND i.application_id = $1 AND o.status = 'released'`, x.ID); n != 2 {
			t.Fatalf("%d of Airtel's options released", n)
		}
		if _, err := h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, nil, ""); err != nil {
			t.Fatal(err)
		}
		tk, _ = h.svc.Ticket(ctx, st, x.ID)
		if tk.ClosedAt == nil {
			t.Fatal("the ticket stays open with every network ended")
		}
	})

	for _, e := range h.events(t, "application.status_changed") {
		assertEventValid(t, e)
	}
}

func TestStaff_SenderIDWorkflow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	st := h.newStaff()
	x := h.submittedSenderID(t, a)
	tk, _ := h.svc.Ticket(ctx, st, x.ID)
	timer := running(tk, "SAFARICOM")
	if len(timer) != 1 || timer[0].Phase != "applying" {
		t.Fatalf("a sender ID's timer from submission %+v", timer)
	}
	_, err := h.svc.StartSourcing(ctx, st, x.ID, "SAFARICOM")
	wantCode(t, err, problem.VAL4035)
	h.clock.Advance(time.Hour)
	tk, err = h.svc.StartApplying(ctx, st, x.ID, "SAFARICOM",
		app.OptionInput{Code: "ACME", SetupFeeMinor: 100000, RecurringFeeMinor: 300000, Interval: "year", PricesIncludeTax: true})
	if err != nil {
		t.Fatal(err)
	}
	saf := item(t, tk.Application, "SAFARICOM")
	if saf.State != domain.StateApplying || saf.Label == nil || *saf.Label != "ACME" || len(saf.Options) != 1 || saf.Options[0].Status != "chosen" {
		t.Fatalf("applying %+v", saf)
	}
	if again := running(tk, "SAFARICOM"); len(again) != 1 || !again[0].StartedAt.Equal(timer[0].StartedAt) {
		t.Fatalf("the applying timer restarted: %+v", again)
	}
	h.verified(t, st, x.ID)
	if tk, err = h.svc.Approve(ctx, st, x.ID, "SAFARICOM"); err != nil || item(t, tk.Application, "SAFARICOM").State != domain.StateAwaitingPayment {
		t.Fatalf("approved %+v, %v", tk.Application, err)
	}
}

func TestStaff_Queue(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st := h.newStaff()
	var made []uuid.UUID
	for range 3 {
		a := h.newAccount("business")
		made = append(made, h.submittedSenderID(t, a).ID)
		h.clock.Advance(time.Minute)
	}
	// A sandbox application never reaches the queue.
	sb := h.newAccount("sandbox")
	req := sb.senderID()
	req.DocumentIDs = nil
	x, err := h.svc.Create(ctx, sb.asClient(app.EnvSandbox), sb.id, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Submit(ctx, sb.asClient(app.EnvSandbox), sb.id, x.ID); err != nil {
		t.Fatal(err)
	}
	var seen []uuid.UUID
	f := app.QueueFilter{Limit: 2}
	for {
		p, err := h.svc.Queue(ctx, st, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, tk := range p.Tickets {
			seen = append(seen, tk.Application.ID)
		}
		if p.NextCursor == "" {
			break
		}
		f.Cursor = p.NextCursor
	}
	if len(seen) != 3 || seen[0] != made[0] || seen[2] != made[2] {
		t.Fatalf("the queue %v, want oldest first %v", seen, made)
	}
	if _, err := h.svc.Assign(ctx, st, made[1], &st.User); err != nil {
		t.Fatal(err)
	}
	mine, err := h.svc.Queue(ctx, st, app.QueueFilter{Assignee: &st.User})
	if err != nil || len(mine.Tickets) != 1 || mine.Tickets[0].Application.ID != made[1] {
		t.Fatalf("assigned to me %+v, %v", mine, err)
	}
	_, err = h.svc.Queue(ctx, st, app.QueueFilter{Cursor: "nope"})
	wantCode(t, err, problem.VAL4000)
	if _, err := h.svc.Ticket(ctx, st, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown ticket: %v", err)
	}
}

func TestSLA_WarnsAndEscalates(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	st := h.newStaff()
	x := h.submittedCode(t, a, "ussd_code") // Wed 09:00: warn Fri 11th 09:00, breach Mon 14th 09:00
	if _, err := h.svc.Assign(ctx, st, x.ID, &st.User); err != nil {
		t.Fatal(err)
	}
	warnAt := time.Date(2026, 12, 11, 9, 0, 0, 0, nairobi)
	breachAt := time.Date(2026, 12, 14, 9, 0, 0, 0, nairobi)
	run := func() (int, int) {
		t.Helper()
		w, b, err := h.svc.RunSLA(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return w, b
	}

	h.clock.Set(warnAt.Add(-time.Second))
	if w, b := run(); w != 0 || b != 0 {
		t.Fatalf("a second early: %d warned, %d breached", w, b)
	}
	// AIRTEL_KE's sourcing ends before its warning: its timer never fires.
	if _, err := h.svc.StartSourcing(ctx, st, x.ID, "AIRTEL_KE"); err != nil {
		t.Fatal(err)
	}
	// A USSD code's option is the code as dialled (task 11.6): USSD reads
	// the chosen one when the code goes live, and refuses what it can't.
	for _, bad := range []string{"384*77", "*384*77", "Code 384", "*384**77#", "*3#"} {
		_, err := h.svc.OfferOptions(ctx, st, x.ID, "AIRTEL_KE", []app.OptionInput{{Code: bad, Interval: "month"}})
		if p := new(problem.Problem); !errors.As(err, &p) || p.Code != problem.VAL4000 || !strings.Contains(p.Detail, "dialled") {
			t.Errorf("a USSD option %q: %v", bad, err)
		}
	}
	if _, err := h.svc.OfferOptions(ctx, st, x.ID, "AIRTEL_KE", []app.OptionInput{{Code: "*384*77#", Interval: "month"}}); err != nil {
		t.Fatal(err)
	}
	h.clock.Set(warnAt)
	if w, b := run(); w != 1 || b != 0 {
		t.Fatalf("at the warning: %d warned, %d breached", w, b)
	}
	if w, b := run(); w != 0 || b != 0 {
		t.Fatalf("warned twice: %d, %d", w, b)
	}
	h.clock.Set(breachAt)
	if w, b := run(); w != 0 || b != 1 {
		t.Fatalf("at the breach: %d warned, %d breached", w, b)
	}
	if w, b := run(); w != 0 || b != 0 {
		t.Fatalf("escalated twice: %d, %d", w, b)
	}
	evs := h.events(t, "application.sla_crossed")
	if len(evs) != 2 {
		t.Fatalf("%d sla_crossed events", len(evs))
	}
	levels := []string{}
	for _, e := range evs {
		assertEventValid(t, e)
		var d struct {
			Level    string `json:"level"`
			Network  string `json:"network"`
			Assignee string `json:"assignee_id"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Network != "SAFARICOM" || d.Assignee != st.User.String() {
			t.Errorf("event %s", e.Data)
		}
		levels = append(levels, d.Level)
	}
	if levels[0] != "warning" || levels[1] != "breached" {
		t.Fatalf("levels %v", levels)
	}
	if !strings.Contains(h.logs.String(), "applications_sla_breached") {
		t.Fatal("no alert line for the breach")
	}

	t.Run("a late sweep warns and escalates at once", func(t *testing.T) {
		y := h.submittedSenderID(t, a)
		before := len(h.events(t, "application.sla_crossed"))
		h.clock.Advance(30 * 24 * time.Hour)
		if w, b := run(); w != 2 || b != 2 { // its two networks
			t.Fatalf("late: %d warned, %d breached", w, b)
		}
		if n := len(h.events(t, "application.sla_crossed")) - before; n != 4 {
			t.Fatalf("%d events", n)
		}
		_ = y
	})

	t.Run("four sweeps at once: each crossing once", func(t *testing.T) {
		for range 3 {
			h.submittedSenderID(t, a)
		}
		before := len(h.events(t, "application.sla_crossed"))
		h.clock.Advance(30 * 24 * time.Hour)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, err := h.svc.RunSLA(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if n := len(h.events(t, "application.sla_crossed")) - before; n != 12 {
			t.Fatalf("%d events for 6 timers' warnings and breaches", n)
		}
	})
}

func TestSandbox_RunsOnItsOwn(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sb := h.newAccount("sandbox")
	c := sb.asClient(app.EnvSandbox)
	code := app.NewApplication{}
	code.Kind, code.Networks, code.Purpose = domain.KindShortcode, []string{"SAFARICOM"}, "Testing"
	codeApp, err := h.svc.Create(ctx, c, sb.id, code)
	if err != nil {
		t.Fatal(err)
	}
	sid := sb.senderID()
	sid.DocumentIDs, sid.Networks = nil, []string{"SAFARICOM"}
	sidApp, err := h.svc.Create(ctx, c, sb.id, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{codeApp.ID, sidApp.ID} {
		if _, err := h.svc.Submit(ctx, c, sb.id, id); err != nil {
			t.Fatal(err)
		}
	}
	live := h.submittedSenderID(t, h.newAccount("business"))

	step := func(want int) {
		t.Helper()
		n, err := h.svc.RunSandbox(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Fatalf("%d moved, want %d", n, want)
		}
	}
	state := func(id uuid.UUID) domain.State {
		t.Helper()
		got, err := h.svc.Get(ctx, c, sb.id, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.Items[0].State
	}
	h.clock.Advance(sandboxDelay - time.Second)
	step(0)
	h.clock.Advance(time.Second)
	step(2)
	if state(codeApp.ID) != domain.StateSourcingOptions || state(sidApp.ID) != domain.StateApplying {
		t.Fatalf("after one step: %s, %s", state(codeApp.ID), state(sidApp.ID))
	}
	h.clock.Advance(sandboxDelay)
	step(2)
	got, _ := h.svc.Get(ctx, c, sb.id, codeApp.ID)
	if got.Items[0].State != domain.StateClientChoosing || len(got.Items[0].Options) == 0 || state(sidApp.ID) != domain.StateAwaitingPayment {
		t.Fatalf("after two steps: %+v, %s", got.Items[0], state(sidApp.ID))
	}
	h.clock.Advance(sandboxDelay)
	step(2) // the code is chosen; the sender ID is paid for (task 10.5)
	if state(sidApp.ID) != domain.StateActive {
		t.Fatalf("the sender ID ends %s", state(sidApp.ID))
	}
	h.clock.Advance(sandboxDelay)
	step(1)
	if state(codeApp.ID) != domain.StateAwaitingPayment {
		t.Fatalf("the code after approval: %s", state(codeApp.ID))
	}
	h.clock.Advance(sandboxDelay)
	step(1)
	if state(codeApp.ID) != domain.StateActive {
		t.Fatalf("the code ends %s", state(codeApp.ID))
	}
	h.clock.Advance(sandboxDelay)
	step(0)
	if n := h.count(t, `SELECT count(*) FROM application_items WHERE application_id = $1 AND state = 'submitted'`, live.ID); n != 2 {
		t.Fatalf("the sandbox moved a live application (%d still submitted)", n)
	}
	if n := h.count(t, `SELECT count(*) FROM sla_timers t JOIN application_items i ON i.id = t.item_id
		JOIN applications a ON a.id = i.application_id WHERE a.environment = 'sandbox'`); n != 0 {
		t.Fatalf("%d SLA timers on sandbox items", n)
	}
	for _, e := range h.events(t, "application.status_changed") {
		assertEventValid(t, e)
	}
}
