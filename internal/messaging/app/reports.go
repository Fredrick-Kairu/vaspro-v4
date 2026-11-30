package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// ErrReportRefused is a delivery report with a wrong path token, or from
// an address outside the engine's source ranges (AUTH-4013). Nothing is
// stored.
var ErrReportRefused = errors.New("app: delivery report refused")

// ReportConfig configures delivery-report intake (task 7.9, OQ-28).
type ReportConfig struct {
	// Rules are the KE pack's: the reasons, permanent errors, billing of
	// unknown failures, the resubmit backoff and the attempts.
	Rules domain.DLRRules
	// TokenKey signs each source's path token.
	TokenKey []byte
	// SourceCIDRs are the engine's addresses; none refuses every report.
	SourceCIDRs []netip.Prefix
}

// InboundReport is one delivery report as it reached the endpoint.
type InboundReport struct {
	// Source names the parser (kannel_v3); Token is the path token.
	Source, Token string
	// ClientIP is the caller's address as the gateway saw it.
	ClientIP string
	// Params are the query and form fields.
	Params url.Values
	// Raw is the query or body exactly as received, stored with it.
	Raw string
}

func (c ReportConfig) allowed(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range c.SourceCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// HandleDeliveryReport stores one delivery report and applies it (data
// model §11, OQ-28). The source and token are checked first and a refused
// report stores nothing. Otherwise it's always taken: a report that can't
// be read, has no correlator, carries v3's or names no message goes to
// unmatched_reports. A matched one is stored once per correlator, type
// and dlrvalue, then decided against its message under the message's row
// lock; a repeat changes nothing. A message it makes final has its hold
// captured or released after commit, or by the next settlement sweep.
func (s *Service) HandleDeliveryReport(ctx context.Context, in InboundReport) error {
	parser, ok := domain.ParserFor(in.Source)
	if !ok {
		return ErrNotFound
	}
	if !domain.ValidDLRToken(s.Reports.TokenKey, in.Source, in.Token) || !s.Reports.allowed(in.ClientIP) {
		return ErrReportRefused
	}
	r, perr := parser.Parse(in.Params)
	return s.applyReport(ctx, in, r, perr)
}

// sandboxSource names the simulator's reports (task 7.13). Only it
// reports on sandbox messages, and it never reports on live ones.
const sandboxSource = "sandbox"

// applyReport stores and applies one report, read already: the engine's
// through HandleDeliveryReport, the simulator's through
// DeliverSandboxReports. A report on a message of the other environment
// is kept unmatched, as unknown.
func (s *Service) applyReport(ctx context.Context, in InboundReport, r domain.Report, perr error) error {
	var final uuid.UUID
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if perr != nil {
			return s.unmatched(ctx, q, in, "unparseable", domain.Report{}, nil)
		}
		hash := sha256.Sum256([]byte(r.Value))
		if r.Correlator == "" {
			return s.unmatched(ctx, q, in, "missing", r, hash[:])
		}
		c, err := domain.ParseCorrelator(r.Correlator)
		switch {
		case err != nil:
			return s.unmatched(ctx, q, in, "unknown", r, hash[:])
		case c.Legacy():
			return s.unmatched(ctx, q, in, "legacy", r, hash[:])
		}
		m, err := q.GetMessageForReport(ctx, c.Int64())
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (m.Environment == EnvSandbox) != (in.Source == sandboxSource)) {
			return s.unmatched(ctx, q, in, "unknown", r, hash[:])
		}
		if err != nil {
			return fmt.Errorf("finding the message: %w", err)
		}
		now := s.Clock.Now()
		d := domain.DecideReport(domain.MessageState{
			Status: domain.Status(m.Status), Network: m.Network.String, HandoffAttempts: int(m.HandoffAttempts),
			SMSCAccepted: m.SmscAcceptedAt.Valid, Waiting: m.NextHandoffAt.Valid,
		}, r, s.rules(m.Environment), now)
		id, err := ids.New()
		if err != nil {
			return err
		}
		_, err = q.InsertDeliveryReport(ctx, store.InsertDeliveryReportParams{
			ID: id, TenantID: m.TenantID, MessageID: m.ID, Source: in.Source, Correlator: c.Int64(),
			ReportType: int32(r.Type), Outcome: string(domain.MapKannelDLR(r.Type, r.Value)), //nolint:gosec // the parser caps the type
			Stat: text(r.Stat), Err: text(r.Err), ReasonCode: text(d.Reason), Effect: string(d.Effect),
			ValueHash: hash[:], Raw: text(in.Raw), ReceivedAt: now,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // a repeat: stored once, applied once
		}
		if err != nil {
			return fmt.Errorf("storing the report: %w", err)
		}
		// A status the report moves the message to is an event. Sent only
		// when it wasn't already: the message is locked, so its status is
		// as read.
		moves := false
		switch d.Effect {
		case domain.EffectDelivered:
			err = q.ReportDelivered(ctx, store.ReportDeliveredParams{At: now, ID: m.ID})
			final, moves = m.ID, true
		case domain.EffectFailed:
			err = q.ReportFailed(ctx, store.ReportFailedParams{
				ReasonCode: text(d.Reason), Billable: pgtype.Bool{Bool: d.Billable, Valid: true}, At: now, ID: m.ID,
			})
			final, moves = m.ID, true
		case domain.EffectSent, domain.EffectSMSCAccepted:
			err = q.ReportSent(ctx, store.ReportSentParams{At: now, SmscAccepted: d.Effect == domain.EffectSMSCAccepted, ID: m.ID})
			st := domain.Status(m.Status)
			moves = (st == domain.StatusAccepted || st == domain.StatusQueued) && !m.NextHandoffAt.Valid
		case domain.EffectResubmitted:
			err = q.ResubmitMessage(ctx, store.ResubmitMessageParams{NextHandoffAt: d.NextHandoffAt, At: now, ID: m.ID})
		}
		if err != nil {
			return fmt.Errorf("applying the report: %w", err)
		}
		if moves {
			return messageEvents(ctx, q, []uuid.UUID{m.ID}, now)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("app: delivery report: %w", err)
	}
	if final != uuid.Nil {
		if _, err := s.settle(ctx, []uuid.UUID{final}, 1); err != nil {
			s.Logger.ErrorContext(ctx, "messaging: settling after a report; the sweep retries", "message_id", final, "error", err)
		}
	}
	return nil
}

func (s *Service) unmatched(ctx context.Context, q *store.Queries, in InboundReport, reason string, r domain.Report, hash []byte) error {
	id, err := ids.New()
	if err != nil {
		return err
	}
	p := store.InsertUnmatchedReportParams{
		ID: id, Source: in.Source, Reason: reason, Correlator: text(r.Correlator),
		Stat: text(r.Stat), Err: text(r.Err), ValueHash: hash, Raw: text(in.Raw),
	}
	if reason != "unparseable" {
		p.ReportType = pgtype.Int4{Int32: int32(r.Type), Valid: true} //nolint:gosec // the parser caps the type
	}
	if err := q.InsertUnmatchedReport(ctx, p); err != nil {
		return fmt.Errorf("storing an unmatched report: %w", err)
	}
	s.Logger.InfoContext(ctx, "messaging: a delivery report with no v4 message", "reason", reason, "source", in.Source)
	return nil
}

// SettleHolds captures or releases the holds of final single sends not
// settled yet, at most batch of them: the sweep behind every capture and
// release a report or the hand-off worker couldn't finish. It returns how
// many it settled.
func (s *Service) SettleHolds(ctx context.Context, batch int) (int, error) {
	return s.settle(ctx, nil, batch)
}

// settle settles the given messages' holds, or any due when ids is nil:
// a delivered or billable failed message captures its tokens as one
// event; the rest release. A ledger error leaves the message for the next
// sweep. The ledger's capture and release are safe to repeat.
func (s *Service) settle(ctx context.Context, idList []uuid.UUID, batch int) (int, error) {
	n := 0
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var rows []store.ListUnsettledMessagesRow
		var err error
		if idList == nil {
			rows, err = q.ListUnsettledMessages(ctx, int32(batch)) //nolint:gosec // a configured batch
		} else {
			var named []store.ListUnsettledMessagesByIDRow
			named, err = q.ListUnsettledMessagesByID(ctx, idList)
			for _, r := range named {
				rows = append(rows, store.ListUnsettledMessagesRow(r))
			}
		}
		if err != nil {
			return fmt.Errorf("listing holds to settle: %w", err)
		}
		now := s.Clock.Now()
		for _, r := range rows {
			tokens, events := decimal.Zero, int64(0)
			if r.Billable.Valid && r.Billable.Bool {
				if d, err := decimal.NewFromString(numericText(r.Tokens)); err == nil {
					tokens, events = d, 1
				}
			}
			ref := adapters.HoldRef{Type: adapters.HoldMessage, ID: r.ID}
			var err error
			if r.Environment == EnvLive { // a sandbox message held nothing
				err = s.Ledger.SettleHold(ctx, r.TenantID, ref, tokens, events)
			}
			if err != nil {
				s.Logger.WarnContext(ctx, "messaging: settling a hold; retried by the sweep", "message_id", r.ID, "tenant_id", r.TenantID, "error", err)
				continue
			}
			if err := q.MarkHoldSettled(ctx, store.MarkHoldSettledParams{At: now, ID: r.ID}); err != nil {
				return fmt.Errorf("marking a hold settled: %w", err)
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("app: settling holds: %w", err)
	}
	return n, nil
}

// ExpireMessages moves at most batch open messages past their deadline
// (task 7.10, OQ-29): one that reached the engine expires with DLR-7010,
// charged as the pack says; one that never left v4 fails with RTE-6002.
// Their holds are settled after commit, or by the next sweep. It returns
// how many it moved.
func (s *Service) ExpireMessages(ctx context.Context, batch int) (int, error) {
	var moved []uuid.UUID
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		now := s.Clock.Now()
		rows, err := q.ListExpiredMessages(ctx, store.ListExpiredMessagesParams{Now: now, BatchSize: int32(batch)}) //nolint:gosec // a configured batch
		if err != nil {
			return fmt.Errorf("listing expired messages: %w", err)
		}
		for _, r := range rows {
			status, reason, billable := domain.Expire(r.Sent, s.Reports.Rules.ExpiredBillable)
			n, err := q.ExpireMessage(ctx, store.ExpireMessageParams{
				Status: store.MessagingMessageStatus(status), ReasonCode: text(reason),
				Billable: pgtype.Bool{Bool: billable, Valid: true}, At: now, ID: r.ID,
			})
			if err != nil {
				return fmt.Errorf("expiring %s: %w", r.ID, err)
			}
			if n == 1 {
				moved = append(moved, r.ID)
			}
		}
		return messageEvents(ctx, q, moved, now)
	})
	if err != nil {
		return 0, fmt.Errorf("app: expiring messages: %w", err)
	}
	if len(moved) > 0 {
		if _, err := s.settle(ctx, moved, len(moved)); err != nil {
			s.Logger.ErrorContext(ctx, "messaging: settling expired messages; the sweep retries", "error", err)
		}
	}
	return len(moved), nil
}

// rules are an environment's report rules: the pack's, and for sandbox
// messages also the reasons the sandbox files give their scripted
// failures (task 7.13).
func (s *Service) rules(env string) domain.DLRRules {
	r := s.Reports.Rules
	if env != EnvSandbox {
		return r
	}
	reasons := append([]domain.ReasonRule(nil), r.Reasons...)
	for _, sb := range s.Sandboxes {
		for _, outcome := range []string{"absent_subscriber", "unknown_number", "rejected"} {
			if f, ok := sb.Failure(outcome); ok && f.Code != "" {
				reasons = append(reasons, domain.ReasonRule{Stat: f.Stat, Err: f.Err, Code: f.Code})
			}
		}
	}
	r.Reasons = reasons
	return r
}

// ScheduleSandboxReports stores the simulator's scripted reports (task
// 7.13), for sandbox messages only.
func (s *Service) ScheduleSandboxReports(ctx context.Context, reports []adapters.SandboxReport) error {
	if len(reports) == 0 {
		return nil
	}
	type row struct {
		ID         uuid.UUID `json:"id"`
		Correlator int64     `json:"correlator"`
		Type       int       `json:"report_type"`
		Value      string    `json:"dlrvalue"`
		Due        time.Time `json:"due_at"`
	}
	rows := make([]row, len(reports))
	for i, r := range reports {
		id, err := ids.New()
		if err != nil {
			return err
		}
		rows[i] = row{ID: id, Correlator: r.Correlator.Int64(), Type: r.Type, Value: r.Value, Due: r.Due}
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		n, err := store.New(tx).InsertSandboxReports(ctx, body)
		if err == nil && n != int64(len(rows)) {
			err = fmt.Errorf("app: %d of %d sandbox reports were for sandbox messages", n, len(rows))
		}
		return err
	})
}

// DeliverSandboxReports takes at most batch of the simulator's reports
// that are due through the report intake, as the engine's arrive, and
// returns how many it delivered. One that fails waits for the next pass.
func (s *Service) DeliverSandboxReports(ctx context.Context, batch int) (int, error) {
	n := 0
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		due, err := q.ClaimDueSandboxReports(ctx, store.ClaimDueSandboxReportsParams{Now: s.Clock.Now(), BatchSize: int32(batch)}) //nolint:gosec // a configured batch
		if err != nil {
			return fmt.Errorf("claiming sandbox reports: %w", err)
		}
		for _, d := range due {
			c := strconv.FormatInt(d.Correlator, 10)
			params := url.Values{"type": {strconv.Itoa(int(d.ReportType))}, "message_id": {c}, "dlrvalue": {d.Dlrvalue}}
			in := InboundReport{Source: sandboxSource, Params: params, Raw: params.Encode()}
			parser, _ := domain.ParserFor("kannel_v3") // the simulator speaks the engine's format
			r, perr := parser.Parse(params)
			if err := s.applyReport(ctx, in, r, perr); err != nil {
				s.Logger.WarnContext(ctx, "messaging: a sandbox report; retried next pass", "report_id", d.ID, "error", err)
				continue
			}
			if err := q.MarkSandboxReportDelivered(ctx, store.MarkSandboxReportDeliveredParams{ID: d.ID, At: s.Clock.Now()}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("app: delivering sandbox reports: %w", err)
	}
	return n, nil
}
