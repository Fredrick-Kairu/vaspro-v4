package domain

import "time"

// Phase is a staff step an SLA timer runs on (the pack's
// applications.sla, data model §13).
type Phase string

const (
	PhaseNone     Phase = ""
	PhaseSourcing Phase = "sourcing"
	PhaseApplying Phase = "applying"
)

// PhaseOf is the staff step an item in state is in: a code's sourcing
// runs from submission until options are offered; applying runs from the
// choice (or a sender ID's submission) until the operator decides. Every
// other state is the client's or the system's turn, or an ending.
func PhaseOf(state State, kind Kind) Phase {
	switch {
	case state == StateApplying:
		return PhaseApplying
	case state == StateSubmitted && kind == KindSenderID:
		return PhaseApplying
	case state == StateSubmitted, state == StateSourcingOptions:
		return PhaseSourcing
	}
	return PhaseNone
}

// AddWorkingDays is days working days (Monday to Friday) after from, in
// loc: each moves to the same local time on the next weekday. A start on
// a Saturday or Sunday counts from the Monday's start. Public holidays
// aren't counted yet (an open point in data model §13).
func AddWorkingDays(from time.Time, days int, loc *time.Location) time.Time {
	t := from.In(loc)
	if isWeekend(t) {
		for isWeekend(t) {
			t = t.AddDate(0, 0, 1)
		}
		t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	}
	for days > 0 {
		t = t.AddDate(0, 0, 1)
		if !isWeekend(t) {
			days--
		}
	}
	return t
}

func isWeekend(t time.Time) bool {
	return t.Weekday() == time.Saturday || t.Weekday() == time.Sunday
}
