// Package domain holds applications' business rules. Pure Go, no I/O.
package domain

import (
	"errors"
	"fmt"
	"slices"
)

// Kind is what an application is for (data model §14). The values are
// billing's asset kinds, so an activation names its kind as billing
// expects it.
type Kind string

const (
	KindSenderID  Kind = "sender_id"
	KindShortcode Kind = "shortcode"
	KindUSSDCode  Kind = "ussd_code"
)

// Kinds lists every kind.
var Kinds = []Kind{KindSenderID, KindShortcode, KindUSSDCode}

// State is one network item's state (system design §7, OQ-53). An
// application has an item per network, and each moves on its own.
type State string

// The main path, in order. Sender IDs skip sourcing and choosing: the
// client proposes the name, so there is no list to choose from.
const (
	StateDraft           State = "draft"
	StateSubmitted       State = "submitted"
	StateSourcingOptions State = "sourcing_options"
	StateClientChoosing  State = "client_choosing"
	StateApplying        State = "applying"
	StateAwaitingPayment State = "approved_awaiting_payment"
	StateActive          State = "active"
)

// The side states. Every one but suspended is an ending: reapplying is a
// new application, never a move back.
const (
	StateRejected  State = "rejected"
	StateLapsed    State = "lapsed"
	StateSuspended State = "suspended"
	StateExpired   State = "expired"
	StateWithdrawn State = "withdrawn"
)

// States lists every state, the main path first.
var States = []State{
	StateDraft, StateSubmitted, StateSourcingOptions, StateClientChoosing,
	StateApplying, StateAwaitingPayment, StateActive,
	StateRejected, StateLapsed, StateSuspended, StateExpired, StateWithdrawn,
}

// Event is something that moves an item.
type Event string

const (
	EventSubmit        Event = "submit"         // client: the wizard is done
	EventStartSourcing Event = "start_sourcing" // staff: asking the MNO which codes are free
	EventOfferOptions  Event = "offer_options"  // staff: the MNO's options recorded for the client
	EventRequestMore   Event = "request_more"   // client: none of the options suit
	EventChooseOption  Event = "choose_option"  // client: one option picked
	EventStartApplying Event = "start_applying" // staff: a sender ID goes straight to the MNO
	EventApprove       Event = "approve"        // staff: the MNO approved it
	EventReject        Event = "reject"         // staff: the MNO or VASPRO refused it
	EventWithdraw      Event = "withdraw"       // client: before payment
	EventPay           Event = "pay"            // system: the invoice is paid
	EventLapse         Event = "lapse"          // system: the payment window passed
	EventSuspend       Event = "suspend"        // staff (misuse) or system (an unpaid invoice)
	EventReactivate    Event = "reactivate"     // staff or system
	EventExpire        Event = "expire"         // staff or system: not renewed
)

// Events lists every event.
var Events = []Event{
	EventSubmit, EventStartSourcing, EventOfferOptions, EventRequestMore,
	EventChooseOption, EventStartApplying, EventApprove, EventReject,
	EventWithdraw, EventPay, EventLapse, EventSuspend, EventReactivate,
	EventExpire,
}

// Actor is who makes a move.
type Actor string

const (
	ActorClient Actor = "client"
	ActorStaff  Actor = "staff"
	ActorSystem Actor = "system"
)

// Actors lists every actor.
var Actors = []Actor{ActorClient, ActorStaff, ActorSystem}

// Move is a requested change of one item's state.
type Move struct {
	From  State
	Event Event
	Actor Actor
	Kind  Kind
	// Sandbox items run through every state on their own (system
	// design §7): there the system may also make staff's and the
	// client's moves.
	Sandbox bool
}

var (
	ErrUnknownState = errors.New("domain: unknown application state")
	ErrUnknownEvent = errors.New("domain: unknown application event")
	ErrUnknownActor = errors.New("domain: unknown actor")
	ErrUnknownKind  = errors.New("domain: unknown application kind")
	ErrNotForKind   = errors.New("domain: this step isn't part of this kind of application")
	ErrNotFromState = errors.New("domain: this step can't be taken from the item's state")
	ErrNotYourMove  = errors.New("domain: this step isn't this actor's to take")
)

// rule is one allowed move: from a state, by an event, to a state, by
// these actors.
type rule struct {
	from   State
	event  Event
	to     State
	actors []Actor
}

var (
	clientOnly    = []Actor{ActorClient}
	staffOnly     = []Actor{ActorStaff}
	systemOnly    = []Actor{ActorSystem}
	staffOrSystem = []Actor{ActorStaff, ActorSystem}
)

// rules is the state machine (system design §7, OQ-53). Which of them a
// kind uses is decided by codeOnly and senderIDOnly.
var rules = []rule{
	{StateDraft, EventSubmit, StateSubmitted, clientOnly},

	{StateSubmitted, EventStartSourcing, StateSourcingOptions, staffOnly},
	{StateSourcingOptions, EventOfferOptions, StateClientChoosing, staffOnly},
	{StateClientChoosing, EventRequestMore, StateSourcingOptions, clientOnly},
	{StateClientChoosing, EventChooseOption, StateApplying, clientOnly},
	{StateSubmitted, EventStartApplying, StateApplying, staffOnly},

	{StateApplying, EventApprove, StateAwaitingPayment, staffOnly},

	{StateSubmitted, EventReject, StateRejected, staffOnly},
	{StateSourcingOptions, EventReject, StateRejected, staffOnly},
	{StateClientChoosing, EventReject, StateRejected, staffOnly},
	{StateApplying, EventReject, StateRejected, staffOnly},

	{StateDraft, EventWithdraw, StateWithdrawn, clientOnly},
	{StateSubmitted, EventWithdraw, StateWithdrawn, clientOnly},
	{StateSourcingOptions, EventWithdraw, StateWithdrawn, clientOnly},
	{StateClientChoosing, EventWithdraw, StateWithdrawn, clientOnly},
	{StateApplying, EventWithdraw, StateWithdrawn, clientOnly},
	{StateAwaitingPayment, EventWithdraw, StateWithdrawn, clientOnly},

	{StateAwaitingPayment, EventPay, StateActive, systemOnly},
	{StateAwaitingPayment, EventLapse, StateLapsed, systemOnly},

	{StateActive, EventSuspend, StateSuspended, staffOrSystem},
	{StateSuspended, EventReactivate, StateActive, staffOrSystem},
	{StateActive, EventExpire, StateExpired, staffOrSystem},
	{StateSuspended, EventExpire, StateExpired, staffOrSystem},
}

// codeOnly is what only a kind with a list of options (shortcodes, USSD
// codes) goes through; senderIDOnly what only a sender ID does.
var (
	codeOnly = map[any]bool{
		EventStartSourcing: true, EventOfferOptions: true, EventRequestMore: true, EventChooseOption: true,
		StateSourcingOptions: true, StateClientChoosing: true,
	}
	senderIDOnly = map[any]bool{EventStartApplying: true}
)

// Decide returns the state a move leads to, or why it's refused: an
// unknown value, a step its kind doesn't have (ErrNotForKind), a step
// the item's state doesn't allow (ErrNotFromState), then someone else's
// step (ErrNotYourMove). In the sandbox the system may take anyone's
// step, so an unattended application runs through every state; it
// never makes the system's own steps anyone else's.
func Decide(m Move) (State, error) {
	if err := m.check(); err != nil {
		return "", err
	}
	if !m.Kind.has(m.Event) || !m.Kind.has(m.From) {
		return "", fmt.Errorf("%w: %s from %s for a %s", ErrNotForKind, m.Event, m.From, m.Kind)
	}
	for _, r := range rules {
		if r.from != m.From || r.event != m.Event {
			continue
		}
		if slices.Contains(r.actors, m.Actor) || (m.Sandbox && m.Actor == ActorSystem) {
			return r.to, nil
		}
		return "", fmt.Errorf("%w: %s from %s by %s", ErrNotYourMove, m.Event, m.From, m.Actor)
	}
	return "", fmt.Errorf("%w: %s from %s", ErrNotFromState, m.Event, m.From)
}

func (m Move) check() error {
	switch {
	case !slices.Contains(States, m.From):
		return fmt.Errorf("%w: %q", ErrUnknownState, m.From)
	case !slices.Contains(Events, m.Event):
		return fmt.Errorf("%w: %q", ErrUnknownEvent, m.Event)
	case !slices.Contains(Actors, m.Actor):
		return fmt.Errorf("%w: %q", ErrUnknownActor, m.Actor)
	case !slices.Contains(Kinds, m.Kind):
		return fmt.Errorf("%w: %q", ErrUnknownKind, m.Kind)
	}
	return nil
}

// has reports whether a kind goes through a state or event.
func (k Kind) has(v any) bool {
	if k == KindSenderID {
		return !codeOnly[v]
	}
	return !senderIDOnly[v]
}

// Final reports whether s is an ending. Suspended isn't: it's
// reactivated or expires.
func (s State) Final() bool {
	switch s {
	case StateRejected, StateLapsed, StateExpired, StateWithdrawn:
		return true
	}
	return false
}

// Summary is an application's status, from its network items: the state
// it waits on, and whether some items are elsewhere.
type Summary struct {
	State  State
	Partly bool
}

// ErrNoItems is an application with no network items.
var ErrNoItems = errors.New("domain: an application has at least one network")

// summaryOrder is which state an application shows when its items
// differ: what waits on the client first, then staff's work, then what's
// live, then the endings.
var summaryOrder = []State{
	StateClientChoosing, StateAwaitingPayment, StateSuspended, StateDraft,
	StateSubmitted, StateSourcingOptions, StateApplying,
	StateActive,
	StateRejected, StateLapsed, StateExpired, StateWithdrawn,
}

// Summarise gives an application's status from its items' states: the
// first of them in summaryOrder, Partly when the items differ.
func Summarise(items []State) (Summary, error) {
	if len(items) == 0 {
		return Summary{}, ErrNoItems
	}
	best := -1
	for _, s := range items {
		i := slices.Index(summaryOrder, s)
		if i < 0 {
			return Summary{}, fmt.Errorf("%w: %q", ErrUnknownState, s)
		}
		if best < 0 || i < best {
			best = i
		}
	}
	sum := Summary{State: summaryOrder[best]}
	for _, s := range items {
		if s != sum.State {
			sum.Partly = true
		}
	}
	return sum, nil
}
