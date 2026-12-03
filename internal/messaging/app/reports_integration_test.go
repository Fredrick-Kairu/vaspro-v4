//go:build integration

package app_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

var kannelToken = domain.DLRToken(reportKey, "kannel_v3")

// report delivers a kannel_v3 report from the engine's address.
func (h harness) report(t *testing.T, query string) {
	t.Helper()
	params, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.HandleDeliveryReport(context.Background(), app.InboundReport{
		Source: "kannel_v3", Token: kannelToken, ClientIP: engineIP, Params: params, Raw: query,
	}); err != nil {
		t.Fatalf("report %q: %v", query, err)
	}
}

func dlr(corr string, typ int, value string) string {
	return fmt.Sprintf("type=%d&message_id=%s&MSISDN=254700000001&dlrvalue=%s", typ, corr, url.QueryEscape(value))
}

// sentMessage is a message handed off once.
func (h harness) sentMessage(t *testing.T, number string) (uuid.UUID, string) {
	t.Helper()
	id, c := h.send(t, number)
	r, err := h.svc.HandOff(context.Background(), messagingdeps.NewEngine(), handOffCfg)
	if err != nil || r.Sent < 1 {
		t.Fatalf("hand-off: %+v, %v", r, err)
	}
	return id, c
}

type reportState struct {
	status, reason        string
	billable              *bool
	smscAccepted, settled bool
	waitUntil             time.Time
	attempts              int
}

func (h harness) reportState(t *testing.T, id uuid.UUID) reportState {
	t.Helper()
	var s reportState
	var wait *time.Time
	if err := h.super.QueryRow(context.Background(), `SELECT status::text, coalesce(reason_code, ''), billable,
		smsc_accepted_at IS NOT NULL, hold_settled_at IS NOT NULL, next_handoff_at, handoff_attempts FROM messages WHERE id = $1`, id).
		Scan(&s.status, &s.reason, &s.billable, &s.smscAccepted, &s.settled, &wait, &s.attempts); err != nil {
		t.Fatal(err)
	}
	if wait != nil {
		s.waitUntil = wait.UTC()
	}
	return s
}

func (h harness) effects(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	if err := h.super.QueryRow(context.Background(), `SELECT coalesce(string_agg(effect, ',' ORDER BY received_at, id), '')
		FROM delivery_reports WHERE message_id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func yes(b *bool) bool { return b != nil && *b }

// TestReports_CorrelatorRoundTrip (ROADMAP 7.9): a report carrying a
// correlator finds that message every time.
func TestReports_CorrelatorRoundTrip(t *testing.T) {
	h := newHarness(t)
	type sent struct {
		id   uuid.UUID
		corr string
	}
	var all []sent
	for i := 0; i < 30; i++ {
		id, c := h.send(t, fmt.Sprintf("07000000%02d", 10+i))
		all = append(all, sent{id, c})
	}
	if _, err := h.svc.HandOff(context.Background(), messagingdeps.NewEngine(), handOffCfg); err != nil {
		t.Fatal(err)
	}
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	for i, m := range all {
		typ := 1
		if i%2 == 1 {
			typ = 2
		}
		h.report(t, dlr(m.corr, typ, "id:X stat:DELIVRD err:000"))
	}
	for i, m := range all {
		var corr string
		if err := h.super.QueryRow(context.Background(), `SELECT correlator::text FROM delivery_reports WHERE message_id = $1`, m.id).Scan(&corr); err != nil || corr != m.corr {
			t.Fatalf("message %d's report: correlator %q, %v", i, corr, err)
		}
		want := map[bool]string{true: "delivered", false: "failed"}[i%2 == 0]
		if s := h.reportState(t, m.id); s.status != want {
			t.Fatalf("message %d is %s, want %s", i, s.status, want)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM delivery_reports`); n != 30 {
		t.Fatalf("%d reports", n)
	}
}

// TestReports_Outcomes: each kind of report against its message (data
// model §11, OQ-28).
func TestReports_Outcomes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("delivered: charged once, its hold captured", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000001")
		h.report(t, dlr(c, 1, "id:A stat:DELIVRD err:000 text:Your order"))
		s := h.reportState(t, id)
		if s.status != "delivered" || !yes(s.billable) || !s.settled {
			t.Fatalf("%+v", s)
		}
		got, ok := h.ledger.SettledAs(holdOf(id))
		if !ok || !got.Tokens.Equal(decimal.NewFromInt(1)) || got.Events != 1 {
			t.Fatalf("captured %+v %v", got, ok)
		}
		var stat, errCode, raw string
		if err := h.super.QueryRow(ctx, `SELECT stat, err, raw FROM delivery_reports WHERE message_id = $1`, id).Scan(&stat, &errCode, &raw); err != nil || stat != "DELIVRD" || errCode != "000" || !strings.Contains(raw, "type=1") {
			t.Fatalf("stored %q %q %q %v", stat, errCode, raw, err)
		}
	})
	t.Run("the same report again changes nothing", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000002")
		h.report(t, dlr(c, 1, "id:B stat:DELIVRD err:000"))
		h.report(t, dlr(c, 1, "id:B stat:DELIVRD err:000"))
		h.report(t, dlr(c, 1, "id:B stat:DELIVRD err:000")+"&time=1763882999")
		if n := h.count(t, `SELECT count(*) FROM delivery_reports WHERE message_id = $1`, id); n != 1 {
			t.Fatalf("%d reports stored", n)
		}
		if n := h.ledger.SettleCalls(holdOf(id)); n != 1 {
			t.Fatalf("captured %d times", n)
		}
	})
	t.Run("a final status is sticky", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000003")
		h.report(t, dlr(c, 1, "id:C stat:DELIVRD err:000"))
		h.report(t, dlr(c, 2, "id:C stat:UNDELIV err:001"))
		h.report(t, dlr(c, 16, "NACK/REJECTED"))
		if s := h.reportState(t, id); s.status != "delivered" || s.reason != "" || !s.waitUntil.IsZero() {
			t.Fatalf("%+v", s)
		}
		if e := h.effects(t, id); e != "delivered,none,none" {
			t.Fatalf("effects %q", e)
		}
		if n := h.ledger.SettleCalls(holdOf(id)); n != 1 {
			t.Fatalf("settled %d times", n)
		}
	})
	t.Run("failed with no known reason, never accepted: DLR-7099, released", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000004")
		h.report(t, dlr(c, 2, "id:D stat:UNDELIV err:001"))
		s := h.reportState(t, id)
		if s.status != "failed" || s.reason != "DLR-7099" || yes(s.billable) || !s.settled || !h.ledger.Released(holdOf(id)) {
			t.Fatalf("%+v", s)
		}
	})
	t.Run("accepted by the SMSC then failed: DLR-7099 charged (bill_unknown_failure)", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000005")
		h.report(t, dlr(c, 8, "ACK/"))
		if s := h.reportState(t, id); s.status != "sent" || !s.smscAccepted {
			t.Fatalf("after type 8: %+v", s)
		}
		h.report(t, dlr(c, 2, "id:E stat:UNDELIV err:001"))
		s := h.reportState(t, id)
		if s.status != "failed" || s.reason != "DLR-7099" || !yes(s.billable) {
			t.Fatalf("%+v", s)
		}
		if got, ok := h.ledger.SettledAs(holdOf(id)); !ok || !got.Tokens.Equal(decimal.NewFromInt(1)) {
			t.Fatalf("captured %+v %v", got, ok)
		}
		if e := h.effects(t, id); e != "smsc_accepted,failed" {
			t.Fatalf("effects %q", e)
		}
	})
	t.Run("buffered after sent: recorded only", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000006")
		h.report(t, dlr(c, 4, ""))
		if s := h.reportState(t, id); s.status != "sent" || s.settled {
			t.Fatalf("%+v", s)
		}
		if e := h.effects(t, id); e != "none" {
			t.Fatalf("effects %q", e)
		}
	})
	t.Run("a report before the hand-off is recorded is still applied", func(t *testing.T) {
		id, c := h.send(t, "0700000007")
		h.report(t, dlr(c, 1, "id:F stat:DELIVRD err:000"))
		var sentAt bool
		if err := h.super.QueryRow(ctx, `SELECT sent_at IS NOT NULL FROM messages WHERE id = $1`, id).Scan(&sentAt); err != nil || !sentAt {
			t.Fatalf("sent_at set: %v %v", sentAt, err)
		}
		if s := h.reportState(t, id); s.status != "delivered" || !s.settled {
			t.Fatalf("%+v", s)
		}
		e := messagingdeps.NewEngine()
		if _, err := h.svc.HandOff(ctx, e, handOffCfg); err != nil || e.Attempts(c) != 0 {
			t.Fatalf("handed off after its final report: %d, %v", e.Attempts(c), err)
		}
	})
	t.Run("v3's bugs aren't repeated: types 2, 4 and 8 never deliver", func(t *testing.T) {
		for i, typ := range []int{2, 4, 8} {
			id, c := h.sentMessage(t, fmt.Sprintf("07000000%d", 40+i))
			h.report(t, dlr(c, typ, "id:G stat:DELIVRD err:000"))
			if s := h.reportState(t, id); s.status == "delivered" {
				t.Fatalf("type %d delivered", typ)
			}
		}
	})
	t.Run("no number or text in the logs", func(t *testing.T) {
		if l := h.logs.String(); strings.Contains(l, "700000001") || strings.Contains(l, "Your order") {
			t.Fatal("a number or text reached the logs")
		}
	})
}

// TestReports_Refused: a submission the SMSC refused (type 16) is handed
// off again with the same correlator after the pack's backoff; once the
// attempts are spent it fails, never charged (OQ-28).
func TestReports_Refused(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	e := messagingdeps.NewEngine()
	id, c := h.send(t, "0700000050")
	if _, err := h.svc.HandOff(ctx, e, handOffCfg); err != nil {
		t.Fatal(err)
	}
	h.report(t, dlr(c, 8, "ACK/")) // accepted once: still never charged at the end
	backoff := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 45 * time.Minute}
	for attempt := 1; attempt <= 4; attempt++ {
		h.report(t, dlr(c, 16, fmt.Sprintf("NACK/REJECTED %d", attempt)))
		s := h.reportState(t, id)
		want := h.clk.Now().Add(backoff[attempt-1]).UTC()
		if s.status != "accepted" || !s.waitUntil.Equal(want) || s.attempts != attempt {
			t.Fatalf("after refusal %d: %+v, want waiting until %s", attempt, s, want)
		}
		h.clk.Advance(backoff[attempt-1] - time.Second)
		if r, _ := h.svc.HandOff(ctx, e, handOffCfg); r.Claimed != 0 {
			t.Fatalf("refusal %d: handed off a second early", attempt)
		}
		h.clk.Advance(time.Second)
		if r, err := h.svc.HandOff(ctx, e, handOffCfg); err != nil || r.Sent != 1 {
			t.Fatalf("refusal %d: %+v, %v", attempt, r, err)
		}
		if e.Attempts(c) != attempt+1 {
			t.Fatalf("handed off %d times, want %d", e.Attempts(c), attempt+1)
		}
	}
	for _, h := range e.Sent() {
		if h.Correlator.String() != c {
			t.Fatalf("a hand-off with another correlator: %s", h.Correlator)
		}
	}
	h.report(t, dlr(c, 16, "NACK/REJECTED 5"))
	s := h.reportState(t, id)
	if s.status != "failed" || s.reason != "DLR-7099" || yes(s.billable) || !s.waitUntil.IsZero() || !h.ledger.Released(holdOf(id)) {
		t.Fatalf("after the last attempt: %+v", s)
	}
	if e := h.effects(t, id); e != "smsc_accepted,resubmitted,resubmitted,resubmitted,resubmitted,failed" {
		t.Fatalf("effects %q", e)
	}

	t.Run("a refusal while waiting changes nothing", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000051")
		h.report(t, dlr(c, 16, "NACK/REJECTED a"))
		first := h.reportState(t, id)
		h.report(t, dlr(c, 16, "NACK/REJECTED b"))
		h.report(t, dlr(c, 8, "ACK/"))
		if s := h.reportState(t, id); s.status != "accepted" || !s.waitUntil.Equal(first.waitUntil) || s.attempts != 1 {
			t.Fatalf("%+v", s)
		}
	})
	t.Run("delivered while waiting: delivered, never handed off again", func(t *testing.T) {
		id, c := h.sentMessage(t, "0700000052")
		h.report(t, dlr(c, 16, "NACK/REJECTED"))
		h.report(t, dlr(c, 1, "id:H stat:DELIVRD err:000"))
		if s := h.reportState(t, id); s.status != "delivered" || !s.waitUntil.IsZero() {
			t.Fatalf("%+v", s)
		}
		h.clk.Advance(time.Hour)
		e := messagingdeps.NewEngine()
		if _, err := h.svc.HandOff(ctx, e, handOffCfg); err != nil || e.Attempts(c) != 0 {
			t.Fatalf("handed off again: %d, %v", e.Attempts(c), err)
		}
	})
}

// TestReports_PermanentError: an err the pack lists as permanent fails the
// message at the first refusal.
func TestReports_PermanentError(t *testing.T) {
	h := newHarness(t, func(d *app.Deps) {
		d.Reports.Rules.Permanent = []domain.PermanentRule{{Network: "SAFARICOM", Err: "0B"}}
		d.Reports.Rules.Reasons = []domain.ReasonRule{{Err: "0B", Code: "DLR-7001"}}
	})
	id, c := h.sentMessage(t, "0700000060")
	h.report(t, dlr(c, 16, "id:J stat:REJECTD err:0B"))
	if s := h.reportState(t, id); s.status != "failed" || s.reason != "DLR-7001" || yes(s.billable) || s.attempts != 1 {
		t.Fatalf("%+v", s)
	}
}

// TestReports_Unmatched: reports with no v4 message are kept apart, the
// engine always answered (OQ-28).
func TestReports_Unmatched(t *testing.T) {
	h := newHarness(t)
	for _, q := range []string{
		"type=1&dlrvalue=stat%3ADELIVRD",                     // missing
		dlr("5000000013", 1, "stat:DELIVRD"),                 // v3's
		dlr("5000000013", 1, "stat:DELIVRD"),                 // again
		dlr("PRTAL%231234567890", 2, "stat:UNDELIV"),         // v3's batch
		dlr("100000000999999", 1, "stat:DELIVRD"),            // v4's range, no message
		dlr("not-a-correlator", 1, "stat:DELIVRD"),           // nonsense
		"message_id=100000000000000&dlrvalue=stat%3ADELIVRD", // no type
	} {
		h.report(t, q)
	}
	rows, err := h.super.Query(context.Background(), `SELECT reason, coalesce(correlator, '') FROM unmatched_reports ORDER BY received_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var r, c string
		if err := rows.Scan(&r, &c); err != nil {
			t.Fatal(err)
		}
		got = append(got, r+":"+c)
	}
	want := "missing:,legacy:5000000013,legacy:PRTAL#1234567890,unknown:100000000999999,unknown:not-a-correlator,unparseable:"
	if strings.Join(got, ",") != want {
		t.Fatalf("unmatched\n got %s\nwant %s", strings.Join(got, ","), want)
	}
	if n := h.count(t, `SELECT count(*) FROM delivery_reports`); n != 0 {
		t.Fatalf("%d matched", n)
	}
}

// TestReports_WhoMaySend: the path token and the engine's source ranges;
// a refused report stores nothing.
func TestReports_WhoMaySend(t *testing.T) {
	h := newHarness(t)
	id, c := h.sentMessage(t, "0700000070")
	params, _ := url.ParseQuery(dlr(c, 1, "stat:DELIVRD"))
	for name, in := range map[string]app.InboundReport{
		"a wrong token":            {Source: "kannel_v3", Token: strings.Repeat("0", 64), ClientIP: engineIP},
		"another source's token":   {Source: "kannel_v3", Token: domain.DLRToken(reportKey, "other"), ClientIP: engineIP},
		"another key's token":      {Source: "kannel_v3", Token: domain.DLRToken([]byte("fedcba9876543210fedcba9876543210"), "kannel_v3"), ClientIP: engineIP},
		"an address outside range": {Source: "kannel_v3", Token: kannelToken, ClientIP: "198.51.100.7"},
		"no address":               {Source: "kannel_v3", Token: kannelToken},
	} {
		in.Params = params
		if err := h.svc.HandleDeliveryReport(context.Background(), in); !errors.Is(err, app.ErrReportRefused) {
			t.Errorf("%s: %v, want ErrReportRefused", name, err)
		}
	}
	err := h.svc.HandleDeliveryReport(context.Background(), app.InboundReport{Source: "safaricom_6d", Token: domain.DLRToken(reportKey, "safaricom_6d"), ClientIP: engineIP, Params: params})
	if !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown source: %v, want ErrNotFound", err)
	}
	if n := h.count(t, `SELECT (SELECT count(*) FROM delivery_reports) + (SELECT count(*) FROM unmatched_reports)`); n != 0 {
		t.Fatalf("%d stored", n)
	}
	if s := h.reportState(t, id); s.status != "sent" {
		t.Fatalf("%+v", s)
	}

	t.Run("no source ranges configured refuses everything", func(t *testing.T) {
		closed := newHarness(t, func(d *app.Deps) { d.Reports.SourceCIDRs = nil })
		err := closed.svc.HandleDeliveryReport(context.Background(), app.InboundReport{Source: "kannel_v3", Token: kannelToken, ClientIP: engineIP, Params: params})
		if !errors.Is(err, app.ErrReportRefused) {
			t.Fatalf("%v", err)
		}
	})
}

// TestSettleHolds_RetriesALedgerFailure: a capture the ledger missed is
// retried by the sweep, once.
func TestSettleHolds_RetriesALedgerFailure(t *testing.T) {
	h := newHarness(t)
	id, c := h.sentMessage(t, "0700000080")
	h.ledger.FailSettles()
	h.report(t, dlr(c, 1, "stat:DELIVRD"))
	if s := h.reportState(t, id); s.status != "delivered" || s.settled {
		t.Fatalf("while the ledger is down: %+v", s)
	}
	if n, err := h.svc.SettleHolds(context.Background(), 100); err != nil || n != 0 {
		t.Fatalf("a sweep while down: %d, %v", n, err)
	}
	h.ledger.Recover()
	if n, err := h.svc.SettleHolds(context.Background(), 100); err != nil || n != 1 {
		t.Fatalf("a sweep once back: %d, %v", n, err)
	}
	if n, err := h.svc.SettleHolds(context.Background(), 100); err != nil || n != 0 {
		t.Fatalf("a second sweep: %d, %v", n, err)
	}
	got, ok := h.ledger.SettledAs(holdOf(id))
	if !ok || !got.Tokens.Equal(decimal.NewFromInt(1)) || got.Events != 1 || !h.reportState(t, id).settled {
		t.Fatalf("captured %+v %v", got, ok)
	}
	if _, held := h.ledger.Holds()[adapters.HoldRef{Type: adapters.HoldMessage, ID: id}]; held {
		t.Fatal("still held")
	}
}
