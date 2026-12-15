// Package domain holds ussd's business rules. Pure Go, no I/O.
package domain

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// State is where a live session is (data model §14, task 11.3).
type State string

const (
	// StateStarted is the gateway's first request, before the hold.
	StateStarted State = "started"
	// StateAwaitingApp is the app (the menu or the client's URL)
	// answering a step.
	StateAwaitingApp State = "awaiting_app"
	// StateAwaitingFailover is the failover URL answering, after the
	// client's URL missed its share of the budget.
	StateAwaitingFailover State = "awaiting_failover"
	// StateAwaitingUser is a screen sent and the user typing.
	StateAwaitingUser State = "awaiting_user"
	// StateEnded is final.
	StateEnded State = "ended"
)

// States lists every state.
var States = []State{StateStarted, StateAwaitingApp, StateAwaitingFailover, StateAwaitingUser, StateEnded}

// Reason is why a session ended: exactly one per session.
type Reason string

const (
	ReasonAppEnd     Reason = "app_end"     // the menu's end node, or the client's END
	ReasonUserCancel Reason = "user_cancel" // the gateway says the user cancelled
	ReasonNetworkEnd Reason = "network_end" // the gateway says the network ended or dropped it
	ReasonTimeout    Reason = "timeout"     // no step within the network's session timeout
	ReasonAppFailed  Reason = "app_failed"  // the client's URL and its failover missed or failed
	ReasonNoFunds    Reason = "no_funds"    // the session's hold couldn't be placed
	// ReasonChargingNotEnabled: live sessions before charging is wired
	// (task 11.5 until 11.7); never a low-balance alert.
	ReasonChargingNotEnabled Reason = "charging_not_enabled"
	// ReasonChargingFailed: the ledger couldn't place the hold in time
	// (task 11.7); never a low-balance alert, always a page.
	ReasonChargingFailed Reason = "charging_failed"
	ReasonUnavailable    Reason = "unavailable" // the code is suspended, released, or has no app
)

// Reasons lists every reason.
var Reasons = []Reason{ReasonAppEnd, ReasonUserCancel, ReasonNetworkEnd, ReasonTimeout, ReasonAppFailed, ReasonNoFunds, ReasonChargingNotEnabled, ReasonChargingFailed, ReasonUnavailable}

// Event is what happens to a session.
type Event string

const (
	EventHeld        Event = "held"         // the hold was placed (or the sandbox needs none)
	EventNoFunds     Event = "no_funds"     // the hold was refused: the wallet is empty
	EventChargingOff Event = "charging_off" // live, and charging isn't wired yet
	// EventChargingFailed: the ledger was unreachable or missed its share
	// of the budget (task 11.7).
	EventChargingFailed Event = "charging_failed"
	EventUnavailable    Event = "unavailable"  // the code can't serve a session
	EventAppContinue    Event = "app_continue" // the app answered with a screen and waits for input
	EventAppEnd         Event = "app_end"      // the app answered with its last screen
	EventAppMissed      Event = "app_missed"   // the app missed its deadline or failed
	EventUserInput      Event = "user_input"   // the user answered a screen
	EventUserCancel     Event = "user_cancel"
	EventNetworkEnd     Event = "network_end"
	EventTimeout        Event = "timeout"
)

// Events lists every event.
var Events = []Event{EventHeld, EventNoFunds, EventChargingOff, EventChargingFailed, EventUnavailable, EventAppContinue, EventAppEnd,
	EventAppMissed, EventUserInput, EventUserCancel, EventNetworkEnd, EventTimeout}

// ReplyKind is what the gateway is sent for a step.
type ReplyKind string

const (
	ReplyNone        ReplyKind = "none"        // nothing yet, or nothing to show (the user or network has gone)
	ReplyScreen      ReplyKind = "screen"      // the app's screen
	ReplyDefault     ReplyKind = "default"     // the app's default message
	ReplyUnavailable ReplyKind = "unavailable" // the app's or the pack's unavailable message
)

// Reply is the gateway's answer: which text, and whether the session
// continues. The service fills in the text.
type Reply struct {
	Kind     ReplyKind
	Continue bool
}

// Session is a live session's state, as the engine sees it.
type Session struct {
	State  State
	Reason Reason // set once ended
	// Steps counts the screens sent.
	Steps int
	// HasFailover is whether the app has a failover URL.
	HasFailover bool
	// LastStepAt is when the session last moved; its timeout runs from
	// here.
	LastStepAt time.Time
}

var (
	// ErrNotNow: the event can't happen in this state.
	ErrNotNow = errors.New("ussd: the session can't take this event now")
	// ErrEnded: the session has ended; it takes nothing more.
	ErrEnded = errors.New("ussd: the session has ended")
)

// Step moves s on ev. A refused event leaves s as it was.
func Step(s Session, ev Event) (Session, Reply, error) {
	if !slices.Contains(States, s.State) {
		return s, Reply{}, fmt.Errorf("ussd: unknown state %q", s.State)
	}
	if !slices.Contains(Events, ev) {
		return s, Reply{}, fmt.Errorf("ussd: unknown event %q", ev)
	}
	if s.State == StateEnded {
		return s, Reply{}, ErrEnded
	}
	switch ev {
	case EventUserCancel:
		return end(s, ReasonUserCancel, ReplyNone)
	case EventNetworkEnd:
		return end(s, ReasonNetworkEnd, ReplyNone)
	case EventTimeout:
		return end(s, ReasonTimeout, ReplyNone)
	}
	switch s.State {
	case StateStarted:
		switch ev {
		case EventHeld:
			return moved(s, StateAwaitingApp), Reply{Kind: ReplyNone}, nil
		case EventNoFunds:
			return end(s, ReasonNoFunds, ReplyUnavailable)
		case EventChargingOff:
			return end(s, ReasonChargingNotEnabled, ReplyUnavailable)
		case EventChargingFailed:
			return end(s, ReasonChargingFailed, ReplyUnavailable)
		case EventUnavailable:
			return end(s, ReasonUnavailable, ReplyUnavailable)
		}
	case StateAwaitingApp, StateAwaitingFailover:
		switch ev {
		case EventAppContinue:
			s.Steps++
			return moved(s, StateAwaitingUser), Reply{Kind: ReplyScreen, Continue: true}, nil
		case EventAppEnd:
			s.Steps++
			return end(s, ReasonAppEnd, ReplyScreen)
		case EventAppMissed:
			if s.State == StateAwaitingApp && s.HasFailover {
				return moved(s, StateAwaitingFailover), Reply{Kind: ReplyNone}, nil
			}
			return end(s, ReasonAppFailed, ReplyDefault)
		}
	case StateAwaitingUser:
		switch ev {
		case EventUserInput:
			return moved(s, StateAwaitingApp), Reply{Kind: ReplyNone}, nil
		case EventUnavailable: // its code blocked meanwhile (task 11.6)
			return end(s, ReasonUnavailable, ReplyUnavailable)
		}
	}
	return s, Reply{}, ErrNotNow
}

func moved(s Session, to State) Session {
	s.State = to
	return s
}

func end(s Session, r Reason, k ReplyKind) (Session, Reply, error) {
	s.State, s.Reason = StateEnded, r
	return s, Reply{Kind: k}, nil
}

// Deadlines splits a step's time: the gateway's response budget less
// v4's margin, from the step's start. With a failover URL the client's
// URL has the first half and the failover the rest; without one, the
// client's URL has it all (failover is zero).
func Deadlines(stepStart time.Time, budget, margin time.Duration, hasFailover bool) (primary, failover time.Time) {
	usable := budget - margin
	if !hasFailover {
		return stepStart.Add(usable), time.Time{}
	}
	return stepStart.Add(usable / 2), stepStart.Add(usable)
}

// Expired is whether a live session has gone past the network's session
// timeout since its last step.
func Expired(s Session, now time.Time, timeout time.Duration) bool {
	return s.State != StateEnded && !now.Before(s.LastStepAt.Add(timeout))
}
