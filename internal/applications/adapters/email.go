package adapters

import (
	"context"
	"fmt"
	"strings"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/mail"
)

// StatusEmail is the email a client gets when one network of its
// application reaches a state it needs to know about (task 10.6, OQ-55).
type StatusEmail struct {
	// Environment is the application's: only live is emailed (a sandbox
	// application never reaches an inbox).
	Environment string
	To          string
	Name        string // the recipient's name, if known
	Reference   string // APP-000042
	Kind        string // sender_id, shortcode or ussd_code
	Network     string
	Label       string // the sender ID or chosen code, once known
	FromState   string
	ToState     string
	Reason      string
	Link        string // the application on the dashboard
}

// Mailer sends applications' emails.
type Mailer interface {
	SendStatus(ctx context.Context, e StatusEmail) error
}

// SMTPMailer sends through platform/mail, as identity's sender does:
// Mailpit locally, or TLS with a login to a real relay.
type SMTPMailer struct {
	sender *mail.Sender
	from   string
}

// NewSMTPMailer sends through sender, From: from.
func NewSMTPMailer(sender *mail.Sender, from string) *SMTPMailer {
	return &SMTPMailer{sender: sender, from: from}
}

// statusLines are each emailed state's subject (after "your <kind>
// [<label>] on <network>") and first line of text.
var statusLines = map[string]struct{ subject, text string }{
	"client_choosing":           {"choose your %s on %s", "The operator's options are ready. Choose one on the dashboard."},
	"approved_awaiting_payment": {"your %s on %s is approved", "The operator approved it. It goes live once its invoice is paid, which we've sent separately."},
	"active":                    {"your %s on %s is live", "It's live: you can use it now."},
	"rejected":                  {"your %s on %s was rejected", "The application was refused for this network."},
	"lapsed":                    {"your %s on %s wasn't paid for in time", "Its invoice wasn't paid within the payment window, so it was released and the invoice cleared with a credit note. Apply again to start over."},
	"suspended":                 {"your %s on %s is suspended", "It's suspended and can't be used until it's reactivated."},
	"expired":                   {"your %s on %s has expired", "It wasn't renewed and has expired."},
}

var kindNames = map[string]string{"sender_id": "sender ID", "shortcode": "shortcode", "ussd_code": "USSD code"}

// StatusMessage is the email as sent: headers, then plain text. No header
// value carries a line break (no header injection).
func StatusMessage(from string, e StatusEmail) (string, error) {
	if err := environment.Check(environment.Live, environment.Environment(e.Environment)); err != nil {
		return "", fmt.Errorf("adapters: a status email: %w", err)
	}
	line, ok := statusLines[e.ToState]
	if !ok {
		return "", fmt.Errorf("adapters: no email for state %q", e.ToState)
	}
	kind, ok := kindNames[e.Kind]
	if !ok {
		return "", fmt.Errorf("adapters: no email for kind %q", e.Kind)
	}
	if e.To == "" || e.Link == "" {
		return "", fmt.Errorf("adapters: a status email needs its recipient and link")
	}
	for _, v := range []string{from, e.To, e.Reference, e.Network, e.Label, e.Link} {
		if strings.ContainsAny(v, "\r\n") {
			return "", fmt.Errorf("adapters: a status email's header value has a line break")
		}
	}
	what := kind
	if e.Label != "" {
		what += " " + e.Label
	}
	subject := fmt.Sprintf(line.subject, what, e.Network)
	text := line.text
	if e.ToState == "active" && e.FromState == "suspended" {
		subject, text = subject+" again", "It's been reactivated: you can use it again."
	}
	if e.Reference != "" {
		subject = e.Reference + ": " + subject
	}
	flat := strings.NewReplacer("\r", " ", "\n", " ")
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n", from, e.To, subject)
	if name := flat.Replace(e.Name); name != "" {
		fmt.Fprintf(&b, "Hello %s,\r\n\r\n", name)
	} else {
		b.WriteString("Hello,\r\n\r\n")
	}
	fmt.Fprintf(&b, "Your application %s for a %s on %s: %s\r\n", e.Reference, what, e.Network, text)
	if e.Reason != "" {
		fmt.Fprintf(&b, "\r\nReason: %s\r\n", flat.Replace(e.Reason))
	}
	fmt.Fprintf(&b, "\r\nSee it on the dashboard: %s\r\n", e.Link)
	return b.String(), nil
}

// SendStatus sends one status email.
func (m *SMTPMailer) SendStatus(ctx context.Context, e StatusEmail) error {
	msg, err := StatusMessage(m.from, e)
	if err != nil {
		return err
	}
	if err := m.sender.Send(ctx, m.from, []string{e.To}, []byte(msg)); err != nil {
		return fmt.Errorf("adapters: sending a status email: %w", err)
	}
	return nil
}
