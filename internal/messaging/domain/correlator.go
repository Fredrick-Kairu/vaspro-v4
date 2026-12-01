// Package domain holds messaging's rules. It is pure Go and does no I/O.
package domain

import "errors"

// ErrInvalidCorrelator is a correlator that isn't v4's, v3's or v3's
// portal-batch form.
var ErrInvalidCorrelator = errors.New("invalid correlator")

// Correlator is the number every hand-off to the SMS engine carries, so
// each delivery report finds its message (ADR 0014). v4's come from
// messaging.sms_correlator_seq, from 10^14 to 16 digits; on the wire it is
// always a decimal string.
//
// Delivery reports for messages v3 sent can also arrive while both run:
// v3's outbox_id (at most 10^13) and, from v3's direct Safaricom path, one
// "PRTAL#<campaign_id>" for a whole batch. Those parse as Legacy.
type Correlator struct {
	n      int64
	legacy bool
	portal bool
}

const (
	// FirstCorrelator is the sequence's start, above v3's range.
	FirstCorrelator = int64(100_000_000_000_000)
	// LastCorrelator is the largest of 16 digits, the length 6D is known
	// to accept.
	LastCorrelator = int64(9_999_999_999_999_999)
	// legacyMax is the top of the range read as v3's outbox_id.
	legacyMax = int64(10_000_000_000_000)

	portalPrefix = "PRTAL#"
)

// NewCorrelator wraps a value from the sequence. Only v4's range is
// accepted: v4 never sends a v3 correlator.
func NewCorrelator(n int64) (Correlator, error) {
	if n < FirstCorrelator || n > LastCorrelator {
		return Correlator{}, ErrInvalidCorrelator
	}
	return Correlator{n: n}, nil
}

// ParseCorrelator reads a correlator from a delivery report or a sample.
// Only canonical decimal digits are accepted: no sign, spaces, leading
// zeros or non-ASCII digits, so String gives back exactly what was read.
func ParseCorrelator(s string) (Correlator, error) {
	if len(s) > len(portalPrefix) && s[:len(portalPrefix)] == portalPrefix {
		n, ok := parseDigits(s[len(portalPrefix):])
		if !ok {
			return Correlator{}, ErrInvalidCorrelator
		}
		return Correlator{n: n, legacy: true, portal: true}, nil
	}
	n, ok := parseDigits(s)
	switch {
	case !ok:
		return Correlator{}, ErrInvalidCorrelator
	case n <= legacyMax:
		return Correlator{n: n, legacy: true}, nil
	default:
		return NewCorrelator(n)
	}
}

// parseDigits reads a positive int64 written as ASCII digits with no
// leading zero.
func parseDigits(s string) (int64, bool) {
	if s == "" || s[0] == '0' || len(s) > 19 {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		d := s[i]
		if d < '0' || d > '9' {
			return 0, false
		}
		if n > (1<<63-1-int64(d-'0'))/10 {
			return 0, false
		}
		n = n*10 + int64(d-'0')
	}
	return n, true
}

// Int64 is the number: the stored correlator, v3's outbox_id, or the
// portal batch's campaign ID.
func (c Correlator) Int64() int64 { return c.n }

// Legacy reports a correlator v3 sent, not v4.
func (c Correlator) Legacy() bool { return c.legacy }

// PortalBatch reports v3's "PRTAL#<campaign_id>" form, which names a
// campaign rather than one message.
func (c Correlator) PortalBatch() bool { return c.portal }

// String is the correlator as sent on the wire: decimal digits, or
// "PRTAL#" and digits for a v3 portal batch.
func (c Correlator) String() string {
	digits := formatDigits(c.n)
	if c.portal {
		return portalPrefix + digits
	}
	return digits
}

func formatDigits(n int64) string {
	if n <= 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
