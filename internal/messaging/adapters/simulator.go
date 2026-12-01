package adapters

import (
	"context"
	"fmt"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

// QueueSandbox is what the simulator reports as a sandbox message's queue.
const QueueSandbox QueueName = "SANDBOX"

// SandboxReport is one delivery report the simulator scripts for a
// sandbox message: Kannel's type and dlrvalue, due when its operator
// would answer.
type SandboxReport struct {
	Correlator domain.Correlator
	Type       int
	Value      string
	Due        time.Time
}

// Simulator stands in for the SMS engine for sandbox credentials (task
// 7.13, OQ-32): a hand-off schedules the reserved number's scripted
// reports, which come back through the same report intake as the
// engine's. It refuses a live message, as the engine refuses a sandbox
// one, so neither can reach the other.
type Simulator struct {
	sandbox  *packs.Sandbox
	clock    clock.Clock
	schedule func(ctx context.Context, reports []SandboxReport) error
}

var _ SMSEngine = (*Simulator)(nil)

// NewSimulator scripts reports from a country's sandbox file and hands
// them to schedule.
func NewSimulator(s *packs.Sandbox, clk clock.Clock, schedule func(ctx context.Context, reports []SandboxReport) error) *Simulator {
	return &Simulator{sandbox: s, clock: clk, schedule: schedule}
}

// HandOffQuick implements SMSEngine.
func (s *Simulator) HandOffQuick(ctx context.Context, h QuickHandOff) (QueueName, error) {
	if !h.Sandbox {
		return "", fmt.Errorf("%w: %s is a live message", ErrWrongEnvironment, h.Correlator)
	}
	reports, err := s.script(h.Correlator, h.Recipient)
	if err != nil {
		return "", err
	}
	if err := s.schedule(ctx, reports); err != nil {
		return "", fmt.Errorf("sandbox: scheduling %s's reports: %w", h.Correlator, err)
	}
	return QueueSandbox, nil
}

// HandOffBatch implements SMSEngine: every item is checked first, then all
// their reports are scheduled together.
func (s *Simulator) HandOffBatch(ctx context.Context, _ int64, items []BatchItem) (int, error) {
	var reports []SandboxReport
	for _, it := range items {
		if !it.Sandbox {
			return 0, fmt.Errorf("%w: %s is a live message", ErrWrongEnvironment, it.Correlator)
		}
		rs, err := s.script(it.Correlator, it.Recipient)
		if err != nil {
			return 0, err
		}
		reports = append(reports, rs...)
	}
	if err := s.schedule(ctx, reports); err != nil {
		return 0, fmt.Errorf("sandbox: scheduling a batch's reports: %w", err)
	}
	return len(items), nil
}

// script is a reserved number's reports: delivered, the SMSC's acceptance
// then the delivery (after its delay, else 2 seconds); absent subscriber
// and unknown number, acceptance then a failure with the pack's stat and
// err; rejected, the SMSC's refusal (handed off again on the pack's
// backoff, so it fails once the attempts are spent); no report, nothing.
func (s *Simulator) script(c domain.Correlator, recipient string) ([]SandboxReport, error) {
	n, ok := s.sandbox.Lookup(recipient)
	if !ok {
		return nil, fmt.Errorf("%w: %s isn't a reserved test number", ErrInvalidHandOff, c)
	}
	now := s.clock.Now()
	at := func(d time.Duration) time.Time { return now.Add(d) }
	// id: is the SMSC's own ID for this submission, so a message handed off
	// again gets reports of its own, as from a real SMSC (reports are
	// deduplicated on their dlrvalue).
	smsc := fmt.Sprintf("%x", now.UnixNano())
	value := func(dlvrd, stat, err string) string {
		return fmt.Sprintf("id:%s sub:001 dlvrd:%s stat:%s err:%s", smsc, dlvrd, stat, err)
	}
	accepted := SandboxReport{Correlator: c, Type: 8, Value: "ACK/", Due: at(time.Second)}
	switch n.Outcome {
	case "delivered":
		delay := 2 * time.Second
		if n.DelaySeconds > 0 {
			delay = time.Duration(n.DelaySeconds) * time.Second
		}
		return []SandboxReport{accepted, {Correlator: c, Type: 1, Value: value("001", "DELIVRD", "000"), Due: at(delay)}}, nil
	case "absent_subscriber", "unknown_number":
		f, _ := s.sandbox.Failure(n.Outcome)
		return []SandboxReport{accepted, {Correlator: c, Type: 2, Value: value("000", f.Stat, f.Err), Due: at(2 * time.Second)}}, nil
	case "rejected":
		f, _ := s.sandbox.Failure(n.Outcome)
		return []SandboxReport{{Correlator: c, Type: 16, Value: value("000", f.Stat, f.Err), Due: at(time.Second)}}, nil
	}
	return nil, nil // no_report: it expires at its validity
}
