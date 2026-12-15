package domain

import (
	"fmt"
	"time"
)

// AlertState is a service wallet's alert (task 11.7, data model §5).
type AlertState string

const (
	AlertNone  AlertState = "none"
	AlertLow   AlertState = "low_balance"
	AlertEmpty AlertState = "empty"
)

// AlertCause is what made the ledger look at a wallet's alert again.
type AlertCause int

const (
	// AlertLowered: a hold, capture or charge lowered what's available.
	AlertLowered AlertCause = iota
	// AlertRaised: a purchase, release or expiry raised it; only this
	// clears empty.
	AlertRaised
	// AlertRefused: a hold was refused for tokens: empty, whatever is
	// left.
	AlertRefused
	// AlertLevelSet: the low-balance level changed.
	AlertLevelSet
)

// AlertEvery is the most often each alert event goes out per wallet.
const AlertEvery = time.Hour

// Alert is a wallet's alert in micro-tokens. Level 0 means none is set.
// LowArmed: wallet.low_balance goes out when available next falls below
// the level; it's re-armed only once available rises above it.
type Alert struct {
	Level     int64
	State     AlertState
	LowArmed  bool
	LastLow   *time.Time
	LastEmpty *time.Time
}

// ReviewAlert moves a wallet's alert for its available micro-tokens and
// the cause, and answers whether wallet.low_balance and wallet.empty go
// out now (each at most once per AlertEvery).
func ReviewAlert(a Alert, available int64, cause AlertCause, now time.Time) (Alert, bool, bool) {
	prev := a.State
	empty := cause == AlertRefused || available <= 0 || (prev == AlertEmpty && cause != AlertRaised)

	below, crossed := false, false
	if a.Level > 0 {
		below = available < a.Level
		switch {
		case below && a.LowArmed:
			a.LowArmed, crossed = false, true
		case available > a.Level:
			a.LowArmed = true
		}
	} else {
		a.LowArmed = true
	}

	switch {
	case empty:
		a.State = AlertEmpty
	case below:
		a.State = AlertLow
	default:
		a.State = AlertNone
	}

	sendLow := crossed && due(a.LastLow, now)
	if sendLow {
		a.LastLow = &now
	}
	sendEmpty := empty && (prev != AlertEmpty || cause == AlertRefused) && due(a.LastEmpty, now)
	if sendEmpty {
		a.LastEmpty = &now
	}
	return a, sendLow, sendEmpty
}

func due(last *time.Time, now time.Time) bool {
	return last == nil || !now.Before(last.Add(AlertEvery))
}

// CaptureLate decides a capture of used against an expired token hold
// (task 11.7), with available the wallet's free micro-tokens. Covered,
// the hold is captured after all: held again (a negative Release) and
// unsettled, so settlement posts it. Not covered, nothing changes and the
// caller records an uncollected charge.
func CaptureLate(h Hold, used, available int64) (HoldChange, bool, error) {
	switch {
	case used <= 0:
		return HoldChange{}, false, fmt.Errorf("%w: a capture must use a positive amount", ErrInvalidHold)
	case h.Status != HoldExpired:
		return HoldChange{}, false, fmt.Errorf("%w: hold is %s, not expired", ErrHoldState, h.Status)
	case used > h.Amount:
		return HoldChange{}, false, fmt.Errorf("%w: capture of %d exceeds the hold's %d", ErrHoldState, used, h.Amount)
	case available < used:
		return HoldChange{Replay: true}, false, nil
	}
	return HoldChange{Status: HoldCaptured, Captured: used, Release: -used}, true, nil
}
