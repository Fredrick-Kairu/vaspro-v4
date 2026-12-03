package domain

import (
	"errors"
	"fmt"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// ErrNoRoute is a number whose operator has no routing configured, or
// only a placeholder (routing.ErrRouteNotConfigured, RTE-6001).
var ErrNoRoute = errors.New("no route for this number's operator")

// Plan is what a message is sent with, decided before anything is held
// (task 7.7, data model §11).
type Plan struct {
	Recipient Recipient
	// Route is the operator's routing fields, which the hand-off carries
	// (ADR 0014); the queue is chosen at hand-off from the correlator.
	Route    routing.Route
	SenderID string // as the pack writes it
	Encoding Encoding
	Segments int
}

// PlanSMS checks a message in order (the number, its operator's route,
// the sender, the text) and returns the first refusal, so a client fixes
// one thing at a time and nothing is held for a message that can't go.
func PlanSMS(number, sender, text string, senders []string, routes routing.Table) (Plan, error) {
	recipient, err := ParseRecipient(number)
	if err != nil {
		return Plan{}, err
	}
	route, err := routes.For(recipient.Network)
	if err != nil {
		return Plan{}, fmt.Errorf("%w: %w", ErrNoRoute, err)
	}
	senderID, err := SenderID(sender, senders)
	if err != nil {
		return Plan{}, err
	}
	enc, segments, err := Segments(text)
	if err != nil {
		return Plan{}, err
	}
	return Plan{Recipient: recipient, Route: route, SenderID: senderID, Encoding: enc, Segments: segments}, nil
}
