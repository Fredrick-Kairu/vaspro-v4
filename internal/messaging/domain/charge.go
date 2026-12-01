package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Status is a message's status (system design §5; data model §11's
// messaging.message_status).
type Status string

const (
	StatusAccepted  Status = "accepted"
	StatusQueued    Status = "queued"
	StatusSent      Status = "sent"
	StatusDelivered Status = "delivered"
	StatusFailed    Status = "failed"
	StatusExpired   Status = "expired"
	StatusRejected  Status = "rejected"
)

// Final reports a status that never changes.
func (s Status) Final() bool {
	switch s {
	case StatusDelivered, StatusFailed, StatusExpired, StatusRejected:
		return true
	}
	return false
}

var (
	// ErrInvalidCharge is a charge that can't be worked out: no segments
	// or too many, a rate that isn't positive, or no messages.
	ErrInvalidCharge = errors.New("invalid charge")
	// ErrNotFinal is a message whose outcome isn't known yet.
	ErrNotFinal = errors.New("message not final")
)

// MessageTokens is what a message costs: its segments times the rate
// card's tokens per event (task 7.6, data model §11).
func MessageTokens(segments int, tokensPerEvent decimal.Decimal) (decimal.Decimal, error) {
	if segments < 1 || segments > MaxSegments || !tokensPerEvent.IsPositive() {
		return decimal.Zero, fmt.Errorf("%w: %d segments at %s", ErrInvalidCharge, segments, tokensPerEvent)
	}
	return tokensPerEvent.Mul(decimal.NewFromInt(int64(segments))), nil
}

// Billable says whether a final outcome is charged: delivered always;
// failed when its reason is billable in the error catalogue; expired when
// the country's pack says so; rejected never.
func Billable(s Status, reason string, expiredBillable bool) (bool, error) {
	switch s {
	case StatusDelivered:
		return true, nil
	case StatusFailed:
		b, _ := problem.Code(reason).Billable() // unknown or none: not charged
		return b, nil
	case StatusExpired:
		return expiredBillable, nil
	case StatusRejected:
		return false, nil
	}
	return false, fmt.Errorf("%w: %s", ErrNotFinal, s)
}

// Outcome is one message under a hold, once final.
type Outcome struct {
	Status Status
	Reason string
	Tokens decimal.Decimal
}

// Capture is what a hold captures once every message under it is final
// (data model §11): the tokens of the billable ones, and their count as
// the events. The rest of the hold is released. Zero means release it
// all.
func Capture(outcomes []Outcome, expiredBillable bool) (decimal.Decimal, int64, error) {
	if len(outcomes) == 0 {
		return decimal.Zero, 0, fmt.Errorf("%w: no messages", ErrInvalidCharge)
	}
	tokens, events := decimal.Zero, int64(0)
	for _, o := range outcomes {
		b, err := Billable(o.Status, o.Reason, expiredBillable)
		if err != nil {
			return decimal.Zero, 0, err
		}
		if b {
			tokens = tokens.Add(o.Tokens)
			events++
		}
	}
	return tokens, events, nil
}

// holdMargin is how long a hold outlives the last message under it.
const holdMargin = time.Hour

// MessageExpiry is a message's deadline (task 7.10, OQ-29): its
// validity counted from when it could first go, now or a queued
// promotional message's window, the same point its hold counts from.
func MessageExpiry(now, sendAfter time.Time, validity time.Duration) time.Time {
	from := now
	if sendAfter.After(now) {
		from = sendAfter
	}
	return from.Add(validity)
}

// HoldExpiry is when a hold may expire: an hour after its message's
// deadline, so every capture or release lands before it.
func HoldExpiry(now, sendAfter time.Time, validity time.Duration) time.Time {
	return MessageExpiry(now, sendAfter, validity).Add(holdMargin)
}

// Expire is what a message's deadline does to it (OQ-29): one that reached
// the engine expires with DLR-7010, charged when the pack charges expired
// messages; one that never left v4 fails with RTE-6002, never charged.
func Expire(sent, expiredBillable bool) (Status, string, bool) {
	if sent {
		return StatusExpired, string(problem.DLR7010), expiredBillable
	}
	return StatusFailed, string(problem.RTE6002), false
}
