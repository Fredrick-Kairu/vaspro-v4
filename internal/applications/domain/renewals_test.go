package domain_test

import (
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
)

// TestRenewalAndExpiry: a renewal falls due at the start of the day
// noticeDays before the operator's expiry date, and an unrenewed item
// expires at the start of that date, both in the client's zone (task
// 10.7, OQ-56).
func TestRenewalAndExpiry(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Date(2027, 12, 11, 0, 0, 0, 0, time.UTC) // a date, as the database gives it
	if got, want := domain.RenewalDueAt(expires, 30, nairobi), time.Date(2027, 11, 10, 21, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("renewal due %s, want %s (11 Nov 00:00 Nairobi)", got, want)
	}
	if got, want := domain.ExpiresAt(expires, nairobi), time.Date(2027, 12, 10, 21, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("expires %s, want %s (11 Dec 00:00 Nairobi)", got, want)
	}
	if got, want := domain.RenewalDueAt(expires, 0, time.UTC), time.Date(2027, 12, 11, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("no notice: due %s, want the expiry itself", got)
	}
	// Across a month and the year: 30 days before 2028-01-05 is 2027-12-06.
	if got, want := domain.RenewalDueAt(time.Date(2028, 1, 5, 0, 0, 0, 0, time.UTC), 30, time.UTC), time.Date(2027, 12, 6, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("across the year: %s, want %s", got, want)
	}
	// A date in another zone keeps its calendar day.
	if got := domain.Today(time.Date(2027, 12, 10, 21, 30, 0, 0, time.UTC), nairobi); got.Format(time.DateOnly) != "2027-12-11" {
		t.Errorf("today in Nairobi at 21:30 UTC is %s", got.Format(time.DateOnly))
	}
}
