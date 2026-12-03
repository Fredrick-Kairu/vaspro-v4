package domain

import (
	"errors"
	"fmt"
	"time"
)

// ErrInvalidWindow is a send window, purpose or choice that can't be
// applied.
var ErrInvalidWindow = errors.New("invalid send window")

// SendWindow is a country's hours for promotional messages (the pack's
// send_windows.promotional): from Start until End, local time, "HH:MM".
// A window whose end is earlier than its start runs across midnight.
type SendWindow struct {
	Start string
	End   string
}

// Purpose is a message's purpose (data model §10, §11).
type Purpose string

const (
	Transactional Purpose = "transactional"
	Promotional   Purpose = "promotional"
)

// OutsideWindow is what a request chose for a promotional message
// outside the window (data model §11's campaigns.outside_window).
type OutsideWindow string

const (
	OutsideQueue  OutsideWindow = "queue"
	OutsideReject OutsideWindow = "reject"
)

// WindowDecision says when a message may go: now (both zero), at
// SendAfter (queued), or never (Refused, CMP-4030).
type WindowDecision struct {
	SendAfter time.Time
	Refused   bool
}

// DecideWindow applies the window to a message (task 7.4, system design
// §5): transactional messages go now; a promotional one inside the window
// goes now, and outside it is queued for the next opening or refused, as
// the request chose.
func DecideWindow(p Purpose, w SendWindow, loc *time.Location, now time.Time, outside OutsideWindow) (WindowDecision, error) {
	if outside != OutsideQueue && outside != OutsideReject {
		return WindowDecision{}, fmt.Errorf("%w: outside-window choice %q", ErrInvalidWindow, outside)
	}
	switch p {
	case Transactional:
		return WindowDecision{}, nil
	case Promotional:
	default:
		return WindowDecision{}, fmt.Errorf("%w: purpose %q", ErrInvalidWindow, p)
	}
	next, inside, err := NextSendTime(w, loc, now)
	switch {
	case err != nil:
		return WindowDecision{}, err
	case inside:
		return WindowDecision{}, nil
	case outside == OutsideReject:
		return WindowDecision{Refused: true}, nil
	}
	return WindowDecision{SendAfter: next}, nil
}

// NextSendTime is now when now is inside the window, else the window's
// next opening, judged in loc.
func NextSendTime(w SendWindow, loc *time.Location, now time.Time) (time.Time, bool, error) {
	start, err := clock(w.Start)
	if err != nil {
		return time.Time{}, false, err
	}
	end, err := clock(w.End)
	if err != nil {
		return time.Time{}, false, err
	}
	if start == end {
		return time.Time{}, false, fmt.Errorf("%w: it opens and closes at %s", ErrInvalidWindow, w.Start)
	}
	local := now.In(loc)
	m := local.Hour()*60 + local.Minute()
	inside := start <= m && m < end
	if start > end { // across midnight
		inside = m >= start || m < end
	}
	if inside {
		return now, true, nil
	}
	opening := time.Date(local.Year(), local.Month(), local.Day(), start/60, start%60, 0, 0, loc)
	if !opening.After(local) {
		opening = time.Date(local.Year(), local.Month(), local.Day()+1, start/60, start%60, 0, 0, loc)
	}
	return opening, false, nil
}

// clock reads "HH:MM" as minutes after midnight.
func clock(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil || len(s) != 5 {
		return 0, fmt.Errorf("%w: %q isn't HH:MM", ErrInvalidWindow, s)
	}
	return t.Hour()*60 + t.Minute(), nil
}
