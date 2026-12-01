//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const check, unique, notNull = "23514", "23505", "23502"

// TestConstraints: every CHECK and key in data model §11, both ways, as
// the owner (RLS bypassed, CHECKs not) in rolled-back transactions.
func TestConstraints(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	tenant := newID()
	now := time.Now()
	camp := campaignRow(tenant)
	mustInsert(t, ctx, db.super, "campaigns", camp)
	campaign := camp["id"].(uuid.UUID)
	msg := messageRow(tenant)
	mustInsert(t, ctx, db.super, "messages", msg)
	message := msg["id"].(uuid.UUID)
	mustInsert(t, ctx, db.super, "messages", with(messageRow(tenant), row{"campaign_id": campaign, "recipient_hash": []byte{7}}))
	other := campaignRow(tenant)
	mustInsert(t, ctx, db.super, "campaigns", other)
	lim := with(limitRow(tenant), row{"metric": "recipients"})
	mustInsert(t, ctx, db.super, "limits", lim)

	final := func(status string, extra row) row {
		return with(with(messageRow(tenant), row{"status": status, "final_at": now, "billable": false, "sent_at": now}), extra)
	}
	cases := []struct {
		name, table string
		r           row
		code        string
	}{
		// messages
		{"message: accepted", "messages", messageRow(tenant), ""},
		{"message: queued with a window", "messages", with(messageRow(tenant), row{"status": "queued", "send_after": now}), ""},
		{"message: sent", "messages", with(messageRow(tenant), row{"status": "sent", "sent_at": now}), ""},
		{"message: sent without sent_at", "messages", with(messageRow(tenant), row{"status": "sent"}), check},
		{"message: delivered", "messages", final("delivered", row{"billable": true}), ""},
		{"message: delivered without sent_at", "messages", final("delivered", row{"billable": true, "sent_at": drop}), check},
		{"message: delivered with a reason", "messages", final("delivered", row{"billable": true, "reason_code": "DLR-7001"}), check},
		{"message: failed before sending", "messages", final("failed", row{"sent_at": drop, "reason_code": "RTE-6001"}), ""},
		{"message: failed with a DLR reason", "messages", final("failed", row{"reason_code": "DLR-7001"}), ""},
		{"message: expired", "messages", final("expired", row{"reason_code": "DLR-7010"}), ""},
		{"message: expired without sent_at", "messages", final("expired", row{"sent_at": drop}), check},
		{"message: rejected", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "reason_code": "CMP-4030", "tokens": "0"}), ""},
		{"message: rejected without a reason", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "tokens": "0"}), check},
		{"message: rejected with tokens", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "reason_code": "CMP-4030"}), check},
		{"message: rejected and billable", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "reason_code": "CMP-4030", "tokens": "0", "billable": true}), check},
		{"message: final without final_at", "messages", final("failed", row{"final_at": drop}), check},
		{"message: open with final_at", "messages", with(messageRow(tenant), row{"final_at": now}), check},
		{"message: final without billable", "messages", final("failed", row{"billable": drop}), check},
		{"message: open with billable", "messages", with(messageRow(tenant), row{"billable": true}), check},
		{"message: a reason of another family", "messages", final("failed", row{"reason_code": "SYS-9000"}), check},
		{"message: a reason not a code", "messages", final("failed", row{"reason_code": "DLR-70"}), check},
		{"message: a number without +", "messages", with(messageRow(tenant), row{"recipient": "254700000001"}), check},
		{"message: a number too short", "messages", with(messageRow(tenant), row{"recipient": "+12345"}), check},
		{"message: no hash", "messages", with(messageRow(tenant), row{"recipient_hash": drop}), notNull},
		{"message: 0 segments", "messages", with(messageRow(tenant), row{"segments": 0}), check},
		{"message: 15 segments", "messages", with(messageRow(tenant), row{"segments": 15}), ""},
		{"message: 16 segments", "messages", with(messageRow(tenant), row{"segments": 16}), check},
		{"message: negative tokens", "messages", with(messageRow(tenant), row{"tokens": "-1"}), check},
		{"message: fractional tokens", "messages", with(messageRow(tenant), row{"tokens": "0.333333"}), ""},
		{"message: another encoding", "messages", with(messageRow(tenant), row{"encoding": "utf8"}), check},
		{"message: another purpose", "messages", with(messageRow(tenant), row{"purpose": "marketing"}), check},
		{"message: a client reference of 64", "messages", with(messageRow(tenant), row{"client_ref": strings.Repeat("r", 64)}), ""},
		{"message: a client reference of 65", "messages", with(messageRow(tenant), row{"client_ref": strings.Repeat("r", 65)}), check},
		{"message: redacted", "messages", with(final("delivered", row{"billable": true}), row{"recipient": nil, "text": nil, "redacted_at": now}), ""},
		{"message: redacted with its text", "messages", with(final("delivered", row{"billable": true}), row{"recipient": nil, "redacted_at": now}), check},
		{"message: number gone, not redacted", "messages", with(messageRow(tenant), row{"recipient": nil}), check},
		{"message: an invalid number, rejected, has no recipient", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "reason_code": "VAL-4020", "tokens": "0", "recipient": nil, "network": nil}), ""},
		{"message: no recipient, rejected for something else", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "reason_code": "CMP-4030", "tokens": "0", "recipient": nil}), check},
		{"message: no recipient, accepted", "messages", with(messageRow(tenant), row{"recipient": nil, "network": nil}), check},
		{"message: redacted_at with both kept", "messages", with(messageRow(tenant), row{"redacted_at": now}), check},
		{"message: a correlator twice", "messages", with(messageRow(tenant), row{"correlator": firstCorrelator + 77}), ""},
		{"message: below 10^14", "messages", with(messageRow(tenant), row{"correlator": firstCorrelator - 1}), check},
		{"message: 17 digits", "messages", with(messageRow(tenant), row{"correlator": lastCorrelator + 1}), check},
		{"message: v3's range", "messages", with(messageRow(tenant), row{"correlator": int64(5_470_000_000)}), check},
		{"message: an unknown campaign", "messages", with(messageRow(tenant), row{"campaign_id": newID()}), "23503"},
		{"message: in its campaign", "messages", with(messageRow(tenant), row{"campaign_id": campaign}), ""},
		{"message: a recipient twice in a campaign", "messages", with(messageRow(tenant), row{"campaign_id": campaign, "recipient_hash": []byte{7}}), unique},
		{"message: that recipient in another campaign", "messages", with(messageRow(tenant), row{"campaign_id": other["id"], "recipient_hash": []byte{7}}), ""},
		{"message: that recipient sent alone", "messages", with(messageRow(tenant), row{"recipient_hash": []byte{7}}), ""},
		// campaigns
		{"campaign: valid", "campaigns", campaignRow(tenant), ""},
		{"campaign: empty name", "campaigns", with(campaignRow(tenant), row{"name": ""}), check},
		{"campaign: a name of 101", "campaigns", with(campaignRow(tenant), row{"name": strings.Repeat("n", 101)}), check},
		{"campaign: another status", "campaigns", with(campaignRow(tenant), row{"status": "paused"}), check},
		{"campaign: another audience", "campaigns", with(campaignRow(tenant), row{"audience_type": "list"}), check},
		{"campaign: another purpose", "campaigns", with(campaignRow(tenant), row{"purpose": "both"}), check},
		{"campaign: outside the window, refused", "campaigns", with(campaignRow(tenant), row{"outside_window": "reject"}), ""},
		{"campaign: outside the window, dropped", "campaigns", with(campaignRow(tenant), row{"outside_window": "drop"}), check},
		// hand-off batches
		{"batch: valid", "handoff_batches", batchRow(tenant, campaign), ""},
		{"batch: 0 messages", "handoff_batches", with(batchRow(tenant, campaign), row{"messages": 0}), check},
		{"batch: 1,000 messages", "handoff_batches", with(batchRow(tenant, campaign), row{"messages": 1000}), ""},
		{"batch: 1,001 messages", "handoff_batches", with(batchRow(tenant, campaign), row{"messages": 1001}), check},
		{"batch: no tokens", "handoff_batches", with(batchRow(tenant, campaign), row{"tokens": "0"}), check},
		{"batch: another status", "handoff_batches", with(batchRow(tenant, campaign), row{"status": "sent"}), check},
		{"batch: another tenant's campaign", "handoff_batches", batchRow(newID(), campaign), "23503"},
		{"batch: failed", "handoff_batches", with(batchRow(tenant, campaign), row{"status": "failed", "handoff_attempts": 5}), ""},
		{"batch: settled", "handoff_batches", with(batchRow(tenant, campaign), row{"status": "settled", "settled_at": now}), ""},
		{"batch: settled without settled_at", "handoff_batches", with(batchRow(tenant, campaign), row{"status": "settled"}), check},
		{"batch: held with settled_at", "handoff_batches", with(batchRow(tenant, campaign), row{"settled_at": now}), check},
		// campaigns (task 7.11)
		{"campaign: scheduled", "campaigns", with(campaignRow(tenant), row{"status": "scheduled", "scheduled_at": now}), ""},
		{"campaign: expanding", "campaigns", startedCampaign(tenant), ""},
		{"campaign: expanding, never started", "campaigns", with(startedCampaign(tenant), row{"started_at": drop}), check},
		{"campaign: scheduled, started", "campaigns", with(campaignRow(tenant), row{"status": "scheduled", "started_at": now}), check},
		{"campaign: sending, expanded", "campaigns", with(startedCampaign(tenant), row{"status": "sending", "expanded_at": now}), ""},
		{"campaign: expanding, expanded", "campaigns", with(startedCampaign(tenant), row{"expanded_at": now}), check},
		{"campaign: completed", "campaigns", with(startedCampaign(tenant), row{"status": "completed", "expanded_at": now, "finished_at": now}), ""},
		{"campaign: completed, not finished", "campaigns", with(startedCampaign(tenant), row{"status": "completed", "expanded_at": now}), check},
		{"campaign: sending, finished", "campaigns", with(startedCampaign(tenant), row{"status": "sending", "finished_at": now}), check},
		{"campaign: failed before starting", "campaigns", with(campaignRow(tenant), row{"status": "failed", "finished_at": now, "reason_code": "BAL-4002"}), ""},
		{"campaign: failed after starting", "campaigns", with(startedCampaign(tenant), row{"status": "failed", "finished_at": now, "reason_code": "LIM-4501"}), ""},
		{"campaign: failed without a reason", "campaigns", with(campaignRow(tenant), row{"status": "failed", "finished_at": now}), check},
		{"campaign: cancelled while scheduled", "campaigns", with(campaignRow(tenant), row{"status": "cancelled", "finished_at": now}), ""},
		{"campaign: a reason of another family", "campaigns", with(campaignRow(tenant), row{"reason_code": "DLR-7001"}), check},
		{"campaign: on shortfall, send partial", "campaigns", with(campaignRow(tenant), row{"on_shortfall": "send_partial"}), ""},
		{"campaign: on shortfall, wait", "campaigns", with(campaignRow(tenant), row{"on_shortfall": "wait"}), check},
		{"campaign: a pace of 0", "campaigns", with(campaignRow(tenant), row{"pace": 0}), check},
		{"campaign: a pace of 6,000", "campaigns", with(campaignRow(tenant), row{"pace": 6000}), ""},
		{"campaign: a pace of 6,001", "campaigns", with(campaignRow(tenant), row{"pace": 6001}), check},
		{"campaign: 16 segments", "campaigns", with(campaignRow(tenant), row{"segments": 16}), check},
		{"campaign: no encoding", "campaigns", with(campaignRow(tenant), row{"encoding": drop}), notNull},
		{"campaign: planned below 0", "campaigns", with(startedCampaign(tenant), row{"planned": -1}), check},
		{"campaign: an engine ID below the range", "campaigns", with(campaignRow(tenant), row{"engine_id": 8999999999}), check},
		// the environment and the simulator's reports (task 7.13)
		{"message: sandbox", "messages", with(messageRow(tenant), row{"environment": "sandbox"}), ""},
		{"message: another environment", "messages", with(messageRow(tenant), row{"environment": "test"}), check},
		{"campaign: sandbox", "campaigns", with(campaignRow(tenant), row{"environment": "sandbox"}), ""},
		{"campaign: another environment", "campaigns", with(campaignRow(tenant), row{"environment": "staging"}), check},
		{"sandbox report: valid", "sandbox_reports", sandboxReportRow(tenant), ""},
		{"sandbox report: type 3", "sandbox_reports", with(sandboxReportRow(tenant), row{"report_type": 3}), check},
		{"sandbox report: a dlrvalue of 4,097", "sandbox_reports", with(sandboxReportRow(tenant), row{"dlrvalue": strings.Repeat("v", 4097)}), check},
		{"sandbox report: no due time", "sandbox_reports", with(sandboxReportRow(tenant), row{"due_at": drop}), notNull},
		// uploads (task 7.11)
		{"upload: awaiting", "uploads", uploadRow(tenant), ""},
		{"upload: scanning", "uploads", with(uploadRow(tenant), row{"status": "scanning"}), ""},
		{"upload: ready, held by a campaign", "uploads", readyUpload(tenant), ""},
		{"upload: ready, uncounted", "uploads", with(readyUpload(tenant), row{"rows_valid": drop}), check},
		{"upload: counted, not ready", "uploads", with(uploadRow(tenant), row{"rows_valid": 1, "rows_invalid": 0}), check},
		{"upload: failed", "uploads", with(uploadRow(tenant), row{"status": "failed", "finished_at": now, "reason_code": "VAL-4009"}), ""},
		{"upload: failed without a reason", "uploads", with(uploadRow(tenant), row{"status": "failed", "finished_at": now}), check},
		{"upload: a reason that isn't VAL", "uploads", with(uploadRow(tenant), row{"status": "failed", "finished_at": now, "reason_code": "CMP-4030"}), check},
		{"upload: ready, not finished", "uploads", with(readyUpload(tenant), row{"finished_at": drop}), check},
		{"upload: awaiting, finished", "uploads", with(uploadRow(tenant), row{"finished_at": now}), check},
		{"upload: expired, never deleted", "uploads", with(uploadRow(tenant), row{"status": "expired", "finished_at": now, "delete_after": drop}), check},
		{"upload: another type", "uploads", with(uploadRow(tenant), row{"content_type": "image/png"}), check},
		{"upload: financial", "uploads", with(uploadRow(tenant), row{"retention_class": "financial"}), check},
		{"upload: an empty file name", "uploads", with(uploadRow(tenant), row{"file_name": ""}), check},
		{"upload: no rows below 0", "uploads", with(readyUpload(tenant), row{"rows_invalid": -1}), check},

		// hand-offs
		{"hand-off: a message's", "handoffs", handoffRow(tenant, message), ""},
		{"hand-off: neither message nor batch", "handoffs", with(handoffRow(tenant, message), row{"message_id": drop}), check},
		{"hand-off: attempt 0", "handoffs", with(handoffRow(tenant, message), row{"attempt": 0}), check},
		{"hand-off: another outcome", "handoffs", with(handoffRow(tenant, message), row{"outcome": "sent"}), check},
		{"hand-off: an error of 500", "handoffs", with(handoffRow(tenant, message), row{"outcome": "nacked", "error": strings.Repeat("e", 500)}), ""},
		{"hand-off: an error of 501", "handoffs", with(handoffRow(tenant, message), row{"outcome": "nacked", "error": strings.Repeat("e", 501)}), check},
		// messages: the deadline (task 7.10)
		{"message: accepted with no deadline", "messages", with(messageRow(tenant), row{"expires_at": drop}), check},
		{"message: rejected with a deadline", "messages", final("rejected", row{"sent_at": drop, "reason_code": "VAL-4027", "tokens": "0"}), check},
		{"message: expired with DLR-7010", "messages", final("expired", row{"reason_code": "DLR-7010"}), ""},
		// messages: delivery reports' columns (task 7.9)
		{"message: waiting to be handed off again", "messages", with(messageRow(tenant), row{"next_handoff_at": now}), ""},
		{"message: sent, waiting to be handed off", "messages", with(messageRow(tenant), row{"status": "sent", "sent_at": now, "next_handoff_at": now}), check},
		{"message: accepted by the SMSC", "messages", with(messageRow(tenant), row{"status": "sent", "sent_at": now, "smsc_accepted_at": now}), ""},
		{"message: delivered, hold settled", "messages", final("delivered", row{"billable": true, "hold_settled_at": now}), ""},
		{"message: open, hold settled", "messages", with(messageRow(tenant), row{"hold_settled_at": now}), check},
		{"message: rejected, hold settled", "messages", final("rejected", row{"expires_at": drop, "sent_at": drop, "reason_code": "VAL-4027", "tokens": "0", "hold_settled_at": now}), check},
		// delivery reports (matched)
		{"report: matched", "delivery_reports", reportRow(tenant, message), ""},
		{"report: no message", "delivery_reports", with(reportRow(tenant, message), row{"message_id": drop}), notNull},
		{"report: another client's message", "delivery_reports", reportRow(newID(), message), "23503"},
		{"report: another outcome", "delivery_reports", with(reportRow(tenant, message), row{"outcome": "sent"}), check},
		{"report: another effect", "delivery_reports", with(reportRow(tenant, message), row{"effect": "applied"}), check},
		{"report: resubmitted", "delivery_reports", with(reportRow(tenant, message), row{"report_type": 16, "outcome": "failed", "effect": "resubmitted"}), ""},
		{"report: a reason", "delivery_reports", with(reportRow(tenant, message), row{"outcome": "failed", "effect": "failed", "reason_code": "DLR-7099"}), ""},
		{"report: a reason of another family", "delivery_reports", with(reportRow(tenant, message), row{"reason_code": "RTE-6001"}), check},
		{"report: a source in capitals", "delivery_reports", with(reportRow(tenant, message), row{"source": "Kannel"}), check},
		{"report: a stat of 33", "delivery_reports", with(reportRow(tenant, message), row{"stat": strings.Repeat("S", 33)}), check},
		{"report: a hash of 31 bytes", "delivery_reports", with(reportRow(tenant, message), row{"value_hash": make([]byte, 31)}), check},
		{"report: no hash", "delivery_reports", with(reportRow(tenant, message), row{"value_hash": drop}), notNull},
		// unmatched reports
		{"unmatched: an unknown correlator", "unmatched_reports", unmatchedRow(), ""},
		{"unmatched: legacy", "unmatched_reports", with(unmatchedRow(), row{"reason": "legacy", "correlator": "5470000001"}), ""},
		{"unmatched: missing", "unmatched_reports", with(unmatchedRow(), row{"reason": "missing", "correlator": drop}), ""},
		{"unmatched: missing, with a correlator", "unmatched_reports", with(unmatchedRow(), row{"reason": "missing"}), check},
		{"unmatched: unknown, with no correlator", "unmatched_reports", with(unmatchedRow(), row{"correlator": drop}), check},
		{"unmatched: unparseable, nothing read", "unmatched_reports", row{"id": newID(), "source": "kannel_v3", "reason": "unparseable", "raw": "x"}, ""},
		{"unmatched: legacy with no type", "unmatched_reports", with(unmatchedRow(), row{"reason": "legacy", "report_type": drop}), check},
		{"unmatched: another reason", "unmatched_reports", with(unmatchedRow(), row{"reason": "late"}), check},
		{"unmatched: a correlator of 65", "unmatched_reports", with(unmatchedRow(), row{"correlator": strings.Repeat("1", 65)}), check},
		// limits
		{"limit: the account's", "limits", limitRow(tenant), ""},
		{"limit: an account limit naming something", "limits", with(limitRow(tenant), row{"scope_ref": "x"}), check},
		{"limit: a sender ID's", "limits", with(limitRow(tenant), row{"scope": "sender_id", "scope_ref": "VASPRO"}), ""},
		{"limit: a sender ID's without one", "limits", with(limitRow(tenant), row{"scope": "sender_id"}), check},
		{"limit: per campaign", "limits", with(limitRow(tenant), row{"scope": "campaign", "scope_ref": campaign.String(), "period": "campaign"}), ""},
		{"limit: a campaign period for the account", "limits", with(limitRow(tenant), row{"period": "campaign"}), check},
		{"limit: a campaign by the day", "limits", with(limitRow(tenant), row{"scope": "campaign", "scope_ref": campaign.String()}), check},
		{"limit: another scope", "limits", with(limitRow(tenant), row{"scope": "user", "scope_ref": "x"}), check},
		{"limit: another metric", "limits", with(limitRow(tenant), row{"metric": "segments"}), check},
		{"limit: zero", "limits", with(limitRow(tenant), row{"value": "0"}), check},
		{"limit: warn at 0%", "limits", with(limitRow(tenant), row{"warn_percent": 0}), check},
		{"limit: warn at 100%", "limits", with(limitRow(tenant), row{"warn_percent": 100}), check},
		{"limit: soft, warn at 99%", "limits", with(limitRow(tenant), row{"hard": false, "warn_percent": 99}), ""},
		{"limit: the account's again", "limits", with(limitRow(tenant), row{"metric": "recipients", "value": "5"}), unique},
		// limit warnings
		{"warning: once", "limit_warnings", row{"tenant_id": tenant, "limit_id": lim["id"], "period_start": "2026-11-24"}, ""},
		{"warning: an unknown limit", "limit_warnings", row{"tenant_id": tenant, "limit_id": newID(), "period_start": "2026-11-24"}, "23503"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.super.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			wantCode(t, insert(ctx, tx, tc.table, tc.r), tc.code)
		})
	}

	t.Run("one correlator per message", func(t *testing.T) {
		tx, err := db.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		wantCode(t, insertSP(ctx, tx, "messages", with(messageRow(tenant), row{"correlator": firstCorrelator + 500})), "")
		wantCode(t, insertSP(ctx, tx, "messages", with(messageRow(tenant), row{"correlator": firstCorrelator + 500})), unique)
	})
	t.Run("a report once per correlator, type and value (OQ-28)", func(t *testing.T) {
		tx, err := db.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		r := reportRow(tenant, message)
		wantCode(t, insertSP(ctx, tx, "delivery_reports", r), "")
		wantCode(t, insertSP(ctx, tx, "delivery_reports", with(r, row{"id": newID()})), unique)
		wantCode(t, insertSP(ctx, tx, "delivery_reports", with(r, row{"id": newID(), "raw": "type=1&time=later"})), unique)
		wantCode(t, insertSP(ctx, tx, "delivery_reports", with(r, row{"id": newID(), "source": "safaricom_6d"})), unique)
		wantCode(t, insertSP(ctx, tx, "delivery_reports", with(r, row{"id": newID(), "report_type": 8, "outcome": "accepted", "effect": "smsc_accepted"})), "")
		wantCode(t, insertSP(ctx, tx, "delivery_reports", with(r, row{"id": newID(), "value_hash": hash32(2)})), "")
		u := unmatchedRow()
		wantCode(t, insertSP(ctx, tx, "unmatched_reports", u), "")
		wantCode(t, insertSP(ctx, tx, "unmatched_reports", with(u, row{"id": newID()})), unique)
		missing := with(unmatchedRow(), row{"reason": "missing", "correlator": drop})
		wantCode(t, insertSP(ctx, tx, "unmatched_reports", missing), "")
		wantCode(t, insertSP(ctx, tx, "unmatched_reports", with(missing, row{"id": newID()})), "")
	})
	t.Run("a warning once per limit and period", func(t *testing.T) {
		tx, err := db.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		w := row{"tenant_id": tenant, "limit_id": lim["id"], "period_start": "2026-11-25"}
		wantCode(t, insertSP(ctx, tx, "limit_warnings", w), "")
		wantCode(t, insertSP(ctx, tx, "limit_warnings", w), unique)
		wantCode(t, insertSP(ctx, tx, "limit_warnings", with(w, row{"level": "exceeded"})), "")
		wantCode(t, insertSP(ctx, tx, "limit_warnings", with(w, row{"level": "exceeded"})), unique)
		wantCode(t, insertSP(ctx, tx, "limit_warnings", with(w, row{"level": "passed"})), check)
	})
	t.Run("a sender ID's limit per sender", func(t *testing.T) {
		tx, err := db.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		s := with(limitRow(tenant), row{"scope": "sender_id", "scope_ref": "VASPRO"})
		wantCode(t, insertSP(ctx, tx, "limits", s), "")
		wantCode(t, insertSP(ctx, tx, "limits", with(s, row{"id": newID()})), unique)
		wantCode(t, insertSP(ctx, tx, "limits", with(s, row{"id": newID(), "scope_ref": "OTHER"})), "")
	})
}

// insertSP inserts inside a savepoint, so an expected error doesn't
// abort the rest of the transaction.
func insertSP(ctx context.Context, tx pgx.Tx, table string, r row) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := insert(ctx, sp, table, r); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}
