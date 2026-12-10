package domain_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
)

const (
	draft     = domain.StateDraft
	submitted = domain.StateSubmitted
	sourcing  = domain.StateSourcingOptions
	choosing  = domain.StateClientChoosing
	applying  = domain.StateApplying
	awaiting  = domain.StateAwaitingPayment
	active    = domain.StateActive
	rejected  = domain.StateRejected
	lapsed    = domain.StateLapsed
	suspended = domain.StateSuspended
	expired   = domain.StateExpired
	withdrawn = domain.StateWithdrawn

	client = domain.ActorClient
	staff  = domain.ActorStaff
	system = domain.ActorSystem

	senderID  = domain.KindSenderID
	shortcode = domain.KindShortcode
	ussd      = domain.KindUSSDCode
)

var (
	allKinds = []domain.Kind{senderID, shortcode, ussd}
	codes    = []domain.Kind{shortcode, ussd} // the kinds with a list of options
)

// allowed is every move the state machine makes outside the sandbox,
// written out from system design §7 and OQ-53. Anything not here is
// refused.
var allowed = []struct {
	event  domain.Event
	from   domain.State
	to     domain.State
	actors []domain.Actor
	kinds  []domain.Kind
}{
	{domain.EventSubmit, draft, submitted, []domain.Actor{client}, allKinds},

	// Codes: staff source options, the client picks or asks for more.
	{domain.EventStartSourcing, submitted, sourcing, []domain.Actor{staff}, codes},
	{domain.EventOfferOptions, sourcing, choosing, []domain.Actor{staff}, codes},
	{domain.EventRequestMore, choosing, sourcing, []domain.Actor{client}, codes},
	{domain.EventChooseOption, choosing, applying, []domain.Actor{client}, codes},

	// Sender IDs: the client proposed the name, so staff apply at once.
	{domain.EventStartApplying, submitted, applying, []domain.Actor{staff}, []domain.Kind{senderID}},

	{domain.EventApprove, applying, awaiting, []domain.Actor{staff}, allKinds},

	{domain.EventReject, submitted, rejected, []domain.Actor{staff}, allKinds},
	{domain.EventReject, sourcing, rejected, []domain.Actor{staff}, codes},
	{domain.EventReject, choosing, rejected, []domain.Actor{staff}, codes},
	{domain.EventReject, applying, rejected, []domain.Actor{staff}, allKinds},

	// Withdrawn: the client, any time before payment (OQ-53).
	{domain.EventWithdraw, draft, withdrawn, []domain.Actor{client}, allKinds},
	{domain.EventWithdraw, submitted, withdrawn, []domain.Actor{client}, allKinds},
	{domain.EventWithdraw, sourcing, withdrawn, []domain.Actor{client}, codes},
	{domain.EventWithdraw, choosing, withdrawn, []domain.Actor{client}, codes},
	{domain.EventWithdraw, applying, withdrawn, []domain.Actor{client}, allKinds},
	{domain.EventWithdraw, awaiting, withdrawn, []domain.Actor{client}, allKinds},

	{domain.EventPay, awaiting, active, []domain.Actor{system}, allKinds},
	{domain.EventLapse, awaiting, lapsed, []domain.Actor{system}, allKinds},

	{domain.EventSuspend, active, suspended, []domain.Actor{staff, system}, allKinds},
	{domain.EventReactivate, suspended, active, []domain.Actor{staff, system}, allKinds},
	{domain.EventExpire, active, expired, []domain.Actor{staff, system}, allKinds},
	{domain.EventExpire, suspended, expired, []domain.Actor{staff, system}, allKinds},
}

// expect is what the allowed table says of a move: the state it leads
// to, or ok false. In the sandbox the system may make anyone's move.
func expect(m domain.Move) (domain.State, bool) {
	for _, a := range allowed {
		if a.event != m.Event || a.from != m.From || !slices.Contains(a.kinds, m.Kind) {
			continue
		}
		if slices.Contains(a.actors, m.Actor) || (m.Sandbox && m.Actor == system) {
			return a.to, true
		}
	}
	return "", false
}

func TestDecide_EveryMove(t *testing.T) {
	refusals := []error{domain.ErrNotForKind, domain.ErrNotFromState, domain.ErrNotYourMove}
	moves := 0
	for _, kind := range domain.Kinds {
		for _, from := range domain.States {
			for _, event := range domain.Events {
				for _, actor := range domain.Actors {
					for _, sandbox := range []bool{false, true} {
						m := domain.Move{From: from, Event: event, Actor: actor, Kind: kind, Sandbox: sandbox}
						want, ok := expect(m)
						got, err := domain.Decide(m)
						if ok {
							moves++
							if err != nil || got != want {
								t.Errorf("%+v: got %q, %v; want %q", m, got, err, want)
							}
							continue
						}
						if got != "" || !slices.ContainsFunc(refusals, func(r error) bool { return errors.Is(err, r) }) {
							t.Errorf("%+v: got %q, %v; want a refusal", m, got, err)
						}
					}
				}
			}
		}
	}
	if moves == 0 {
		t.Fatal("no move was allowed")
	}
}

// TestDecide_Refusals pins which refusal each kind of wrong move gets,
// so the API can tell a client why.
func TestDecide_Refusals(t *testing.T) {
	cases := []struct {
		name string
		m    domain.Move
		want error
	}{
		{"a sender ID has no options to source", domain.Move{From: submitted, Event: domain.EventStartSourcing, Actor: staff, Kind: senderID}, domain.ErrNotForKind},
		{"a sender ID has no options to choose", domain.Move{From: applying, Event: domain.EventChooseOption, Actor: client, Kind: senderID}, domain.ErrNotForKind},
		{"a sender ID is never sourcing", domain.Move{From: sourcing, Event: domain.EventWithdraw, Actor: client, Kind: senderID}, domain.ErrNotForKind},
		{"a sender ID is never choosing", domain.Move{From: choosing, Event: domain.EventReject, Actor: staff, Kind: senderID}, domain.ErrNotForKind},
		{"a shortcode isn't applied for before it's chosen", domain.Move{From: submitted, Event: domain.EventStartApplying, Actor: staff, Kind: shortcode}, domain.ErrNotForKind},

		{"nothing is approved before it's applied for", domain.Move{From: submitted, Event: domain.EventApprove, Actor: staff, Kind: senderID}, domain.ErrNotFromState},
		{"a paid code can't be withdrawn", domain.Move{From: active, Event: domain.EventWithdraw, Actor: client, Kind: shortcode}, domain.ErrNotFromState},
		{"an approved code isn't rejected, it lapses", domain.Move{From: awaiting, Event: domain.EventReject, Actor: staff, Kind: ussd}, domain.ErrNotFromState},
		{"a rejected item is never reopened", domain.Move{From: rejected, Event: domain.EventSubmit, Actor: client, Kind: senderID}, domain.ErrNotFromState},
		{"a lapsed item is never paid", domain.Move{From: lapsed, Event: domain.EventPay, Actor: system, Kind: shortcode}, domain.ErrNotFromState},
		{"an expired item is never reactivated", domain.Move{From: expired, Event: domain.EventReactivate, Actor: staff, Kind: ussd}, domain.ErrNotFromState},
		{"a withdrawn item is never withdrawn again", domain.Move{From: withdrawn, Event: domain.EventWithdraw, Actor: client, Kind: senderID}, domain.ErrNotFromState},
		{"only an active item is suspended", domain.Move{From: awaiting, Event: domain.EventSuspend, Actor: staff, Kind: senderID}, domain.ErrNotFromState},

		{"the client can't pay by declaring it", domain.Move{From: awaiting, Event: domain.EventPay, Actor: client, Kind: senderID}, domain.ErrNotYourMove},
		{"staff can't mark a payment either", domain.Move{From: awaiting, Event: domain.EventPay, Actor: staff, Kind: senderID}, domain.ErrNotYourMove},
		{"staff don't lapse a window", domain.Move{From: awaiting, Event: domain.EventLapse, Actor: staff, Kind: shortcode}, domain.ErrNotYourMove},
		{"the client can't approve itself", domain.Move{From: applying, Event: domain.EventApprove, Actor: client, Kind: senderID}, domain.ErrNotYourMove},
		{"staff can't choose for the client", domain.Move{From: choosing, Event: domain.EventChooseOption, Actor: staff, Kind: shortcode}, domain.ErrNotYourMove},
		{"staff can't withdraw for the client", domain.Move{From: submitted, Event: domain.EventWithdraw, Actor: staff, Kind: senderID}, domain.ErrNotYourMove},
		{"the client can't suspend", domain.Move{From: active, Event: domain.EventSuspend, Actor: client, Kind: ussd}, domain.ErrNotYourMove},
		{"the system doesn't approve outside the sandbox", domain.Move{From: applying, Event: domain.EventApprove, Actor: system, Kind: senderID}, domain.ErrNotYourMove},
		{"the system doesn't choose outside the sandbox", domain.Move{From: choosing, Event: domain.EventChooseOption, Actor: system, Kind: ussd}, domain.ErrNotYourMove},
		{"the sandbox doesn't let staff pay", domain.Move{From: awaiting, Event: domain.EventPay, Actor: staff, Kind: senderID, Sandbox: true}, domain.ErrNotYourMove},
		{"the sandbox doesn't let the client approve", domain.Move{From: applying, Event: domain.EventApprove, Actor: client, Kind: senderID, Sandbox: true}, domain.ErrNotYourMove},

		{"an unknown state", domain.Move{From: "pending", Event: domain.EventSubmit, Actor: client, Kind: senderID}, domain.ErrUnknownState},
		{"an unknown event", domain.Move{From: draft, Event: "renew", Actor: client, Kind: senderID}, domain.ErrUnknownEvent},
		{"an unknown actor", domain.Move{From: draft, Event: domain.EventSubmit, Actor: "mno", Kind: senderID}, domain.ErrUnknownActor},
		{"an unknown kind", domain.Move{From: draft, Event: domain.EventSubmit, Actor: client, Kind: "keyword"}, domain.ErrUnknownKind},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := domain.Decide(c.m)
			if !errors.Is(err, c.want) || got != "" {
				t.Fatalf("got %q, %v; want %v", got, err, c.want)
			}
		})
	}
}

// TestDecide_Paths walks each kind from draft to active, and the
// sandbox's unattended run.
func TestDecide_Paths(t *testing.T) {
	type step struct {
		event domain.Event
		actor domain.Actor
		to    domain.State
	}
	walk := func(t *testing.T, kind domain.Kind, sandbox bool, steps []step) {
		t.Helper()
		state := draft
		for _, s := range steps {
			got, err := domain.Decide(domain.Move{From: state, Event: s.event, Actor: s.actor, Kind: kind, Sandbox: sandbox})
			if err != nil || got != s.to {
				t.Fatalf("%s from %s: got %q, %v; want %q", s.event, state, got, err, s.to)
			}
			state = got
		}
	}
	t.Run("a sender ID", func(t *testing.T) {
		walk(t, senderID, false, []step{
			{domain.EventSubmit, client, submitted},
			{domain.EventStartApplying, staff, applying},
			{domain.EventApprove, staff, awaiting},
			{domain.EventPay, system, active},
			{domain.EventSuspend, system, suspended},
			{domain.EventReactivate, system, active},
			{domain.EventExpire, staff, expired},
		})
	})
	t.Run("a shortcode, with a second round of options", func(t *testing.T) {
		walk(t, shortcode, false, []step{
			{domain.EventSubmit, client, submitted},
			{domain.EventStartSourcing, staff, sourcing},
			{domain.EventOfferOptions, staff, choosing},
			{domain.EventRequestMore, client, sourcing},
			{domain.EventOfferOptions, staff, choosing},
			{domain.EventChooseOption, client, applying},
			{domain.EventApprove, staff, awaiting},
			{domain.EventPay, system, active},
		})
	})
	t.Run("a sandbox USSD code with nobody but the system", func(t *testing.T) {
		walk(t, ussd, true, []step{
			{domain.EventSubmit, system, submitted},
			{domain.EventStartSourcing, system, sourcing},
			{domain.EventOfferOptions, system, choosing},
			{domain.EventChooseOption, system, applying},
			{domain.EventApprove, system, awaiting},
			{domain.EventPay, system, active},
		})
	})
}

// TestDecide_Invariants checks rules that hold over every move,
// independently of the allowed table.
func TestDecide_Invariants(t *testing.T) {
	for _, kind := range domain.Kinds {
		for _, from := range domain.States {
			for _, event := range domain.Events {
				for _, actor := range domain.Actors {
					for _, sandbox := range []bool{false, true} {
						m := domain.Move{From: from, Event: event, Actor: actor, Kind: kind, Sandbox: sandbox}
						to, err := domain.Decide(m)
						if err != nil {
							continue
						}
						name := fmt.Sprintf("%+v -> %s", m, to)
						if from.Final() {
							t.Errorf("%s: an ending moved", name)
						}
						if from == to {
							t.Errorf("%s: a move that changes nothing", name)
						}
						if (from == awaiting && (to == active || to == lapsed)) && actor != system {
							t.Errorf("%s: only the system activates on payment and lapses", name)
						}
						if actor == client && slices.Contains([]domain.State{submitted, sourcing, applying, active, suspended}, from) && to != withdrawn {
							t.Errorf("%s: the client moved a state that's staff's or the system's", name)
						}
						if kind == senderID && (to == sourcing || to == choosing) {
							t.Errorf("%s: a sender ID reached the options", name)
						}
						if to == withdrawn && actor != client && !sandbox {
							t.Errorf("%s: someone but the client withdrew", name)
						}
						if (from == active || from == suspended) && to == withdrawn {
							t.Errorf("%s: withdrawn after payment", name)
						}
					}
				}
			}
		}
	}
}

func TestFinal(t *testing.T) {
	for _, s := range domain.States {
		want := slices.Contains([]domain.State{rejected, lapsed, expired, withdrawn}, s)
		if s.Final() != want {
			t.Errorf("%s.Final() = %v, want %v", s, s.Final(), want)
		}
	}
}

func TestSummarise(t *testing.T) {
	cases := []struct {
		name  string
		items []domain.State
		want  domain.Summary
	}{
		{"one network", []domain.State{applying}, domain.Summary{State: applying}},
		{"every network alike", []domain.State{active, active, active}, domain.Summary{State: active}},
		{"active on one, pending on another", []domain.State{active, applying}, domain.Summary{State: applying, Partly: true}},
		{"the client's choice first", []domain.State{applying, choosing, sourcing}, domain.Summary{State: choosing, Partly: true}},
		{"a payment due first", []domain.State{active, awaiting, applying}, domain.Summary{State: awaiting, Partly: true}},
		{"a suspension before work in progress", []domain.State{suspended, applying}, domain.Summary{State: suspended, Partly: true}},
		{"work in progress before an ending", []domain.State{rejected, applying}, domain.Summary{State: applying, Partly: true}},
		{"live before an ending", []domain.State{rejected, active}, domain.Summary{State: active, Partly: true}},
		{"endings only", []domain.State{withdrawn, rejected}, domain.Summary{State: rejected, Partly: true}},
		{"all lapsed", []domain.State{lapsed, lapsed}, domain.Summary{State: lapsed}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := domain.Summarise(c.items)
			if err != nil || got != c.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
	if _, err := domain.Summarise(nil); !errors.Is(err, domain.ErrNoItems) {
		t.Errorf("no items: %v", err)
	}
	if _, err := domain.Summarise([]domain.State{active, "pending"}); !errors.Is(err, domain.ErrUnknownState) {
		t.Errorf("an unknown state: %v", err)
	}
}
