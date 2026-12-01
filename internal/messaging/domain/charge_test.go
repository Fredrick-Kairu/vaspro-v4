package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestMessageTokens(t *testing.T) {
	cases := []struct {
		segments int
		rate     string
		want     string
	}{
		{1, "1", "1"},
		{3, "1", "3"},
		{3, "1.5", "4.5"},
		{15, "0.333333", "4.999995"},
	}
	for _, tc := range cases {
		got, err := domain.MessageTokens(tc.segments, dec(tc.rate))
		if err != nil || !got.Equal(dec(tc.want)) {
			t.Errorf("MessageTokens(%d, %s) = %s, %v; want %s", tc.segments, tc.rate, got, err, tc.want)
		}
	}
	for _, bad := range []struct {
		segments int
		rate     string
	}{{0, "1"}, {16, "1"}, {1, "0"}, {1, "-1"}} {
		if _, err := domain.MessageTokens(bad.segments, dec(bad.rate)); !errors.Is(err, domain.ErrInvalidCharge) {
			t.Errorf("MessageTokens(%d, %s): %v, want ErrInvalidCharge", bad.segments, bad.rate, err)
		}
	}
}

// TestBillable: which final outcomes are charged (system design §5's
// status table, data model §11).
func TestBillable(t *testing.T) {
	cases := []struct {
		name            string
		status          domain.Status
		reason          string
		expiredBillable bool
		want            bool
	}{
		{"delivered", domain.StatusDelivered, "", false, true},
		{"failed, unknown number (not billable in the catalogue)", domain.StatusFailed, "DLR-7001", false, false},
		{"failed with no reason", domain.StatusFailed, "", false, false},
		{"failed with a code not in the catalogue", domain.StatusFailed, "DLR-0000", false, false},
		{"expired where the pack doesn't charge it", domain.StatusExpired, "DLR-7010", false, false},
		{"expired where the pack charges it", domain.StatusExpired, "DLR-7010", true, true},
		{"rejected, never", domain.StatusRejected, "CMP-4030", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := domain.Billable(tc.status, tc.reason, tc.expiredBillable)
			if err != nil || got != tc.want {
				t.Fatalf("Billable = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	for _, s := range []domain.Status{domain.StatusAccepted, domain.StatusQueued, domain.StatusSent, "bounced"} {
		if _, err := domain.Billable(s, "", false); !errors.Is(err, domain.ErrNotFinal) {
			t.Errorf("Billable(%s): %v, want ErrNotFinal", s, err)
		}
	}
}

// TestCapture: what a hold captures once all its messages are final.
func TestCapture(t *testing.T) {
	outcomes := func(n int, status domain.Status, reason, tokens string) []domain.Outcome {
		out := make([]domain.Outcome, n)
		for i := range out {
			out[i] = domain.Outcome{Status: status, Reason: reason, Tokens: dec(tokens)}
		}
		return out
	}
	t.Run("the worked example: 400 held, 380 delivered, 20 failed", func(t *testing.T) {
		all := append(outcomes(380, domain.StatusDelivered, "", "1"), outcomes(20, domain.StatusFailed, "DLR-7001", "1")...)
		tokens, events, err := domain.Capture(all, false)
		if err != nil || !tokens.Equal(dec("380")) || events != 380 {
			t.Fatalf("Capture = %s, %d, %v; want 380 tokens over 380 events (20 released)", tokens, events, err)
		}
	})
	t.Run("multi-segment messages count tokens, one event each", func(t *testing.T) {
		all := append(outcomes(2, domain.StatusDelivered, "", "3"), outcomes(1, domain.StatusDelivered, "", "1.5")...)
		tokens, events, err := domain.Capture(all, false)
		if err != nil || !tokens.Equal(dec("7.5")) || events != 3 {
			t.Fatalf("Capture = %s, %d, %v", tokens, events, err)
		}
	})
	t.Run("expired per the pack", func(t *testing.T) {
		all := append(outcomes(3, domain.StatusDelivered, "", "1"), outcomes(2, domain.StatusExpired, "DLR-7010", "1")...)
		if tokens, events, _ := domain.Capture(all, false); !tokens.Equal(dec("3")) || events != 3 {
			t.Errorf("not billable: %s, %d", tokens, events)
		}
		if tokens, events, _ := domain.Capture(all, true); !tokens.Equal(dec("5")) || events != 5 {
			t.Errorf("billable: %s, %d", tokens, events)
		}
	})
	t.Run("nothing billable captures nothing", func(t *testing.T) {
		tokens, events, err := domain.Capture(outcomes(4, domain.StatusFailed, "DLR-7001", "1"), false)
		if err != nil || !tokens.IsZero() || events != 0 {
			t.Fatalf("Capture = %s, %d, %v; want 0, 0 (the whole hold released)", tokens, events, err)
		}
	})
	t.Run("not while a message is open", func(t *testing.T) {
		all := append(outcomes(3, domain.StatusDelivered, "", "1"), outcomes(1, domain.StatusSent, "", "1")...)
		if _, _, err := domain.Capture(all, false); !errors.Is(err, domain.ErrNotFinal) {
			t.Fatalf("Capture = %v, want ErrNotFinal", err)
		}
	})
	t.Run("no messages", func(t *testing.T) {
		if _, _, err := domain.Capture(nil, false); !errors.Is(err, domain.ErrInvalidCharge) {
			t.Fatalf("Capture(nil) = %v", err)
		}
	})
}

// TestHoldExpiry: a hold outlives every message under it by an hour:
// from when the last could be sent (a queued promotional message waits
// for its window), plus the validity.
func TestHoldExpiry(t *testing.T) {
	now := time.Date(2026, 11, 24, 21, 0, 0, 0, time.UTC)
	window := time.Date(2026, 11, 25, 5, 0, 0, 0, time.UTC) // 08:00 Nairobi
	if got := domain.HoldExpiry(now, time.Time{}, 48*time.Hour); !got.Equal(now.Add(49 * time.Hour)) {
		t.Errorf("sent now: %s", got)
	}
	if got := domain.HoldExpiry(now, window, 48*time.Hour); !got.Equal(window.Add(49 * time.Hour)) {
		t.Errorf("queued for the window: %s", got)
	}
	if got := domain.HoldExpiry(now, now.Add(-time.Hour), 48*time.Hour); !got.Equal(now.Add(49 * time.Hour)) {
		t.Errorf("a window already open: %s", got)
	}
}

// TestMessageExpiry (task 7.10, OQ-29): a message's validity runs from
// when it could first go, the hold's anchor, so its hold outlives it by
// exactly an hour.
func TestMessageExpiry(t *testing.T) {
	now := time.Date(2026, 11, 24, 21, 0, 0, 0, time.UTC)
	window := time.Date(2026, 11, 25, 5, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		sendAfter time.Time
		want      time.Time
	}{
		"sent now":              {time.Time{}, now.Add(48 * time.Hour)},
		"queued for the window": {window, window.Add(48 * time.Hour)},
		"a window already open": {now.Add(-time.Hour), now.Add(48 * time.Hour)},
	} {
		got := domain.MessageExpiry(now, c.sendAfter, 48*time.Hour)
		if !got.Equal(c.want) {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
		if hold := domain.HoldExpiry(now, c.sendAfter, 48*time.Hour); !hold.Equal(got.Add(time.Hour)) {
			t.Errorf("%s: the hold expires at %s, not an hour after the message", name, hold)
		}
	}
}

// TestExpire (OQ-29): at its deadline a message that reached the engine
// expires with DLR-7010, charged as the pack says; one that never left v4
// fails RTE-6002, never charged.
func TestExpire(t *testing.T) {
	for _, c := range []struct {
		name           string
		sent, billable bool
		status         domain.Status
		reason         string
		charged        bool
	}{
		{"sent, the pack doesn't charge expiry (KE)", true, false, domain.StatusExpired, "DLR-7010", false},
		{"sent, the pack charges expiry", true, true, domain.StatusExpired, "DLR-7010", true},
		{"never sent", false, true, domain.StatusFailed, "RTE-6002", false},
	} {
		s, reason, charged := domain.Expire(c.sent, c.billable)
		if s != c.status || reason != c.reason || charged != c.charged {
			t.Errorf("%s: %s %s %v", c.name, s, reason, charged)
		}
	}
}
