package adapters_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/mail"
)

func status(to string) adapters.StatusEmail {
	return adapters.StatusEmail{
		Environment: "live", To: "ops@example.com", Name: "Ada", Reference: "APP-000042", Kind: "shortcode", Network: "SAFARICOM",
		Label: "20001", ToState: to, Reason: "", Link: "https://dashboard.example.com/applications/app_x",
	}
}

// TestStatusMessage: each emailed state's subject and text, with the
// reference, network, code and the dashboard link (task 10.6).
func TestStatusMessage(t *testing.T) {
	for state, subject := range map[string]string{
		"client_choosing":           "APP-000042: choose your shortcode on SAFARICOM",
		"approved_awaiting_payment": "APP-000042: your shortcode 20001 on SAFARICOM is approved",
		"active":                    "APP-000042: your shortcode 20001 on SAFARICOM is live",
		"rejected":                  "APP-000042: your shortcode on SAFARICOM was rejected",
		"lapsed":                    "APP-000042: your shortcode 20001 on SAFARICOM wasn't paid for in time",
		"suspended":                 "APP-000042: your shortcode 20001 on SAFARICOM is suspended",
		"expired":                   "APP-000042: your shortcode 20001 on SAFARICOM has expired",
	} {
		t.Run(state, func(t *testing.T) {
			e := status(state)
			if state == "client_choosing" || state == "rejected" {
				e.Label = ""
			}
			e.Reason = "The operator refused the name."
			msg, err := adapters.StatusMessage("VASPRO <no-reply@vaspro.example>", e)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"From: VASPRO <no-reply@vaspro.example>\r\n", "To: ops@example.com\r\n", "Subject: " + subject + "\r\n",
				"Content-Type: text/plain; charset=utf-8\r\n\r\n", "Hello Ada,", "Reason: The operator refused the name.",
				"https://dashboard.example.com/applications/app_x",
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("no %q in\n%s", want, msg)
				}
			}
		})
	}
	t.Run("reactivated reads as live again", func(t *testing.T) {
		e := status("active")
		e.FromState = "suspended"
		msg, err := adapters.StatusMessage("no-reply@vaspro.example", e)
		if err != nil || !strings.Contains(msg, "Subject: APP-000042: your shortcode 20001 on SAFARICOM is live again\r\n") {
			t.Fatalf("%v\n%s", err, msg)
		}
	})
	t.Run("a sender ID and no name", func(t *testing.T) {
		e := status("active")
		e.Kind, e.Label, e.Name = "sender_id", "ACME", ""
		msg, err := adapters.StatusMessage("no-reply@vaspro.example", e)
		if err != nil || !strings.Contains(msg, "Subject: APP-000042: your sender ID ACME on SAFARICOM is live\r\n") || !strings.Contains(msg, "Hello,\r\n") {
			t.Fatalf("%v\n%s", err, msg)
		}
	})
	t.Run("a name with a line break stays out of the headers", func(t *testing.T) {
		e := status("active")
		e.Name = "Ada\r\nBcc: someone@example.com"
		msg, err := adapters.StatusMessage("no-reply@vaspro.example", e)
		if err != nil || strings.Contains(msg, "\r\nBcc:") {
			t.Fatalf("%v\n%s", err, msg)
		}
	})
	for name, e := range map[string]adapters.StatusEmail{
		"no recipient": func() adapters.StatusEmail { e := status("active"); e.To = ""; return e }(),
		"a recipient with a break": func() adapters.StatusEmail {
			e := status("active")
			e.To = "a@example.com\r\nBcc: b@example.com"
			return e
		}(),
		"a label with a break":       func() adapters.StatusEmail { e := status("active"); e.Label = "20001\nBcc: x"; return e }(),
		"a state that isn't emailed": status("applying"),
		"no link":                    func() adapters.StatusEmail { e := status("active"); e.Link = ""; return e }(),
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			if _, err := adapters.StatusMessage("no-reply@vaspro.example", e); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// TestStatusEmail_LiveOnly: only a live application's status is emailed
// (the isolation table's split row): a sandbox one, or one that names no
// environment, is refused before anything is sent.
func TestStatusEmail_LiveOnly(t *testing.T) {
	for _, env := range []string{"sandbox", ""} {
		e := status("active")
		e.Environment = env
		if _, err := adapters.StatusMessage("no-reply@vaspro.example", e); !errors.Is(err, environment.ErrWrong) {
			t.Errorf("%q: %v", env, err)
		}
		sender, err := mail.New(mail.Config{Addr: "127.0.0.1:1"})
		if err != nil {
			t.Fatal(err)
		}
		m := adapters.NewSMTPMailer(sender, "no-reply@vaspro.example")
		if err := m.SendStatus(context.Background(), e); !errors.Is(err, environment.ErrWrong) {
			t.Errorf("%q sent: %v", env, err)
		}
	}
}
