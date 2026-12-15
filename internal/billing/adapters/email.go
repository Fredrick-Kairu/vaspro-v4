package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/mail"
)

// Reminder is one dunning email (task 9.8): what's owed on an invoice,
// when it was due, and a fresh Pay now link.
type Reminder struct {
	To          string
	BillingName string
	Number      string
	Step        string // reminder_before, due, reminder_after or final_notice
	Owed        string // e.g. "1160.00 KES"
	DueOn       string // the due date in the client's zone, YYYY-MM-DD
	PayURL      string // never logged: it carries the link's token
}

// Delivery is a document's email (task 9.10b): the invoice, credit note
// or payment request as a PDF, and for an invoice that's owed, a fresh
// Pay now link.
type Delivery struct {
	To          string
	BillingName string
	Kind        string // invoice, credit_note or topup_request
	Number      string
	Total       string // e.g. "1160.00 KES"
	DueOn       string // an invoice's due date, YYYY-MM-DD
	PayURL      string // never logged; empty when nothing is owed
	PDF         []byte
}

// Mailer sends billing's emails: dunning's reminders (9.8) and each
// document's delivery (9.10b).
type Mailer interface {
	SendReminder(ctx context.Context, r Reminder) error
	SendDocument(ctx context.Context, d Delivery) error
	// SendWalletAlert sends one wallet alert to all its recipients (task
	// 11.7).
	SendWalletAlert(ctx context.Context, a WalletAlert) error
}

// WalletAlert is a service wallet's low-balance or empty email (task
// 11.7): to the billing address and the account's admins.
type WalletAlert struct {
	To              []string
	BillingName     string
	Kind            string // low_balance or empty
	ServiceCode     string
	Currency        string
	TokensAvailable string
	Level           string // low_balance only
	TopUpURL        string
}

// WalletAlertMessage is the alert's email as sent: headers, then plain
// text. No header value carries a line break.
func WalletAlertMessage(from string, a WalletAlert) (string, error) {
	var subject, first string
	switch a.Kind {
	case "low_balance":
		subject = fmt.Sprintf("Your VASPRO %s tokens are running low", a.ServiceCode)
		first = fmt.Sprintf("Your %s wallet has %s tokens left, below its level of %s: at your recent use that's only a few days' worth.", a.ServiceCode, a.TokensAvailable, a.Level)
	case "empty":
		subject = fmt.Sprintf("Your VASPRO %s tokens have run out", a.ServiceCode)
		first = fmt.Sprintf("Your %s wallet has %s tokens left, too few for what it was asked to do: requests that need tokens are being refused.", a.ServiceCode, a.TokensAvailable)
	default:
		return "", fmt.Errorf("adapters: no wallet alert %q", a.Kind)
	}
	if len(a.To) == 0 {
		return "", fmt.Errorf("adapters: a wallet alert with no recipient")
	}
	for _, v := range append([]string{from, a.ServiceCode, a.TopUpURL}, a.To...) {
		if strings.ContainsAny(v, "\r\n") || v == "" {
			return "", fmt.Errorf("adapters: a wallet alert's header value is empty or has a line break")
		}
	}
	name := strings.NewReplacer("\r", " ", "\n", " ").Replace(a.BillingName)
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n", from, strings.Join(a.To, ", "), subject)
	fmt.Fprintf(&b, "Hello %s,\r\n\r\n%s\r\n\r\nTop up and buy tokens: %s\r\n\r\nAn auto-buy rule tops the wallet up from your main wallet when it runs low; you can set one on the same page.\r\n", name, first, a.TopUpURL)
	return b.String(), nil
}

// SendWalletAlert sends one wallet alert.
func (m *SMTPMailer) SendWalletAlert(ctx context.Context, a WalletAlert) error {
	msg, err := WalletAlertMessage(m.from, a)
	if err != nil {
		return err
	}
	if err := m.sender.Send(ctx, m.from, a.To, []byte(msg)); err != nil {
		return fmt.Errorf("adapters: sending a wallet alert: %w", err)
	}
	return nil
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

// reminderSubjects are each step's subject line.
var reminderSubjects = map[string]string{
	"reminder_before": "Invoice %s is due on %s",
	"due":             "Invoice %s is due today",
	"reminder_after":  "Invoice %s is overdue",
	"final_notice":    "Final notice: invoice %s is overdue",
}

// ReminderMessage is the email as sent: headers, then plain text. A
// header value never carries a line break (no header injection).
func ReminderMessage(from string, r Reminder) (string, error) {
	subject, ok := reminderSubjects[r.Step]
	if !ok {
		return "", fmt.Errorf("adapters: no reminder for step %q", r.Step)
	}
	for _, v := range []string{from, r.To, r.Number, r.DueOn} {
		if strings.ContainsAny(v, "\r\n") || v == "" {
			return "", fmt.Errorf("adapters: a reminder's header value is empty or has a line break")
		}
	}
	if strings.Count(subject, "%s") == 2 {
		subject = fmt.Sprintf(subject, r.Number, r.DueOn)
	} else {
		subject = fmt.Sprintf(subject, r.Number)
	}
	name := strings.NewReplacer("\r", " ", "\n", " ").Replace(r.BillingName)
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n", from, r.To, subject)
	fmt.Fprintf(&b, "Hello %s,\r\n\r\n", name)
	switch r.Step {
	case "reminder_before":
		fmt.Fprintf(&b, "Invoice %s for %s is due on %s.\r\n", r.Number, r.Owed, r.DueOn)
	case "due":
		fmt.Fprintf(&b, "Invoice %s for %s is due today.\r\n", r.Number, r.Owed)
	case "reminder_after":
		fmt.Fprintf(&b, "Invoice %s was due on %s; %s is still owed.\r\n", r.Number, r.DueOn, r.Owed)
	case "final_notice":
		fmt.Fprintf(&b, "Invoice %s was due on %s; %s is still owed. Unless it is paid, the codes and sender IDs it bills may be suspended.\r\n",
			r.Number, r.DueOn, r.Owed)
	}
	fmt.Fprintf(&b, "\r\nPay now: %s\r\n\r\nIf you've paid already, thank you, and please ignore this email.\r\n", r.PayURL)
	return b.String(), nil
}

// SendReminder sends one reminder.
func (m *SMTPMailer) SendReminder(ctx context.Context, r Reminder) error {
	msg, err := ReminderMessage(m.from, r)
	if err != nil {
		return err
	}
	if err := m.sender.Send(ctx, m.from, []string{r.To}, []byte(msg)); err != nil {
		return fmt.Errorf("adapters: sending a reminder: %w", err)
	}
	return nil
}

// deliverySubjects are each kind's subject line.
var deliverySubjects = map[string]string{ //nolint:gosec // G101: email subject lines, not credentials
	"invoice":       "Your VASPRO invoice %s",
	"credit_note":   "Your VASPRO credit note %s",
	"topup_request": "Your VASPRO top-up request %s",
}

// DeliveryMessage is a document's email as sent: a plain-text part and
// the PDF attached (base64, wrapped at 76). No header value carries a
// line break.
func DeliveryMessage(from string, d Delivery) (string, error) {
	subject, ok := deliverySubjects[d.Kind]
	if !ok {
		return "", fmt.Errorf("adapters: no email for a %q", d.Kind)
	}
	for _, v := range []string{from, d.To, d.Number} {
		if strings.ContainsAny(v, "\r\n") || v == "" {
			return "", fmt.Errorf("adapters: a delivery's header value is empty or has a line break")
		}
	}
	if len(d.PDF) == 0 {
		return "", fmt.Errorf("adapters: a delivery with no PDF")
	}
	name := strings.NewReplacer("\r", " ", "\n", " ").Replace(d.BillingName)
	boundary := "vaspro-" + fmt.Sprintf("%x", sha256.Sum256(d.PDF))[:24]
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\n", from, d.To, fmt.Sprintf(subject, d.Number))
	fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n--%s\r\n", boundary, boundary)
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	fmt.Fprintf(&b, "Hello %s,\r\n\r\n", name)
	switch d.Kind {
	case "invoice":
		fmt.Fprintf(&b, "Invoice %s for %s is attached", d.Number, d.Total)
		if d.DueOn != "" {
			fmt.Fprintf(&b, ", due on %s", d.DueOn)
		}
		b.WriteString(".\r\n")
	case "credit_note":
		fmt.Fprintf(&b, "Credit note %s for %s is attached.\r\n", d.Number, d.Total)
	case "topup_request":
		fmt.Fprintf(&b, "Your recurring top-up request %s for %s is attached.\r\n", d.Number, d.Total)
	}
	if d.PayURL != "" {
		fmt.Fprintf(&b, "\r\nPay now: %s\r\n", d.PayURL)
	}
	fmt.Fprintf(&b, "\r\n--%s\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n", boundary)
	fmt.Fprintf(&b, "Content-Disposition: attachment; filename=%q\r\n\r\n", d.Number+".pdf")
	enc := base64.StdEncoding.EncodeToString(d.PDF)
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n--" + boundary + "--\r\n")
	return b.String(), nil
}

// SendDocument sends one document's email.
func (m *SMTPMailer) SendDocument(ctx context.Context, d Delivery) error {
	msg, err := DeliveryMessage(m.from, d)
	if err != nil {
		return err
	}
	if err := m.sender.Send(ctx, m.from, []string{d.To}, []byte(msg)); err != nil {
		return fmt.Errorf("adapters: sending a document: %w", err)
	}
	return nil
}
