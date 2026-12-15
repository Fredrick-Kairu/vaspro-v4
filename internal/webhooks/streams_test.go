package webhooks

import (
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/domain"
)

// matches reports whether a NATS filter matches a subject ("*" one token,
// ">" the rest).
func matches(filter, subject string) bool {
	f, s := strings.Split(filter, "."), strings.Split(subject, ".")
	for i, tok := range f {
		if tok == ">" {
			return len(s) > i
		}
		if i >= len(s) || (tok != "*" && tok != s[i]) {
			return false
		}
	}
	return len(f) == len(s)
}

func covered(filters []string, subject string) bool {
	if len(filters) == 0 {
		return true // the whole stream
	}
	for _, f := range filters {
		if matches(f, subject) {
			return true
		}
	}
	return false
}

func streamFilters(list []streamFilter, stream string) ([]string, bool) {
	for _, s := range list {
		if s.stream == stream {
			return s.filters, true
		}
	}
	return nil, false
}

// TestStreams_CoverEveryEventButDeadLetters: the fan-out reads every
// client event billing, applications and ussd publish, the sink every
// event they publish, and neither their dead letters (task 10.6, OQ-55). An
// event type added to either service needs its family here.
func TestStreams_CoverEveryEventButDeadLetters(t *testing.T) {
	published := map[string][]string{ // stream → the event types its service publishes
		"BILLING_EVENTS": {"invoice.issued", "invoice.paid", "invoice.partially_paid", "invoice.overdue", "invoice.voided",
			"credit_note.issued", "asset.billing_started", "asset.released", "asset.suspended", "asset.reactivated",
			"asset.due_for_suspension", "billing.run_completed", "card_charge.requested"},
		"APPLICATIONS_EVENTS": {"application.status_changed", "application.sla_crossed", "application.renewal_due", "billable_asset.activated", "billable_asset.released"},
		// USSD (task 11.1): session events reach ClickHouse through the sink.
		"USSD_EVENTS": {"ussd_session.ended", "ussd_code.status_changed", "billable_asset.activated", "billable_asset.released"},
	}
	prefix := map[string]string{"BILLING_EVENTS": "billing.", "APPLICATIONS_EVENTS": "applications.", "USSD_EVENTS": "ussd."}
	deadLetters := map[string][]string{
		"BILLING_EVENTS":      {"billing.dead_letter.tenants", "billing.dead_letter.assets", "billing.dead_letter.usage", "billing.dead_letter.payments", "billing.dead_letter.wallet_alerts"},
		"APPLICATIONS_EVENTS": {"applications.dead_letter.billing"},
		"USSD_EVENTS":         {"ussd.dead_letter.billing", "ussd.dead_letter.applications"},
	}
	client := map[string]bool{}
	for _, c := range domain.ClientEventTypes {
		client[c] = true
	}
	for stream, types := range published {
		fanout, ok := streamFilters(fanoutStreams, stream)
		if !ok {
			t.Errorf("the fan-out doesn't read %s", stream)
		}
		sink, ok := streamFilters(sinkStreams, stream)
		if !ok {
			t.Errorf("the sink doesn't read %s", stream)
		}
		for _, typ := range types {
			subject := prefix[stream] + typ
			if !covered(sink, subject) {
				t.Errorf("the sink misses %s", subject)
			}
			if client[typ] && !covered(fanout, subject) {
				t.Errorf("the fan-out misses the client event %s", subject)
			}
		}
		for _, dl := range deadLetters[stream] {
			if covered(sink, dl) || covered(fanout, dl) {
				t.Errorf("%s is read", dl)
			}
		}
	}
}
