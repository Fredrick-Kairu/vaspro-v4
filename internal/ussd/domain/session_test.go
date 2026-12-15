package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// row is one state × event: where it goes, why it ended, and what the
// gateway is told; or the refusal.
type row struct {
	next   domain.State
	reason domain.Reason
	reply  domain.ReplyKind
	cont   bool
	err    error
}

// TestStep_EveryStateAndEvent: the session engine's table (task 11.3,
// data model §14, OQ-59), every state × event written out. A session
// ends once, with one reason; the user, the network and the timeout end
// it from any live state; an app that misses its budget goes to the
// failover URL when there is one, then to the default message; an empty
// wallet or an unavailable code ends it before the app is asked.
func TestStep_EveryStateAndEvent(t *testing.T) {
	notNow := domain.ErrNotNow
	ended := domain.ErrEnded
	end := func(r domain.Reason, k domain.ReplyKind) row {
		return row{next: domain.StateEnded, reason: r, reply: k}
	}
	cancel := end(domain.ReasonUserCancel, domain.ReplyNone)
	dropped := end(domain.ReasonNetworkEnd, domain.ReplyNone)
	timedOut := end(domain.ReasonTimeout, domain.ReplyNone)
	screen := row{next: domain.StateAwaitingUser, reply: domain.ReplyScreen, cont: true}
	last := end(domain.ReasonAppEnd, domain.ReplyScreen)
	failed := end(domain.ReasonAppFailed, domain.ReplyDefault)

	table := map[domain.State]map[domain.Event]row{
		domain.StateStarted: {
			domain.EventHeld:    {next: domain.StateAwaitingApp, reply: domain.ReplyNone},
			domain.EventNoFunds: end(domain.ReasonNoFunds, domain.ReplyUnavailable),
			// Live before charging is wired (task 11.5): its own reason, so
			// it alerts no client about their balance.
			domain.EventChargingOff: end(domain.ReasonChargingNotEnabled, domain.ReplyUnavailable),
			// The ledger unreachable or too slow (task 11.7): no hold, no
			// session, and no word to the client of an empty wallet.
			domain.EventChargingFailed: end(domain.ReasonChargingFailed, domain.ReplyUnavailable),
			domain.EventUnavailable:    end(domain.ReasonUnavailable, domain.ReplyUnavailable),
			domain.EventAppContinue:    {err: notNow},
			domain.EventAppEnd:         {err: notNow},
			domain.EventAppMissed:      {err: notNow},
			domain.EventUserInput:      {err: notNow},
			domain.EventUserCancel:     cancel,
			domain.EventNetworkEnd:     dropped,
			domain.EventTimeout:        timedOut,
		},
		domain.StateAwaitingApp: {
			domain.EventHeld:           {err: notNow},
			domain.EventNoFunds:        {err: notNow},
			domain.EventChargingOff:    {err: notNow},
			domain.EventChargingFailed: {err: notNow},
			domain.EventUnavailable:    {err: notNow},
			domain.EventAppContinue:    screen,
			domain.EventAppEnd:         last,
			domain.EventAppMissed:      failed, // no failover URL: the default message
			domain.EventUserInput:      {err: notNow},
			domain.EventUserCancel:     cancel,
			domain.EventNetworkEnd:     dropped,
			domain.EventTimeout:        timedOut,
		},
		domain.StateAwaitingFailover: {
			domain.EventHeld:           {err: notNow},
			domain.EventNoFunds:        {err: notNow},
			domain.EventChargingOff:    {err: notNow},
			domain.EventChargingFailed: {err: notNow},
			domain.EventUnavailable:    {err: notNow},
			domain.EventAppContinue:    screen,
			domain.EventAppEnd:         last,
			domain.EventAppMissed:      failed,
			domain.EventUserInput:      {err: notNow},
			domain.EventUserCancel:     cancel,
			domain.EventNetworkEnd:     dropped,
			domain.EventTimeout:        timedOut,
		},
		domain.StateAwaitingUser: {
			domain.EventHeld:           {err: notNow},
			domain.EventNoFunds:        {err: notNow},
			domain.EventChargingOff:    {err: notNow},
			domain.EventChargingFailed: {err: notNow},
			// Its code suspended or released meanwhile (task 11.6): the
			// next step ends it with the code's message.
			domain.EventUnavailable: end(domain.ReasonUnavailable, domain.ReplyUnavailable),
			domain.EventAppContinue: {err: notNow},
			domain.EventAppEnd:      {err: notNow},
			domain.EventAppMissed:   {err: notNow},
			domain.EventUserInput:   {next: domain.StateAwaitingApp, reply: domain.ReplyNone},
			domain.EventUserCancel:  cancel,
			domain.EventNetworkEnd:  dropped,
			domain.EventTimeout:     timedOut,
		},
		domain.StateEnded: {},
	}
	for _, ev := range domain.Events {
		table[domain.StateEnded][ev] = row{err: ended}
	}

	if len(table) != len(domain.States) {
		t.Fatalf("the table covers %d states, the engine has %d", len(table), len(domain.States))
	}
	for _, st := range domain.States {
		events, ok := table[st]
		if !ok {
			t.Fatalf("state %s isn't in the table", st)
		}
		if len(events) != len(domain.Events) {
			t.Fatalf("state %s: the table covers %d events, the engine has %d", st, len(events), len(domain.Events))
		}
		for _, ev := range domain.Events {
			want, ok := events[ev]
			if !ok {
				t.Fatalf("%s × %s isn't in the table", st, ev)
			}
			s := domain.Session{State: st, Steps: 2}
			got, reply, err := domain.Step(s, ev)
			if want.err != nil {
				if !errors.Is(err, want.err) {
					t.Errorf("%s × %s: err %v, want %v", st, ev, err, want.err)
				}
				if got != s {
					t.Errorf("%s × %s: a refused event changed the session to %+v", st, ev, got)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s × %s: %v", st, ev, err)
				continue
			}
			if got.State != want.next || got.Reason != want.reason || reply.Kind != want.reply || reply.Continue != want.cont {
				t.Errorf("%s × %s: %s (%q), reply %+v; want %s (%q), reply %s continue %v",
					st, ev, got.State, got.Reason, reply, want.next, want.reason, want.reply, want.cont)
			}
		}
	}
}

// TestStep_FailoverFirst: with a failover URL, a missed budget goes to
// the failover (nothing is sent yet); only the failover's miss ends the
// session with the default message.
func TestStep_FailoverFirst(t *testing.T) {
	s := domain.Session{State: domain.StateAwaitingApp, HasFailover: true}
	s, reply, err := domain.Step(s, domain.EventAppMissed)
	if err != nil || s.State != domain.StateAwaitingFailover || reply.Kind != domain.ReplyNone {
		t.Fatalf("the first miss: %+v, %+v, %v; want awaiting_failover, nothing sent", s, reply, err)
	}
	s, reply, err = domain.Step(s, domain.EventAppMissed)
	if err != nil || s.State != domain.StateEnded || s.Reason != domain.ReasonAppFailed || reply.Kind != domain.ReplyDefault || reply.Continue {
		t.Fatalf("the failover's miss: %+v, %+v, %v; want ended app_failed with the default message", s, reply, err)
	}

	// The failover answering puts the session back on the primary for
	// the next step.
	s = domain.Session{State: domain.StateAwaitingFailover, HasFailover: true}
	s, _, _ = domain.Step(s, domain.EventAppContinue)
	s, _, _ = domain.Step(s, domain.EventUserInput)
	if s.State != domain.StateAwaitingApp {
		t.Fatalf("the next step after a failover's answer: %s, want awaiting_app (the primary first)", s.State)
	}
}

// TestStep_Invariants: a walk through a whole session counts each screen
// sent as a step; an ending is final and keeps its reason.
func TestStep_Invariants(t *testing.T) {
	s := domain.Session{State: domain.StateStarted}
	for _, ev := range []domain.Event{domain.EventHeld, domain.EventAppContinue, domain.EventUserInput, domain.EventAppContinue, domain.EventUserInput, domain.EventAppEnd} {
		var err error
		if s, _, err = domain.Step(s, ev); err != nil {
			t.Fatalf("%s: %v", ev, err)
		}
	}
	if s.State != domain.StateEnded || s.Reason != domain.ReasonAppEnd || s.Steps != 3 {
		t.Fatalf("after three screens: %+v; want ended app_end, 3 steps", s)
	}
	for _, ev := range domain.Events {
		got, _, err := domain.Step(s, ev)
		if !errors.Is(err, domain.ErrEnded) || got != s {
			t.Fatalf("%s after the end: %+v, %v", ev, got, err)
		}
	}
	for _, r := range domain.Reasons {
		if r == "" {
			t.Fatal("an empty reason is listed")
		}
	}
	// An unknown state or event is a corrupt session or a bug, not an
	// ordinary refusal.
	ordinary := func(err error) bool { return errors.Is(err, domain.ErrNotNow) || errors.Is(err, domain.ErrEnded) }
	if _, _, err := domain.Step(domain.Session{State: "talking"}, domain.EventHeld); err == nil || ordinary(err) {
		t.Fatalf("an unknown state was stepped: %v", err)
	}
	if _, _, err := domain.Step(domain.Session{State: domain.StateStarted}, "ring"); err == nil || ordinary(err) {
		t.Fatalf("an unknown event was stepped: %v", err)
	}
}

// TestDeadlines: the gateway's response budget less the margin is v4's
// to spend on the client's URL; with a failover URL, the primary gets the
// first half and the failover the rest, both within the budget.
func TestDeadlines(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	budget, margin := 5*time.Second, 500*time.Millisecond

	primary, failover := domain.Deadlines(at, budget, margin, false)
	if !primary.Equal(at.Add(4500*time.Millisecond)) || !failover.IsZero() {
		t.Fatalf("no failover: %v, %v; want the whole 4.5s for the primary", primary, failover)
	}
	primary, failover = domain.Deadlines(at, budget, margin, true)
	if !primary.Equal(at.Add(2250*time.Millisecond)) || !failover.Equal(at.Add(4500*time.Millisecond)) {
		t.Fatalf("with a failover: %v, %v; want 2.25s then 4.5s", primary, failover)
	}
}

// TestExpired: a session lives for the network's timeout from its last
// step, not from its start; at the timeout exactly it has expired.
func TestExpired(t *testing.T) {
	last := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	timeout := 180 * time.Second
	for _, c := range []struct {
		name string
		now  time.Time
		want bool
	}{
		{"just after the step", last.Add(time.Second), false},
		{"a moment before the timeout", last.Add(timeout - time.Millisecond), false},
		{"at the timeout", last.Add(timeout), true},
		{"after it", last.Add(timeout + time.Minute), true},
	} {
		s := domain.Session{State: domain.StateAwaitingUser, LastStepAt: last}
		if got := domain.Expired(s, c.now, timeout); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if domain.Expired(domain.Session{State: domain.StateEnded, LastStepAt: last}, last.Add(time.Hour), timeout) {
		t.Error("an ended session expired again")
	}
}
