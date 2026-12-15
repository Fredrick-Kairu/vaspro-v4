package domain

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
)

// MaxURLLength is the longest endpoint URL (the schema's CHECK).
const MaxURLLength = egress.MaxURLLength

// AllEvents subscribes an endpoint to every event sent to clients.
const AllEvents = "*"

// VerificationEventType is the challenge's type; it appears only in
// webhook bodies, never on the bus.
const VerificationEventType = "webhook.verification"

// ChallengeTimeout is how long an endpoint has to answer the challenge.
const ChallengeTimeout = 10 * time.Second

// SecretOverlap is how long a rotated-out secret still signs.
const SecretOverlap = 24 * time.Hour

var (
	// ErrURLNotAllowed: not a URL VASPRO will call (VAL-4019).
	ErrURLNotAllowed = errors.New("webhooks: URL not allowed")
	// ErrInvalidSubscriptions: no event types, or one not sent to
	// clients.
	ErrInvalidSubscriptions = errors.New("webhooks: invalid subscriptions")
)

// CheckURL checks an endpoint URL before it's stored (platform/egress):
// https (http only when allowInsecure, for development), a host, no user
// information or fragment, at most MaxURLLength characters, and, for a
// literal address, a public one. A name is checked again at every
// connection, after DNS (adapters.Sender).
func CheckURL(raw string, allowInsecure bool) error {
	var ue *egress.URLError
	if err := egress.CheckURL(raw, allowInsecure); errors.As(err, &ue) {
		return fmt.Errorf("%w: %s", ErrURLNotAllowed, ue.Reason)
	} else if err != nil {
		return fmt.Errorf("%w: %v", ErrURLNotAllowed, err)
	}
	return nil
}

// CheckSubscriptions checks the event types an endpoint subscribes to,
// returning them sorted and deduplicated. AllEvents stands for every
// client event, so it subsumes the rest.
func CheckSubscriptions(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("%w: subscribe to at least one event type, or %q", ErrInvalidSubscriptions, AllEvents)
	}
	out := make([]string, 0, len(in))
	for _, t := range in {
		if t != AllEvents && !IsClientEventType(t) {
			return nil, fmt.Errorf("%w: %q isn't an event sent to clients", ErrInvalidSubscriptions, t)
		}
		out = append(out, t)
	}
	if slices.Contains(out, AllEvents) {
		return []string{AllEvents}, nil
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// NewChallenge is a random value an endpoint must echo, from r
// (crypto/rand when nil).
func NewChallenge(r io.Reader) (string, error) {
	if r == nil {
		r = rand.Reader
	}
	b := make([]byte, 32)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", fmt.Errorf("webhooks: generating a challenge: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// envelope is the body every webhook carries (data model §8): the bus
// event without its trace ID.
type envelope struct {
	ID         uuid.UUID `json:"id"`
	Type       string    `json:"type"`
	Version    int       `json:"version"`
	TenantID   uuid.UUID `json:"tenant_id"`
	OccurredAt time.Time `json:"occurred_at"`
	Data       any       `json:"data"`
}

// VerificationBody is the signed webhook.verification request's body.
func VerificationBody(id, tenant uuid.UUID, at time.Time, challenge string) ([]byte, error) {
	b, err := json.Marshal(envelope{
		ID: id, Type: VerificationEventType, Version: 1, TenantID: tenant, OccurredAt: at.UTC(),
		Data: map[string]string{"challenge": challenge},
	})
	if err != nil {
		return nil, fmt.Errorf("webhooks: encoding the challenge: %w", err)
	}
	return b, nil
}

// ChallengeEchoed reports whether an endpoint's answer is a JSON object
// whose "challenge" (that exact key) is the value sent.
func ChallengeEchoed(body []byte, challenge string) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || dec.More() {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	raw, ok := obj["challenge"]
	if !ok {
		return false
	}
	var got string
	if err := json.Unmarshal(raw, &got); err != nil {
		return false
	}
	return got == challenge
}

// TestEventType is a test event's type; it appears only in webhook
// bodies, never on the bus.
const TestEventType = "webhook.test"

// TestEventBody is a webhook.test request's body: the usual envelope,
// naming the endpoint it was sent to.
func TestEventBody(id, tenant, endpoint uuid.UUID, at time.Time) ([]byte, error) {
	b, err := json.Marshal(envelope{
		ID: id, Type: TestEventType, Version: 1, TenantID: tenant, OccurredAt: at.UTC(),
		Data: map[string]string{
			"endpoint_id": endpoint.String(),
			"message":     "A test event from VASPRO. Answer 2xx; it carries no change.",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("webhooks: encoding the test event: %w", err)
	}
	return b, nil
}
