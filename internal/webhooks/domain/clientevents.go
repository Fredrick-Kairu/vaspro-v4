package domain

import "slices"

// ClientEventTypes are the events sent to clients: the schemas in
// docs/events/ marked "x-vaspro-webhook": true (OQ-23, data model §8).
// A contract test keeps this list equal to the markers.
var ClientEventTypes = []string{
	"application.status_changed", // task 10.0
	"asset.billing_started",      // task 9.0
	"asset.reactivated",
	"asset.released",
	"asset.suspended",
	"autobuy.triggered",
	"campaign.completed",
	"collection_notice.matched",
	"consent.withdrawn",
	"contact_import.finished",
	"credit_note.issued", // task 9.0
	"invoice.issued",     // task 9.0
	"invoice.overdue",
	"invoice.paid",
	"invoice.partially_paid",
	"invoice.voided",
	"kyc.check_decided",
	"membership.invited",
	"membership.joined",
	"membership.removed",
	"membership.role_changed",
	"message.accepted",
	"message.delivered",
	"message.expired",
	"message.failed",
	"message.rejected",
	"message.sent",
	"messaging_limit.crossed",
	"payer_allowlist.changed", // task 8.2c-2
	"payment_intent.failed",
	"payment_intent.succeeded",
	"reversal.paid_back",
	"reversal.posted",
	"service.deselected",
	"service.enabled",
	"service.locked",
	"service.selected",
	"tenant.created",
	"tenant.tier_changed",
	"tenant.type_changed",
	"tokens.purchased",
	"usage.posted",
	"ussd_code.status_changed", // task 11.0
	"wallet.credited",
	"wallet.empty",       // task 11.7
	"wallet.low_balance", // task 11.7
	"webhook_endpoint.disabled",
}

// IsClientEventType reports whether t is sent to clients.
func IsClientEventType(t string) bool { return slices.Contains(ClientEventTypes, t) }
