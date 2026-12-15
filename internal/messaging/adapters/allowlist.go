package adapters

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrNotAllowlisted is a hand-off to a number off the allowlist: refused
// before the broker, as an ErrInvalidHandOff, so the message fails
// RTE-6002 and its hold is released.
var ErrNotAllowlisted = fmt.Errorf("sms engine: recipient not on the allowlist: %w", ErrInvalidHandOff)

// Allowlisted is the engine for the dev environment, which hands off to
// the production SMS engine (CLAUDE.md, decided 15 Dec 2026): only a
// number on its list reaches the engine. A batch with any other number
// is refused whole.
type Allowlisted struct {
	next    SMSEngine
	allowed map[string]bool
}

var _ SMSEngine = (*Allowlisted)(nil)

// NewAllowlisted wraps next; numbers are E.164 digits, as ParseAllowlist
// gives them. An empty list is refused: it would refuse every message.
func NewAllowlisted(next SMSEngine, numbers []string) (*Allowlisted, error) {
	if len(numbers) == 0 {
		return nil, errors.New("sms engine: the allowlist is empty")
	}
	a := &Allowlisted{next: next, allowed: make(map[string]bool, len(numbers))}
	for _, n := range numbers {
		a.allowed[n] = true
	}
	return a, nil
}

// ParseAllowlist reads MESSAGING_ENGINE_ALLOWLIST: E.164 numbers, with
// or without the +, separated by commas or whitespace. Blank is none.
func ParseAllowlist(s string) ([]string, error) {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		n := strings.TrimPrefix(f, "+")
		if !e164Digits(n) {
			return nil, fmt.Errorf("sms engine: allowlist entry %d isn't an E.164 number (country code first, 8 to 15 digits)", len(out)+1)
		}
		out = append(out, n)
	}
	return out, nil
}

func e164Digits(n string) bool {
	if len(n) < 8 || len(n) > 15 || n[0] == '0' {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (a *Allowlisted) listed(recipient string) bool {
	return a.allowed[strings.TrimPrefix(recipient, "+")]
}

// HandOffQuick implements SMSEngine.
func (a *Allowlisted) HandOffQuick(ctx context.Context, h QuickHandOff) (QueueName, error) {
	if !a.listed(h.Recipient) {
		return "", fmt.Errorf("%w: %s", ErrNotAllowlisted, h.Correlator)
	}
	return a.next.HandOffQuick(ctx, h)
}

// HandOffBatch implements SMSEngine: every item is checked before any
// goes out.
func (a *Allowlisted) HandOffBatch(ctx context.Context, campaignID int64, items []BatchItem) (int, error) {
	for _, it := range items {
		if !a.listed(it.Recipient) {
			return 0, fmt.Errorf("%w: %s, in campaign %d's batch", ErrNotAllowlisted, it.Correlator, campaignID)
		}
	}
	return a.next.HandOffBatch(ctx, campaignID, items)
}
