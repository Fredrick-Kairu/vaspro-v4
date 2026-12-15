package app

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// Metrics is what the service counts (alerts are rules on these).
type Metrics interface {
	// SessionEnded counts a recorded session by environment and reason
	// (charging_not_enabled apart from no_funds).
	SessionEnded(environment string, reason domain.Reason)
	// UnknownNetwork counts a step from a network the pack doesn't map.
	UnknownNetwork(gateway, code string)
	// LongScreen counts a screen longer than the pack's, by encoding.
	LongScreen(encoding string, units, limit int)
	// BlockedSetUnavailable counts a step that couldn't read the blocked
	// codes (task 11.6): it went on; the alert is on this.
	BlockedSetUnavailable()
	// ChargingFailed counts a session the ledger couldn't hold in time
	// (task 11.7): each is a client's outage, paged.
	ChargingFailed(network string)
}

type otelMetrics struct {
	ended, unknown, long, blocked, charging metric.Int64Counter
}

// NewOTelMetrics counts on the process's meter provider.
func NewOTelMetrics() (Metrics, error) {
	m := otel.Meter("ussd")
	var o otelMetrics
	var err error
	if o.ended, err = m.Int64Counter("ussd.sessions.ended", metric.WithDescription("USSD sessions recorded, by environment and reason")); err != nil {
		return nil, fmt.Errorf("ussd: metrics: %w", err)
	}
	if o.unknown, err = m.Int64Counter("ussd.gateway.unknown_network", metric.WithDescription("Steps from a network the pack doesn't map")); err != nil {
		return nil, fmt.Errorf("ussd: metrics: %w", err)
	}
	if o.long, err = m.Int64Counter("ussd.screens.long", metric.WithDescription("Screens longer than the pack's, by encoding")); err != nil {
		return nil, fmt.Errorf("ussd: metrics: %w", err)
	}
	if o.blocked, err = m.Int64Counter("ussd.blocked_set.unavailable", metric.WithDescription("Steps that couldn't read the blocked codes and went on")); err != nil {
		return nil, fmt.Errorf("ussd: metrics: %w", err)
	}
	if o.charging, err = m.Int64Counter("ussd.charging.failed", metric.WithDescription("Sessions the ledger couldn't hold in time, by network")); err != nil {
		return nil, fmt.Errorf("ussd: metrics: %w", err)
	}
	return o, nil
}

func (o otelMetrics) SessionEnded(env string, r domain.Reason) {
	o.ended.Add(context.Background(), 1, metric.WithAttributes(attribute.String("environment", env), attribute.String("reason", string(r))))
}

func (o otelMetrics) UnknownNetwork(gateway, code string) {
	o.unknown.Add(context.Background(), 1, metric.WithAttributes(attribute.String("gateway", gateway), attribute.String("network_code", code)))
}

func (o otelMetrics) LongScreen(enc string, _, _ int) {
	o.long.Add(context.Background(), 1, metric.WithAttributes(attribute.String("encoding", enc)))
}

func (o otelMetrics) BlockedSetUnavailable() { o.blocked.Add(context.Background(), 1) }

func (o otelMetrics) ChargingFailed(network string) {
	o.charging.Add(context.Background(), 1, metric.WithAttributes(attribute.String("network", network)))
}
