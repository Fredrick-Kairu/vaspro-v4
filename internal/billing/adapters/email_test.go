package adapters_test

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
)

// TestReminderMessage: each step's reminder (task 9.8): the subject,
// what's owed, the due date and the Pay now link; no header injection.
func TestReminderMessage(t *testing.T) {
	r := adapters.Reminder{To: "billing@example.com", BillingName: "Example Ltd", Number: "VKE-INV-000001", Owed: "1160.00 KES",
		DueOn: "2026-12-15", PayURL: "https://api.example.test/pay/i/tok"}
	for step, subject := range map[string]string{
		"reminder_before": "Subject: Invoice VKE-INV-000001 is due on 2026-12-15\r\n",
		"due":             "Subject: Invoice VKE-INV-000001 is due today\r\n",
		"reminder_after":  "Subject: Invoice VKE-INV-000001 is overdue\r\n",
		"final_notice":    "Subject: Final notice: invoice VKE-INV-000001 is overdue\r\n",
	} {
		r.Step = step
		msg, err := adapters.ReminderMessage("billing@vaspro.example.test", r)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		for _, want := range []string{subject, "To: billing@example.com\r\n", "Hello Example Ltd,", "1160.00 KES", "Pay now: https://api.example.test/pay/i/tok"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: no %q in\n%s", step, want, msg)
			}
		}
	}
	r.Step = "final_notice"
	if msg, _ := adapters.ReminderMessage("f@example.test", r); !strings.Contains(msg, "may be suspended") {
		t.Error("the final notice doesn't warn of suspension")
	}
	r.BillingName = "Evil\r\nBcc: x@example.test"
	if msg, err := adapters.ReminderMessage("f@example.test", r); err != nil || strings.Contains(msg, "\r\nBcc:") {
		t.Fatalf("a name with a line break: %v\n%s", err, msg)
	}
	for name, bad := range map[string]adapters.Reminder{
		"a line break in the address": {To: "a@example.test\r\nBcc: x@example.test", Number: "N", DueOn: "D", Step: "due"},
		"no address":                  {Number: "N", DueOn: "D", Step: "due"},
		"an unknown step":             {To: "a@example.test", Number: "N", DueOn: "D", Step: "overdue"},
	} {
		if _, err := adapters.ReminderMessage("f@example.test", bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestDeliveryMessage: a document's email (task 9.10b): its subject per
// kind, the total, the due date, the Pay now link, and the PDF attached
// whole; no header injection; no PDF, no email.
func TestDeliveryMessage(t *testing.T) {
	pdf := []byte("%PDF-1.7 " + strings.Repeat("x", 200))
	d := adapters.Delivery{To: "billing@example.com", BillingName: "Example Ltd", Kind: "invoice", Number: "VKE-INV-000001",
		Total: "1160.00 KES", DueOn: "2026-12-08", PayURL: "https://api.example.test/pay/i/tok", PDF: pdf}
	msg, err := adapters.DeliveryMessage("billing@vaspro.example.test", d)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Subject: Your VASPRO invoice VKE-INV-000001\r\n", "To: billing@example.com\r\n",
		"Content-Type: multipart/mixed;", "Hello Example Ltd,", "Invoice VKE-INV-000001 for 1160.00 KES is attached, due on 2026-12-08.",
		"Pay now: https://api.example.test/pay/i/tok", "Content-Type: application/pdf", `filename="VKE-INV-000001.pdf"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("no %q in\n%s", want, msg)
		}
	}
	m, err := mail.ReadMessage(strings.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(m.Header.Get("Content-Type"))
	r := multipart.NewReader(m.Body, params["boundary"])
	if _, err := r.NextPart(); err != nil {
		t.Fatal(err)
	}
	att, err := r.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(att)
	got, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(raw), "\r\n", ""))
	if err != nil || !bytes.Equal(got, pdf) {
		t.Fatalf("the attachment isn't the PDF: %v", err)
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 76 {
			t.Fatalf("a base64 line of %d", len(line))
		}
	}

	cn := d
	cn.Kind, cn.Number, cn.DueOn, cn.PayURL = "credit_note", "VKE-CN-000001", "", ""
	msg, _ = adapters.DeliveryMessage("billing@vaspro.example.test", cn)
	if !strings.Contains(msg, "Subject: Your VASPRO credit note VKE-CN-000001\r\n") || strings.Contains(msg, "Pay now") || strings.Contains(msg, "due on") {
		t.Fatalf("a credit note:\n%s", msg)
	}
	tr := d
	tr.Kind, tr.Number, tr.DueOn = "topup_request", "VKE-TR-000001", ""
	msg, _ = adapters.DeliveryMessage("billing@vaspro.example.test", tr)
	if !strings.Contains(msg, "Subject: Your VASPRO top-up request VKE-TR-000001\r\n") || !strings.Contains(msg, "Pay now") {
		t.Fatalf("a top-up request:\n%s", msg)
	}

	for name, bad := range map[string]adapters.Delivery{
		"a line break in the address": {To: "a@example.com\r\nBcc: x@example.com", Kind: "invoice", Number: "N", PDF: pdf},
		"a line break in the number":  {To: "a@example.com", Kind: "invoice", Number: "N\nX", PDF: pdf},
		"an unknown kind":             {To: "a@example.com", Kind: "receipt", Number: "N", PDF: pdf},
		"no PDF":                      {To: "a@example.com", Kind: "invoice", Number: "N"},
	} {
		if _, err := adapters.DeliveryMessage("billing@vaspro.example.test", bad); err == nil {
			t.Errorf("%s: sent", name)
		}
	}
	named := d
	named.BillingName = "Example\r\nBcc: x@example.com"
	msg, _ = adapters.DeliveryMessage("billing@vaspro.example.test", named)
	if strings.Contains(msg, "\r\nBcc:") {
		t.Fatal("a name with a line break reached the headers")
	}
}
