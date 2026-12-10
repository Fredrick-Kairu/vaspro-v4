package domain_test

import (
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
)

// TestEmailed: the client is emailed about moves it didn't make that need
// or report its action (OQ-55); every move still gets a dashboard row and
// a webhook.
func TestEmailed(t *testing.T) {
	emailed := map[domain.State]bool{
		domain.StateClientChoosing: true, domain.StateAwaitingPayment: true, domain.StateActive: true,
		domain.StateRejected: true, domain.StateLapsed: true, domain.StateSuspended: true, domain.StateExpired: true,
	}
	for _, to := range domain.States {
		for _, actor := range []domain.Actor{domain.ActorClient, domain.ActorStaff, domain.ActorSystem} {
			want := emailed[to] && actor != domain.ActorClient
			if got := domain.Emailed(to, actor); got != want {
				t.Errorf("Emailed(%s, %s) = %v, want %v", to, actor, got, want)
			}
		}
	}
}

// TestNextEmailAttempt: a failed email is tried again 1, 5 and 15 minutes
// on, then hourly, until 24 hours after it was first due.
func TestNextEmailAttempt(t *testing.T) {
	first := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		attempts int
		at       time.Time
		want     time.Time
		retry    bool
	}{
		{"after the first", 1, first, first.Add(time.Minute), true},
		{"after the second", 2, first.Add(time.Minute), first.Add(6 * time.Minute), true},
		{"after the third", 3, first.Add(6 * time.Minute), first.Add(21 * time.Minute), true},
		{"after the fourth, hourly", 4, first.Add(21 * time.Minute), first.Add(81 * time.Minute), true},
		{"a second before a day", 30, first.Add(24*time.Hour - time.Second), first.Add(25*time.Hour - time.Second), true},
		{"at a day, given up", 30, first.Add(24 * time.Hour), time.Time{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, retry := domain.NextEmailAttempt(first, c.attempts, c.at)
			if retry != c.retry || !got.Equal(c.want) {
				t.Fatalf("got %s, %v; want %s, %v", got, retry, c.want, c.retry)
			}
		})
	}
}
