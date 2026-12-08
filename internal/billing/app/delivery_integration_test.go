//go:build integration

package app_test

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ledongthuc/pdf"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/billingdeps"
	fakestore "github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/objectstore"
)

type deliveryHarness struct {
	*etimsHarness
	pdf   *billingdeps.PDF
	store *fakestore.Store
	docs  adapters.Documents
}

// newDeliveryHarness: eTIMS against KRA's fake, PDFs by a fake renderer
// (the page's HTML behind a PDF header), kept sealed in an in-memory
// store (task 9.10b).
func newDeliveryHarness(t *testing.T, opts ...func(*app.Deps)) *deliveryHarness {
	t.Helper()
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.DocumentsKMSKeyID: bytes.Repeat([]byte{5}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	pdf, st := &billingdeps.PDF{}, fakestore.New()
	docs := adapters.Documents{Store: st, Seal: vascrypto.NewEnvelope(kms), KeyID: app.DocumentsKMSKeyID}
	h := newETIMSHarness(t, append([]func(*app.Deps){func(d *app.Deps) {
		d.PDF, d.Documents, d.SellerName = pdf, docs, "VASPRO Limited"
	}}, opts...)...)
	h.kra.SetClock(func() time.Time { return at(dec1) })
	return &deliveryHarness{etimsHarness: h, pdf: pdf, store: st, docs: docs}
}

func (h *deliveryHarness) deliverAt(t *testing.T, when time.Time) app.DeliverySummary {
	t.Helper()
	h.clk.Set(when)
	sum, err := h.svc.DeliverDocuments(context.Background())
	if err != nil {
		t.Fatalf("delivering at %v: %v", when, err)
	}
	return sum
}

type delivered struct {
	DeliveredAt, DueAt *time.Time
	PDFKey             *string
}

func (h *deliveryHarness) delivered(t *testing.T, table string, id uuid.UUID) delivered {
	t.Helper()
	var d delivered
	due := ", NULL::timestamptz"
	if table == "invoices" {
		due = ", due_at"
	}
	if err := h.super.QueryRow(context.Background(), `SELECT delivered_at`+due+`, pdf_object_key FROM `+table+` WHERE id = $1`, id).
		Scan(&d.DeliveredAt, &d.DueAt, &d.PDFKey); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestDelivery_Invoices (task 9.10b, your answers of 7 Dec): a top-up
// request goes at once (no eTIMS); the rental invoice waits for KRA, then
// goes as a tax invoice with KRA's number, signature and QR, stored
// sealed, emailed with its PDF and a working Pay now link, due seven days
// on; invoice.issued once; its credit note likewise; nothing twice.
func TestDelivery_Invoices(t *testing.T) {
	h := newDeliveryHarness(t)
	ctx := context.Background()
	c := h.client(t, "KE", 1)
	h.exec(t, `UPDATE billing_profiles SET tax_pin = 'P000111222Z', postal_address = 'PO Box 1, Nairobi' WHERE tenant_id = $1`, c.id)
	h.asset(t, c, "*384*40#", 116000, true, "2026-12-01")
	h.recurringTopup(t, c, 50000, "2026-12-01")
	run(t, h.harness, dec1)
	inv, topup := h.invoiceOf(t, c, "recurring"), h.invoiceOf(t, c, "topup_request")

	// 1 Dec, 22:30 in Nairobi.
	first := at("2026-12-01T19:30:00Z")
	if sum := h.deliverAt(t, first); sum.Delivered != 1 || sum.Failed != 0 {
		t.Fatalf("before KRA answers, only the top-up request: %+v", sum)
	}
	if d := h.delivered(t, "invoices", inv.ID); d.DeliveredAt != nil || d.DueAt != nil {
		t.Fatalf("the invoice delivered before KRA accepted it: %+v", d)
	}
	d := h.delivered(t, "invoices", topup.ID)
	if d.DeliveredAt == nil || !d.DueAt.Equal(at("2026-12-08T19:30:00Z")) || d.PDFKey == nil {
		t.Fatalf("the top-up request %+v", d)
	}
	mails := h.mailer.Deliveries()
	if len(mails) != 1 || mails[0].Kind != "topup_request" || mails[0].DueOn != "" || mails[0].Total != "500.00 KES" ||
		!strings.HasPrefix(mails[0].PayURL, "https://pay.example.test/pay/i/") {
		t.Fatalf("the top-up request's email %+v", mails)
	}
	if page := string(h.pdf.Pages[0]); !strings.Contains(page, "Top-up request") || strings.Contains(page, "Tax invoice") ||
		strings.Contains(page, "KRA eTIMS") || !strings.Contains(page, "it isn&#39;t a tax invoice") {
		t.Fatalf("the top-up request's page:\n%s", page)
	}

	h.submit(t, first.Add(time.Minute))
	second := first.Add(2 * time.Minute)
	if sum := h.deliverAt(t, second); sum.Delivered != 1 {
		t.Fatalf("the invoice once KRA accepted it: %+v", sum)
	}
	d = h.delivered(t, "invoices", inv.ID)
	if d.DeliveredAt == nil || !d.DeliveredAt.Equal(second) || !d.DueAt.Equal(second.AddDate(0, 0, 7)) {
		t.Fatalf("the invoice %+v", d)
	}
	mails = h.mailer.Deliveries()
	mail := mails[len(mails)-1]
	if mail.To != "billing@example.com" || mail.BillingName != "Example Ltd" || mail.Kind != "invoice" || mail.Number != "VKE-INV-000001" ||
		mail.Total != "1160.00 KES" || mail.DueOn != "2026-12-08" || !strings.HasPrefix(mail.PayURL, "https://pay.example.test/pay/i/") {
		t.Fatalf("the invoice's email %+v", mail)
	}

	t.Run("the PDF, stored sealed", func(t *testing.T) {
		raw, ok := h.store.Object(*d.PDFKey)
		if !ok || bytes.Contains(raw, []byte("%PDF")) || bytes.Contains(raw, []byte("VKE-INV-000001")) {
			t.Fatalf("stored in the clear, or not at all (%v)", ok)
		}
		pdf, err := h.docs.Get(ctx, *d.PDFKey)
		if err != nil || !bytes.Equal(pdf, mail.PDF) || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
			t.Fatalf("read back: %v", err)
		}
		if *d.PDFKey != "invoices/"+c.id.String()+"/"+inv.ID.String()+".pdf" {
			t.Fatalf("key %s", *d.PDFKey)
		}
	})

	t.Run("the page", func(t *testing.T) {
		page := string(h.pdf.Pages[len(h.pdf.Pages)-1])
		for _, want := range []string{"Tax invoice", "VKE-INV-000001", "Issued</span> 2026-12-01", "Due</span> 2026-12-08",
			"VASPRO Limited", "KRA PIN P051234567X", "Example Ltd", "KRA PIN P000111222Z", "PO Box 1, Nairobi",
			"1,000.00", "160.00", "1,160.00", "KRACU0100000001/1", "FAKESIGN0000000001", "FAKEINTRL0000000001",
			`src="data:image/png;base64,`} {
			if !strings.Contains(page, want) {
				t.Errorf("the page lacks %q", want)
			}
		}
		if t.Failed() {
			t.Logf("page:\n%s", page)
		}
		testkit.AssertGolden(t, "invoice.html", []byte(page))
	})

	t.Run("due and dunned", func(t *testing.T) {
		if _, err := h.svc.RunDunning(ctx); err != nil {
			t.Fatal(err)
		}
		if n := h.count(t, `SELECT count(*) FROM dunning_steps WHERE invoice_id = $1`, inv.ID); n == 0 {
			t.Fatal("dunning didn't schedule the delivered invoice")
		}
	})

	t.Run("the Pay now link works", func(t *testing.T) {
		token := mail.PayURL[strings.LastIndex(mail.PayURL, "/")+1:]
		r, err := h.svc.ResolvePayLink(ctx, token)
		if err != nil || r.State != "live" || r.OutstandingMinor != 116000 {
			t.Fatalf("resolved %+v, %v", r, err)
		}
		if strings.Contains(h.logs.String(), token) {
			t.Fatal("the link's token reached the logs")
		}
	})

	t.Run("invoice.issued once each", func(t *testing.T) {
		evs := h.events(t, "invoice.issued")
		if len(evs) != 2 {
			t.Fatalf("%d invoice.issued", len(evs))
		}
		for _, e := range evs {
			assertEventValid(t, e)
		}
		last := evs[len(evs)-1]
		if !bytes.Contains(last.Data, []byte(`"etims_number":"KRACU0100000001/1"`)) && !bytes.Contains(last.Data, []byte(`"etims_number": "KRACU0100000001/1"`)) {
			t.Fatalf("event %s", last.Data)
		}
	})

	if sum := h.deliverAt(t, second.Add(time.Hour)); sum.Delivered != 0 || len(h.mailer.Deliveries()) != 2 {
		t.Fatalf("delivered again: %+v", sum)
	}

	t.Run("its credit note", func(t *testing.T) {
		maker, checker := h.staffer(t, false), h.staffer(t, false)
		n, err := h.raise(t, maker, inv.ID, "Billed twice", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID); err != nil {
			t.Fatal(err)
		}
		if sum := h.deliverAt(t, second.Add(2*time.Hour)); sum.Delivered != 0 {
			t.Fatalf("the credit note delivered before KRA accepted it: %+v", sum)
		}
		h.submit(t, second.Add(3*time.Hour))
		if sum := h.deliverAt(t, second.Add(4*time.Hour)); sum.Delivered != 1 {
			t.Fatalf("the credit note: %+v", sum)
		}
		mails := h.mailer.Deliveries()
		m := mails[len(mails)-1]
		if m.Kind != "credit_note" || m.Number != "VKE-CN-000001" || m.Total != "116.00 KES" || m.PayURL != "" || m.DueOn != "" {
			t.Fatalf("the credit note's email %+v", m)
		}
		page := string(h.pdf.Pages[len(h.pdf.Pages)-1])
		for _, want := range []string{"Credit note", "For invoice VKE-INV-000001", "Reason: Billed twice", "KRACU0100000001/2", "100.00", "16.00", "116.00"} {
			if !strings.Contains(page, want) {
				t.Errorf("the credit note's page lacks %q:\n%s", want, page)
			}
		}
		evs := h.events(t, "credit_note.issued")
		if len(evs) != 1 {
			t.Fatalf("%d credit_note.issued", len(evs))
		}
		assertEventValid(t, evs[0])
		if d := h.delivered(t, "credit_notes", n.ID); d.DeliveredAt == nil || d.PDFKey == nil {
			t.Fatalf("the credit note %+v", d)
		}
	})
}

// TestDelivery_Failures: a renderer or an email that fails leaves the
// document undelivered, with no link, event or due date, and an alert;
// the next sweep delivers it once. A paid invoice goes with no Pay now
// link; a voided one never goes. Four sweeps at once email each once.
func TestDelivery_Failures(t *testing.T) {
	ctx := context.Background()
	start := at("2026-12-01T06:00:00Z")

	t.Run("the renderer down, then back", func(t *testing.T) {
		h := newDeliveryHarness(t)
		id := h.oneInvoice(t)
		h.submit(t, start)
		h.pdf.FailWith(adapters.ErrRenderer)
		h.clk.Set(start.Add(time.Minute))
		if sum, err := h.svc.DeliverDocuments(ctx); err == nil || sum.Failed != 1 {
			t.Fatalf("renderer down: %+v, %v", sum, err)
		}
		if d := h.delivered(t, "invoices", id); d.DeliveredAt != nil || len(h.mailer.Deliveries()) != 0 || len(h.events(t, "invoice.issued")) != 0 {
			t.Fatalf("delivered while the renderer was down: %+v", d)
		}
		if !strings.Contains(h.logs.String(), `"alert":"billing_delivery_failed"`) {
			t.Fatal("no alert")
		}
		h.pdf.FailWith(nil)
		if sum := h.deliverAt(t, start.Add(2*time.Minute)); sum.Delivered != 1 || len(h.mailer.Deliveries()) != 1 {
			t.Fatalf("back: %+v", sum)
		}
	})

	t.Run("the email fails, then goes", func(t *testing.T) {
		h := newDeliveryHarness(t)
		id := h.oneInvoice(t)
		h.submit(t, start)
		h.mailer.FailWith(errors.New("smtp down"))
		h.clk.Set(start.Add(time.Minute))
		if sum, _ := h.svc.DeliverDocuments(ctx); sum.Failed != 1 {
			t.Fatalf("email down: %+v", sum)
		}
		if d := h.delivered(t, "invoices", id); d.DeliveredAt != nil || d.DueAt != nil {
			t.Fatalf("delivered with no email: %+v", d)
		}
		if n := h.count(t, `SELECT count(*) FROM pay_links WHERE invoice_id = $1`, id); n != 0 {
			t.Fatalf("%d links left from a failed email", n)
		}
		if len(h.events(t, "invoice.issued")) != 0 {
			t.Fatal("invoice.issued with no email")
		}
		h.mailer.FailWith(nil)
		h.deliverAt(t, start.Add(2*time.Minute))
		h.deliverAt(t, start.Add(3*time.Minute))
		if len(h.mailer.Deliveries()) != 1 || len(h.events(t, "invoice.issued")) != 1 ||
			h.count(t, `SELECT count(*) FROM pay_links WHERE invoice_id = $1 AND status = 'active'`, id) != 1 {
			t.Fatal("not delivered exactly once after the email came back")
		}
	})

	t.Run("paid: no link; void: never", func(t *testing.T) {
		h := newDeliveryHarness(t)
		ids := h.invoicesFor(t, 2)
		paid, void := ids[0], ids[1]
		h.exec(t, `UPDATE invoices SET paid_minor = total_minor, status = 'paid', paid_at = $2 WHERE id = $1`, paid, start)
		h.exec(t, `UPDATE invoices SET status = 'void', voided_at = $2, void_reason = 'test', voided_by = gen_random_uuid(),
			etims_status = 'not_required', etims_next_attempt_at = NULL WHERE id = $1`, void, start)
		h.submit(t, start)
		h.deliverAt(t, start.Add(time.Minute))
		mails := h.mailer.Deliveries()
		if len(mails) != 1 || mails[0].PayURL != "" {
			t.Fatalf("emails %+v", mails)
		}
		if d := h.delivered(t, "invoices", void); d.DeliveredAt != nil {
			t.Fatal("a void invoice delivered")
		}
		page := string(h.pdf.Pages[0])
		if !strings.Contains(page, "Paid</td>") || !strings.Contains(page, "Owed</td><td class=\"num\">0.00") {
			t.Fatalf("the paid invoice's page:\n%s", page)
		}
	})

	t.Run("four sweeps at once", func(t *testing.T) {
		h := newDeliveryHarness(t)
		h.invoicesFor(t, 5)
		h.submit(t, start)
		h.clk.Set(start.Add(time.Minute))
		warmPool(t, h.app, 8)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := h.svc.DeliverDocuments(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		h.deliverAt(t, start.Add(2*time.Minute))
		if n := len(h.mailer.Deliveries()); n != 5 {
			t.Fatalf("%d emails for 5 invoices", n)
		}
		if n := len(h.events(t, "invoice.issued")); n != 5 {
			t.Fatalf("%d invoice.issued", n)
		}
	})
}

// invoicesFor is n clients' rental invoices from one run on 1 Dec.
func (h *deliveryHarness) invoicesFor(t *testing.T, n int) []uuid.UUID {
	t.Helper()
	cs := make([]client, n)
	for i := range cs {
		cs[i] = h.client(t, "KE", 1)
		h.asset(t, cs[i], "*384*5"+string(rune('0'+i))+"#", 116000, true, "2026-12-01")
	}
	run(t, h.harness, dec1)
	out := make([]uuid.UUID, n)
	for i, c := range cs {
		out[i] = h.invoiceOf(t, c, "recurring").ID
	}
	return out
}

// TestDelivery_RealPDF: the invoice rendered by real Gotenberg (task
// 9.10b): the stored PDF's text, read back with a PDF reader, is the
// golden text (testdata/invoice.pdf.txt), so what the client reads is
// what the page says.
func TestDelivery_RealPDF(t *testing.T) {
	url := testkit.StartGotenberg(t)
	h := newDeliveryHarness(t, func(d *app.Deps) { d.PDF = adapters.NewGotenberg(url, nil) })
	c := h.client(t, "KE", 1)
	h.exec(t, `UPDATE billing_profiles SET tax_pin = 'P000111222Z', postal_address = 'PO Box 1, Nairobi' WHERE tenant_id = $1`, c.id)
	h.asset(t, c, "*384*40#", 116000, true, "2026-12-01")
	run(t, h.harness, dec1)
	inv := h.invoiceOf(t, c, "recurring")
	start := at("2026-12-01T19:30:00Z")
	h.submit(t, start)
	if sum := h.deliverAt(t, start.Add(time.Minute)); sum.Delivered != 1 {
		t.Fatalf("delivered %+v", sum)
	}
	d := h.delivered(t, "invoices", inv.ID)
	pdf, err := h.docs.Get(context.Background(), *d.PDFKey)
	if err != nil {
		t.Fatal(err)
	}
	text, pages := pdfText(t, pdf)
	if pages != 1 {
		t.Fatalf("%d pages", pages)
	}
	testkit.AssertGolden(t, "invoice.pdf.txt", []byte(text))
}

// pdfText is a PDF's text, top to bottom, a line per baseline, with a
// space wherever the words on a line have a gap between them, and its
// page count.
func pdfText(t *testing.T, b []byte) (string, int) {
	t.Helper()
	r, err := pdf.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("not a PDF: %v", err)
	}
	var out strings.Builder
	for i := 1; i <= r.NumPage(); i++ {
		rows, err := r.Page(i).GetTextByRow()
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(rows, func(a, b int) bool { return rows[a].Position < rows[b].Position })
		for _, row := range rows {
			words := row.Content
			sort.Slice(words, func(a, b int) bool { return words[a].X < words[b].X })
			var line strings.Builder
			for j, w := range words {
				if j > 0 && w.X > words[j-1].X+words[j-1].W+1 {
					line.WriteByte(' ')
				}
				line.WriteString(w.S)
			}
			if l := strings.Join(strings.Fields(line.String()), " "); l != "" {
				out.WriteString(l + "\n")
			}
		}
	}
	return out.String(), r.NumPage()
}
