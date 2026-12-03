package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// ErrInvalidCampaign is a campaign or up-front check that can't be
// decided (task 7.11).
var ErrInvalidCampaign = errors.New("invalid campaign")

// ShortfallPolicy is what a campaign does when the balance or a limit
// can't cover every recipient (data model §11, OQ-30).
type ShortfallPolicy string

const (
	ShortfallCancel      ShortfallPolicy = "cancel"       // nothing is sent; the campaign fails
	ShortfallSendPartial ShortfallPolicy = "send_partial" // as many as fit, in audience order
)

// AudienceType is where a campaign's recipients come from.
type AudienceType string

const (
	AudienceGroup   AudienceType = "group"   // contacts' group
	AudienceSegment AudienceType = "segment" // contacts' segment
	AudienceUpload  AudienceType = "upload"  // an uploaded file
)

// CampaignSpec is what a client chooses for a campaign.
type CampaignSpec struct {
	Name          string
	Purpose       Purpose
	Audience      AudienceType
	OutsideWindow OutsideWindow
	OnShortfall   ShortfallPolicy
	Pace          int // hand-off batches a minute
}

// CheckCampaign refuses a campaign whose choices aren't valid; maxPace is
// the configured ceiling.
func CheckCampaign(s CampaignSpec, maxPace int) error {
	switch {
	case s.Name == "" || utf8.RuneCountInString(s.Name) > 100:
		return fmt.Errorf("%w: a name of 1 to 100 characters", ErrInvalidCampaign)
	case s.Purpose != Transactional && s.Purpose != Promotional:
		return fmt.Errorf("%w: purpose %q", ErrInvalidCampaign, s.Purpose)
	case s.Audience != AudienceGroup && s.Audience != AudienceSegment && s.Audience != AudienceUpload:
		return fmt.Errorf("%w: audience %q", ErrInvalidCampaign, s.Audience)
	case s.OutsideWindow != OutsideQueue && s.OutsideWindow != OutsideReject:
		return fmt.Errorf("%w: outside_window %q", ErrInvalidCampaign, s.OutsideWindow)
	case s.OnShortfall != ShortfallCancel && s.OnShortfall != ShortfallSendPartial:
		return fmt.Errorf("%w: on_shortfall %q", ErrInvalidCampaign, s.OnShortfall)
	case s.Pace < 1 || s.Pace > maxPace:
		return fmt.Errorf("%w: a pace of 1 to %d batches a minute", ErrInvalidCampaign, maxPace)
	}
	return nil
}

// Upfront is what a campaign's up-front check knows: the audience's
// size, the tokens one recipient costs at the highest rate, the tokens
// available, and how many recipients the hard limits leave room for (-1:
// no limit applies) with the code of the one that binds.
type Upfront struct {
	Recipients  int64
	TokensEach  decimal.Decimal
	Available   decimal.Decimal
	LimitRoom   int64
	LimitCode   problem.Code
	OnShortfall ShortfallPolicy
}

// UpfrontDecision is how many recipients to expand, or why the campaign
// fails (Fail set, nothing sent).
type UpfrontDecision struct {
	Planned int64
	Fail    problem.Code
}

// DecideUpfront is the one up-front check (data model §11, OQ-30): every
// recipient must fit the balance (BAL-4002) and the hard limits (their
// LIM- code), whichever binds first; otherwise the campaign is cancelled,
// or with send_partial goes to as many as fit, failing only if none does.
func DecideUpfront(u Upfront) (UpfrontDecision, error) {
	if u.Recipients < 0 || !u.TokensEach.IsPositive() || u.LimitRoom < -1 || u.Available.IsNegative() {
		return UpfrontDecision{}, fmt.Errorf("%w: up-front check of %d recipients at %s tokens", ErrInvalidCampaign, u.Recipients, u.TokensEach)
	}
	if u.Recipients == 0 {
		return UpfrontDecision{}, nil
	}
	fit, code := u.Recipients, problem.Code("")
	if byTokens := u.Available.Div(u.TokensEach).Floor().IntPart(); byTokens < fit {
		fit, code = byTokens, problem.BAL4002
	}
	if u.LimitRoom >= 0 && u.LimitRoom < fit {
		fit, code = u.LimitRoom, u.LimitCode
	}
	switch {
	case fit == u.Recipients:
		return UpfrontDecision{Planned: fit}, nil
	case u.OnShortfall == ShortfallSendPartial && fit > 0:
		return UpfrontDecision{Planned: fit}, nil
	}
	return UpfrontDecision{Fail: code}, nil
}

// Headroom is how many more sends the hard counters allow, each send
// adding its counter's Add, given their current values; -1 when none
// binds. It returns the counter that binds first.
func Headroom(counters []Counter, current []int64) (int64, *Counter) {
	room := int64(-1)
	var by *Counter
	for i := range counters {
		c := counters[i]
		if c.Max < 0 || c.Add <= 0 {
			continue
		}
		left := max((c.Max-current[i])/c.Add, 0)
		if room < 0 || left < room {
			room, by = left, &counters[i]
		}
	}
	return room, by
}

// NextBatchAt is when a campaign's next batch may go at pace batches a
// minute.
func NextBatchAt(now time.Time, pace int) time.Time {
	return now.Add(time.Minute / time.Duration(pace))
}

// ErrNoNumberColumn is a recipient file whose header names no number
// column, or two (VAL-4022).
var ErrNoNumberColumn = errors.New("the file needs exactly one phone, msisdn, mobile, number or phone_number column")

// numberHeaders are the number column's names, as contacts' imports read
// them (data model §10), compared without case, spaces, _ or -.
var numberHeaders = map[string]bool{"phone": true, "msisdn": true, "mobile": true, "number": true, "phonenumber": true}

// NumberColumn finds a recipient file's number column in its header row
// (task 7.11): exactly one of phone, msisdn, mobile, number or
// phone_number, ignoring case, a byte-order mark, spaces, _ and -.
func NumberColumn(header []string) (int, error) {
	found := -1
	for i, h := range header {
		h = strings.ToLower(strings.TrimPrefix(h, "\ufeff"))
		h = strings.NewReplacer(" ", "", "_", "", "-", "").Replace(h)
		if !numberHeaders[h] {
			continue
		}
		if found >= 0 {
			return 0, ErrNoNumberColumn
		}
		found = i
	}
	if found < 0 {
		return 0, ErrNoNumberColumn
	}
	return found, nil
}
