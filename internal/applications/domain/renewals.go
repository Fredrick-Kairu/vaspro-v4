package domain

import "time"

// ExpiresAt is when an item whose operator registration ends on the date
// expiresOn (its year, month and day) expires unless renewed: the start of
// that day in the client's zone (task 10.7, OQ-56).
func ExpiresAt(expiresOn time.Time, loc *time.Location) time.Time {
	y, m, d := expiresOn.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc).UTC()
}

// RenewalDueAt is when renewing it with the operator falls due: the start
// of the day noticeDays before expiresOn, in the client's zone.
func RenewalDueAt(expiresOn time.Time, noticeDays int, loc *time.Location) time.Time {
	y, m, d := expiresOn.Date()
	return time.Date(y, m, d-noticeDays, 0, 0, 0, 0, loc).UTC()
}

// Today is the date it is at now in loc, as a UTC midnight (a date's
// form here).
func Today(now time.Time, loc *time.Location) time.Time {
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
