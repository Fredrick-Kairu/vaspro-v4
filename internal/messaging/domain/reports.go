package domain

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// ErrUnreadableReport is a delivery report its source's parser can't
// read. It's stored as unmatched, and the engine still gets a 2xx
// (OQ-28).
var ErrUnreadableReport = errors.New("unreadable delivery report")

// MaxReportValue is the longest dlrvalue read; anything longer isn't a
// report.
const MaxReportValue = 4096

// maxCorrelator is the longest correlator kept as received.
const maxCorrelator = 64

// Report is one delivery report as its source sent it (task 7.9).
type Report struct {
	// Correlator as received: v4's, v3's or PRTAL#…; empty when missing.
	Correlator string
	// Type is Kannel's %d: 1 delivered, 2 failed, 4 buffered, 8 accepted
	// by the SMSC, 16 refused by the SMSC.
	Type int
	// Value is the dlrvalue (%A), kept whole: repeats are told apart by
	// it.
	Value string
	// Stat and Err are read from Value, as reported; empty when absent
	// or not a plain token.
	Stat, Err string
}

// ReportParser reads one source's reports (OQ-28: a parser per source,
// kannel_v3 now; Safaricom 6D's joins when its format is known).
type ReportParser interface {
	Parse(params url.Values) (Report, error)
}

var parsers = map[string]ReportParser{"kannel_v3": kannelV3{}}

// ParserFor is the parser for a source named in the DLR path.
func ParserFor(source string) (ReportParser, bool) {
	p, ok := parsers[source]
	return p, ok
}

// kannelV3 reads v3's /v3/callback/create query (findings §5.1): type,
// message_id (the correlator), dlrvalue; the rest is kept only in the
// raw body.
type kannelV3 struct{}

func (kannelV3) Parse(params url.Values) (Report, error) {
	one := func(key string) (string, error) {
		switch vs := params[key]; len(vs) {
		case 0:
			return "", nil
		case 1:
			return vs[0], nil
		}
		return "", fmt.Errorf("%w: %s given twice", ErrUnreadableReport, key)
	}
	typ, err := one("type")
	if err != nil {
		return Report{}, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(typ))
	if err != nil || n < 0 || n > 1<<16 {
		return Report{}, fmt.Errorf("%w: type %q", ErrUnreadableReport, typ)
	}
	corr, err := one("message_id")
	if err != nil {
		return Report{}, err
	}
	corr = strings.TrimSpace(corr)
	if len(corr) > maxCorrelator {
		return Report{}, fmt.Errorf("%w: a correlator of %d characters", ErrUnreadableReport, len(corr))
	}
	value, err := one("dlrvalue")
	if err != nil {
		return Report{}, err
	}
	if len(value) > MaxReportValue {
		return Report{}, fmt.Errorf("%w: a dlrvalue of %d bytes", ErrUnreadableReport, len(value))
	}
	stat, errCode := readDLRValue(value)
	return Report{Correlator: corr, Type: n, Value: value, Stat: stat, Err: errCode}, nil
}

var plainToken = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// readDLRValue finds stat: and err: by key in the SMSC's "id:… sub:…
// stat:… err:… text:…" text, ignoring the key's case and whatever comes
// after text: (the message's own words). v3 took the eighth word instead
// (findings §5.3, bug 4).
func readDLRValue(v string) (stat, err string) {
	fields := strings.Fields(v)
	for _, f := range fields {
		k, val, ok := strings.Cut(f, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(k) {
		case "text":
			return stat, err
		case "stat":
			if stat == "" && plainToken.MatchString(val) {
				stat = val
			}
		case "err":
			if err == "" && plainToken.MatchString(val) {
				err = val
			}
		}
	}
	return stat, err
}

// ReasonRule is one stat/err → DLR- reason, for one operator (v3's
// network name) or every one.
type ReasonRule struct{ Network, Stat, Err, Code string }

// PermanentRule is an err code, for one operator or every one, whose
// refused submissions aren't handed off again.
type PermanentRule struct{ Network, Err string }

// DLRRules are a country's delivery-report rules, from its pack.
type DLRRules struct {
	Reasons   []ReasonRule
	Permanent []PermanentRule
	// BillUnknownFailure charges a DLR-7099 failure the SMSC had accepted.
	BillUnknownFailure bool
	// Backoff is the wait before each retry of a refused submission, the
	// last repeated.
	Backoff []time.Duration
	// MaxAttempts is the pack's handoff_attempts.
	MaxAttempts int
	// ExpiredBillable charges a message that expires (task 7.10).
	ExpiredBillable bool
}

// UnknownReason is a failure no rule explains (DLR-7099).
const UnknownReason = string(problem.DLR7099)

// ReasonFor is a failure's DLR- reason: the matching rule naming the most
// of network, stat and err, preferring one naming err on a tie; with none,
// DLR-7099. Stat and err match ignoring case.
func (r DLRRules) ReasonFor(network, stat, err string) string {
	best, bestScore := UnknownReason, -1
	for _, rule := range r.Reasons {
		score := 0
		if rule.Network != "" {
			if rule.Network != network {
				continue
			}
			score += 10
		}
		if rule.Stat != "" {
			if !strings.EqualFold(rule.Stat, stat) {
				continue
			}
			score += 10
		}
		if rule.Err != "" {
			if !strings.EqualFold(rule.Err, err) {
				continue
			}
			score += 11
		}
		if score > bestScore {
			best, bestScore = rule.Code, score
		}
	}
	return best
}

func (r DLRRules) permanent(network, err string) bool {
	if err == "" {
		return false
	}
	for _, p := range r.Permanent {
		if strings.EqualFold(p.Err, err) && (p.Network == "" || p.Network == network) {
			return true
		}
	}
	return false
}

func (r DLRRules) backoff(attempts int) time.Duration {
	if len(r.Backoff) == 0 {
		return 0
	}
	i := min(max(attempts-1, 0), len(r.Backoff)-1)
	return r.Backoff[i]
}

// Effect is what a report does to its message, as recorded.
type Effect string

const (
	EffectDelivered    Effect = "delivered"     // final: delivered
	EffectFailed       Effect = "failed"        // final: failed with a reason
	EffectSent         Effect = "sent"          // reached the engine before the confirm was recorded
	EffectSMSCAccepted Effect = "smsc_accepted" // the SMSC took it (Kannel type 8)
	EffectResubmitted  Effect = "resubmitted"   // refused by the SMSC; handed off again later
	EffectNone         Effect = "none"          // recorded only
)

// MessageState is what a report is decided against.
type MessageState struct {
	Status          Status
	Network         string
	HandoffAttempts int
	// SMSCAccepted: an earlier report said the SMSC took it.
	SMSCAccepted bool
	// Waiting: accepted again after a refusal, until its next hand-off.
	Waiting bool
}

// Decision is what a report does.
type Decision struct {
	Effect   Effect
	Reason   string // for EffectFailed
	Billable bool   // for EffectDelivered and EffectFailed
	// NextHandoffAt is when a resubmitted message is handed off again.
	NextHandoffAt time.Time
}

// DecideReport is what one report does to its message (data model §11,
// OQ-28). A final status never changes. Delivered is charged. A failure
// takes the pack's reason; a reason the catalogue calls billable is
// charged, and DLR-7099 is when the pack bills unknown failures and the
// SMSC had accepted the message. A refusal (type 16) of a sent message is
// handed off again after the pack's backoff, unless its err is permanent
// or the attempts are spent, when it fails and is never charged. Buffered
// and SMSC-accepted reports only say it reached the engine.
func DecideReport(m MessageState, r Report, rules DLRRules, now time.Time) Decision {
	if m.Status.Final() {
		return Decision{Effect: EffectNone}
	}
	open := (m.Status == StatusAccepted || m.Status == StatusQueued) && !m.Waiting
	switch r.Type {
	case 1:
		return Decision{Effect: EffectDelivered, Billable: true}
	case 2:
		reason := rules.ReasonFor(m.Network, r.Stat, r.Err)
		billable, _ := problem.Code(reason).Billable()
		if reason == UnknownReason {
			billable = rules.BillUnknownFailure && m.SMSCAccepted
		}
		return Decision{Effect: EffectFailed, Reason: reason, Billable: billable}
	case 4:
		if open {
			return Decision{Effect: EffectSent}
		}
		return Decision{Effect: EffectNone}
	case 8:
		return Decision{Effect: EffectSMSCAccepted}
	case 16:
		if m.Status != StatusSent {
			return Decision{Effect: EffectNone}
		}
		if rules.permanent(m.Network, r.Err) || m.HandoffAttempts >= rules.MaxAttempts {
			return Decision{Effect: EffectFailed, Reason: rules.ReasonFor(m.Network, r.Stat, r.Err)}
		}
		return Decision{Effect: EffectResubmitted, NextHandoffAt: now.Add(rules.backoff(m.HandoffAttempts))}
	}
	return Decision{Effect: EffectNone}
}

// DLRToken is a source's path token: the hex HMAC-SHA256 of its name
// under the DLR key (data model §11). The engine's dlr_url carries it.
func DLRToken(key []byte, source string) string {
	return hex.EncodeToString(crypto.HMACSign(key, []byte("dlr:"+source)))
}

// ValidDLRToken checks a path token in constant time.
func ValidDLRToken(key []byte, source, token string) bool {
	if len(token) != 64 || strings.ToLower(token) != token {
		return false
	}
	sig, err := hex.DecodeString(token)
	return err == nil && crypto.HMACVerify(key, []byte("dlr:"+source), sig)
}
