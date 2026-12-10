package domain

import "time"

// emailedStates are the states a client is emailed about reaching: the
// ones that need its action (choosing, paying) or report an outcome
// (task 10.6, OQ-55).
var emailedStates = map[State]bool{
	StateClientChoosing: true, StateAwaitingPayment: true, StateActive: true,
	StateRejected: true, StateLapsed: true, StateSuspended: true, StateExpired: true,
}

// Emailed reports whether a move to to by actor is emailed to the client:
// one it didn't make itself, to a state in emailedStates. Every move
// still gets a dashboard notification and application.status_changed;
// sandbox applications are never emailed (the caller's rule).
func Emailed(to State, actor Actor) bool {
	return actor != ActorClient && emailedStates[to]
}

// EmailRetention is how long a notification's email is tried for after
// it was first due.
const EmailRetention = 24 * time.Hour

// emailWaits are the waits after each failed attempt; after the last,
// hourly.
var emailWaits = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// NextEmailAttempt is when an email first due at first, failed attempts
// times by now, is tried again; false once EmailRetention has passed, when
// it's given up.
func NextEmailAttempt(first time.Time, attempts int, now time.Time) (time.Time, bool) {
	if !now.Before(first.Add(EmailRetention)) {
		return time.Time{}, false
	}
	wait := time.Hour
	if attempts >= 1 && attempts <= len(emailWaits) {
		wait = emailWaits[attempts-1]
	}
	return now.Add(wait), true
}
