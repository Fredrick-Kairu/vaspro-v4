//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/etims"
)

const (
	vasproTIN   = "P051234567X"
	etimsSerial = "VASPRO-OSCU-1"
	opsEmail    = "ops@example.test"
)

type etimsHarness struct {
	*harness
	kra *etims.Fake
}

// newETIMSHarness: the real OSCU adapter against KRA's fake, KE's item
// codes supplied, and VASPRO's device initialised by staff.
func newETIMSHarness(t *testing.T, opts ...func(*app.Deps)) *etimsHarness {
	t.Helper()
	kra := etims.New(vasproTIN, "00", etimsSerial)
	t.Cleanup(kra.Close)
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{app.ETIMSKMSKeyID: bytes.Repeat([]byte{4}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	nbo, _ := time.LoadLocation("Africa/Nairobi")
	h := newHarness(t, append([]func(*app.Deps){func(d *app.Deps) {
		d.ETIMS = adapters.NewOSCU(kra.URL(), &http.Client{Timeout: 500 * time.Millisecond}, nbo)
		d.KMS = kms
	}}, opts...)...)
	h.packs["KE"].Billing.ItemCodes = map[string]string{"ussd": "KE2NTX0000001", "plan": "KE2NTX0000002", "sms": "KE2NTX0000003"}
	staff := uuid.New()
	h.identity.AddStaffEmail(staff, opsEmail)
	if err := h.svc.InitETIMSDevice(context.Background(), opsEmail, "KE", vasproTIN, "00", etimsSerial); err != nil {
		t.Fatalf("initialising the device: %v", err)
	}
	return &etimsHarness{harness: h, kra: kra}
}

func (h *etimsHarness) submit(t *testing.T, at time.Time) {
	t.Helper()
	h.clk.Set(at)
	if _, err := h.svc.SubmitETIMS(context.Background()); err != nil {
		t.Fatalf("submitting at %v: %v", at, err)
	}
}

type etimsState struct {
	Status, Number, Signature string
	InvoiceNo                 int64
	Next                      *time.Time
	Attempts                  int
	Outcomes                  string
}

func (h *etimsHarness) etims(t *testing.T, table string, id uuid.UUID) etimsState {
	t.Helper()
	var s etimsState
	var no *int64
	var num, sig *string
	if err := h.super.QueryRow(context.Background(), `SELECT etims_status, etims_number, etims_signature, etims_invoice_no, etims_next_attempt_at
		FROM `+table+` WHERE id = $1`, id).Scan(&s.Status, &num, &sig, &no, &s.Next); err != nil {
		t.Fatal(err)
	}
	if num != nil {
		s.Number = *num
	}
	if sig != nil {
		s.Signature = *sig
	}
	if no != nil {
		s.InvoiceNo = *no
	}
	if err := h.super.QueryRow(context.Background(), `SELECT count(*), coalesce(string_agg(outcome, ',' ORDER BY attempt), '')
		FROM etims_submissions WHERE document_id = $1`, id).Scan(&s.Attempts, &s.Outcomes); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestETIMS_Submission: VASPRO's device initialised by staff, its key
// sealed (task 9.10a, your answers of 7 Dec); an invoice submitted as a
// sale with the buyer's PIN and accepted with KRA's number, signature and
// receipt; its credit note as a refund naming it; numbers gapless across
// both; a top-up request never sent; nothing sent twice.
func TestETIMS_Submission(t *testing.T) {
	h := newETIMSHarness(t)
	ctx := context.Background()

	t.Run("the device", func(t *testing.T) {
		var sealed []byte
		var tin string
		if err := h.super.QueryRow(ctx, `SELECT tin, cmc_key_ciphertext FROM etims_devices WHERE country_code = 'KE'`).Scan(&tin, &sealed); err != nil ||
			tin != vasproTIN {
			t.Fatalf("device %s, %v", tin, err)
		}
		if bytes.Contains(sealed, []byte(h.kra.CMCKey())) {
			t.Fatal("KRA's key is stored in the clear")
		}
		if err := h.svc.InitETIMSDevice(ctx, "someone@example.test", "KE", vasproTIN, "00", etimsSerial); !errors.Is(err, app.ErrNotStaff) {
			t.Fatalf("not staff: %v", err)
		}
		var rej *adapters.ETIMSRejected
		if err := h.svc.InitETIMSDevice(ctx, opsEmail, "KE", vasproTIN, "00", "ANOTHER"); !errors.As(err, &rej) {
			t.Fatalf("a device KRA doesn't know: %v", err)
		}
		if err := h.svc.InitETIMSDevice(ctx, opsEmail, "KE", "not-a-pin", "00", etimsSerial); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("a malformed PIN: %v", err)
		}
	})

	c := h.client(t, "KE", 1)
	h.exec(t, `UPDATE billing_profiles SET tax_pin = 'P000111222Z' WHERE tenant_id = $1`, c.id)
	h.asset(t, c, "*384*40#", 116000, true, "2026-12-01")
	h.recurringTopup(t, c, 50000, "2026-12-01")
	run(t, h.harness, dec1)
	inv, topup := h.invoiceOf(t, c, "recurring"), h.invoiceOf(t, c, "topup_request")

	h.submit(t, at(dec1))
	got := h.etims(t, "invoices", inv.ID)
	if got.Status != "accepted" || got.Number != "KRACU0100000001/1" || got.Signature == "" || got.InvoiceNo != 1 || got.Next != nil ||
		got.Outcomes != "accepted" {
		t.Fatalf("the invoice %+v", got)
	}
	sent := h.kra.Received[len(h.kra.Received)-1]
	if sent["custTin"] != "P000111222Z" || sent["custNm"] != "Example Ltd" || sent["rcptTyCd"] != "S" || sent["totAmt"] != json.Number("1160.00") {
		t.Fatalf("sent %v", sent)
	}
	var req, receipt []byte
	if err := h.super.QueryRow(ctx, `SELECT s.request, i.etims_receipt FROM etims_submissions s JOIN invoices i ON i.id = s.document_id
		WHERE s.document_id = $1`, inv.ID).Scan(&req, &receipt); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(req, []byte(h.kra.CMCKey())) || !bytes.Contains(receipt, []byte(`"rcpt_sign"`)) {
		t.Fatalf("recorded %s / %s", req, receipt)
	}
	if got := h.etims(t, "invoices", topup.ID); got.Status != "not_required" || got.Attempts != 0 {
		t.Fatalf("the top-up request %+v", got)
	}
	h.submit(t, at(dec1).Add(time.Hour))
	if h.kra.Sales() != 1 || len(h.kra.Received) != 1 {
		t.Fatalf("sent again: %d", len(h.kra.Received))
	}

	maker, checker := h.staffer(t, false), h.staffer(t, false)
	n, err := h.raise(t, maker, inv.ID, "Billed twice", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID); err != nil {
		t.Fatal(err)
	}
	h.submit(t, at(dec1).Add(2*time.Hour))
	cn := h.etims(t, "credit_notes", n.ID)
	refund := h.kra.Received[len(h.kra.Received)-1]
	if cn.Status != "accepted" || cn.InvoiceNo != 2 || refund["rcptTyCd"] != "R" || refund["orgInvcNo"] != json.Number("1") ||
		refund["totAmt"] != json.Number("116.00") {
		t.Fatalf("the credit note %+v, sent %v", cn, refund)
	}
	if strings.Contains(h.logs.String(), h.kra.CMCKey()) {
		t.Fatal("KRA's key reached the logs")
	}
}

// oneInvoice is one client's rental invoice, issued on 1 Dec.
func (h *etimsHarness) oneInvoice(t *testing.T) uuid.UUID {
	t.Helper()
	c := h.client(t, "KE", 1)
	h.asset(t, c, "*384*41#", 116000, true, "2026-12-01")
	run(t, h.harness, dec1)
	return h.invoiceOf(t, c, "recurring").ID
}

// TestETIMS_Retries: KRA down or answering 999 is tried again after 1
// and 5 minutes, never a second early, each attempt recorded; a
// rejection fails at once with an alert; 24 hours of no answer fails it;
// staff see failures and resubmit with a fresh step-up.
func TestETIMS_Retries(t *testing.T) {
	ctx := context.Background()
	start := at(dec1)

	t.Run("down, then 999, then accepted", func(t *testing.T) {
		h := newETIMSHarness(t)
		inv := h.oneInvoice(t)
		h.kra.Next(etims.Outcome{Status: http.StatusServiceUnavailable})
		h.submit(t, start)
		if a := h.etims(t, "invoices", inv); a.Status != "pending" || a.Outcomes != "error" || a.Next == nil || !a.Next.Equal(start.Add(time.Minute)) {
			t.Fatalf("down: %+v", a)
		}
		h.kra.Next(etims.Outcome{Code: "999", Message: "Unknown"})
		h.submit(t, start.Add(time.Minute-time.Second))
		if a := h.etims(t, "invoices", inv); a.Attempts != 1 {
			t.Fatal("tried a second early")
		}
		h.submit(t, start.Add(time.Minute))
		if a := h.etims(t, "invoices", inv); a.Outcomes != "error,error" || !a.Next.Equal(start.Add(6*time.Minute)) {
			t.Fatalf("after 999: %+v", a)
		}
		h.submit(t, start.Add(6*time.Minute))
		if a := h.etims(t, "invoices", inv); a.Status != "accepted" || a.Outcomes != "error,error,accepted" || a.InvoiceNo != 1 {
			t.Fatalf("accepted at last, under its first number: %+v", a)
		}
		var next int64
		if err := h.super.QueryRow(ctx, `SELECT next_invoice_no FROM etims_devices WHERE country_code = 'KE'`).Scan(&next); err != nil || next != 2 {
			t.Fatalf("the device's next number %d (%v): three attempts take one number", next, err)
		}
	})

	t.Run("rejected, then resubmitted by staff", func(t *testing.T) {
		h := newETIMSHarness(t)
		inv := h.oneInvoice(t)
		h.kra.Next(etims.Outcome{Code: "910", Message: "Request parameter error"})
		h.submit(t, start)
		if b := h.etims(t, "invoices", inv); b.Status != "failed" || b.Outcomes != "rejected" || !strings.Contains(h.logs.String(), "billing_etims_failed") {
			t.Fatalf("rejected: %+v", b)
		}
		staff := h.staffer(t, false)
		if _, err := h.svc.ListETIMSFailures(ctx, uuid.New()); !errors.Is(err, app.ErrNotStaff) {
			t.Fatalf("not staff: %v", err)
		}
		fails, err := h.svc.ListETIMSFailures(ctx, staff.user)
		if err != nil || len(fails) != 1 || fails[0].Attempts != 1 || fails[0].Number == "" || !strings.Contains(string(fails[0].LastResponse), "910") {
			t.Fatalf("failures %+v, %v", fails, err)
		}
		if err := h.svc.ResubmitETIMS(ctx, staff.user, uuid.New(), "invoice", inv); !errors.Is(err, app.ErrStepUpRequired) {
			t.Fatalf("no step-up: %v", err)
		}
		if err := h.svc.ResubmitETIMS(ctx, staff.user, staff.session, "receipt", inv); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("an unknown type: %v", err)
		}
		if err := h.svc.ResubmitETIMS(ctx, staff.user, staff.session, "invoice", uuid.New()); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("an unknown invoice: %v", err)
		}
		if err := h.svc.ResubmitETIMS(ctx, staff.user, staff.session, "invoice", inv); err != nil {
			t.Fatal(err)
		}
		if err := h.svc.ResubmitETIMS(ctx, staff.user, staff.session, "invoice", inv); !errors.Is(err, app.ErrNotFailed) {
			t.Fatalf("resubmitted twice: %v", err)
		}
		h.submit(t, start.Add(time.Hour))
		if b := h.etims(t, "invoices", inv); b.Status != "accepted" || b.Outcomes != "rejected,accepted" {
			t.Fatalf("after resubmitting: %+v", b)
		}
		if !strings.Contains(h.logs.String(), "staff resubmitted a document to eTIMS") {
			t.Fatal("no audit line")
		}
	})

	t.Run("24 hours without an answer fails it", func(t *testing.T) {
		h := newETIMSHarness(t)
		inv := h.oneInvoice(t)
		down := etims.Outcome{Status: http.StatusServiceUnavailable}
		h.kra.Next(down)
		h.submit(t, start)
		h.kra.Next(down)
		h.submit(t, start.Add(24*time.Hour-time.Second))
		if c := h.etims(t, "invoices", inv); c.Status != "pending" || c.Attempts != 2 {
			t.Fatalf("a second before 24 hours: %+v", c)
		}
		h.kra.Next(down)
		h.submit(t, start.Add(25*time.Hour))
		if c := h.etims(t, "invoices", inv); c.Status != "failed" || c.Attempts != 3 {
			t.Fatalf("after 24 hours: %+v", c)
		}
	})
}

// TestETIMS_Waits: a missing item code fails a document with an alert
// before KRA is asked; a country with no device waits; a credit note
// waits for its invoice's acceptance; four sweeps at once submit each
// invoice once with gapless numbers.
func TestETIMS_Waits(t *testing.T) {
	ctx := context.Background()

	t.Run("no item code", func(t *testing.T) {
		h := newETIMSHarness(t)
		delete(h.packs["KE"].Billing.ItemCodes, "ussd")
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*42#", 116000, true, "2026-12-01")
		run(t, h.harness, dec1)
		inv := h.invoiceOf(t, c, "recurring")
		h.submit(t, at(dec1))
		if got := h.etims(t, "invoices", inv.ID); got.Status != "failed" || got.Attempts != 0 || len(h.kra.Received) != 0 ||
			!strings.Contains(h.logs.String(), "billing_etims_failed") {
			t.Fatalf("no item code: %+v", got)
		}
	})

	t.Run("no device", func(t *testing.T) {
		h := newETIMSHarness(t)
		h.exec(t, `DELETE FROM etims_devices`)
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*43#", 116000, true, "2026-12-01")
		run(t, h.harness, dec1)
		inv := h.invoiceOf(t, c, "recurring")
		h.submit(t, at(dec1))
		if got := h.etims(t, "invoices", inv.ID); got.Status != "pending" || got.Attempts != 0 || got.Next == nil ||
			!strings.Contains(h.logs.String(), "billing_etims_no_device") {
			t.Fatalf("no device: %+v", got)
		}
	})

	t.Run("a credit note waits for its invoice", func(t *testing.T) {
		h := newETIMSHarness(t)
		c := h.client(t, "KE", 1)
		h.asset(t, c, "*384*44#", 116000, true, "2026-12-01")
		run(t, h.harness, dec1)
		inv := h.invoiceOf(t, c, "recurring")
		maker, checker := h.staffer(t, false), h.staffer(t, false)
		n, _ := h.raise(t, maker, inv.ID, "x", app.CreditNoteLineRequest{LineNo: 1, NetMinor: 10000})
		if _, err := h.svc.ApproveCreditNote(ctx, checker.user, checker.session, n.ID); err != nil {
			t.Fatal(err)
		}
		h.kra.Next(etims.Outcome{Status: http.StatusServiceUnavailable})
		h.submit(t, at(dec1))
		if got := h.etims(t, "credit_notes", n.ID); got.Status != "pending" || got.Attempts != 0 || got.InvoiceNo != 0 {
			t.Fatalf("the credit note before its invoice: %+v", got)
		}
		h.submit(t, at(dec1).Add(10*time.Minute))
		if got := h.etims(t, "credit_notes", n.ID); got.Status != "accepted" {
			t.Fatalf("after its invoice: %+v", got)
		}
	})

	t.Run("four sweeps at once", func(t *testing.T) {
		h := newETIMSHarness(t)
		for range 6 {
			c := h.client(t, "KE", 1)
			h.asset(t, c, "*384*45#", 116000, true, "2026-12-01")
		}
		run(t, h.harness, dec1)
		warmPool(t, h.app, 8)
		h.clk.Set(at(dec1))
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := h.svc.SubmitETIMS(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		var n, maxNo int
		if err := h.super.QueryRow(ctx, `SELECT count(*), max(etims_invoice_no) FROM invoices WHERE etims_status = 'accepted'`).Scan(&n, &maxNo); err != nil {
			t.Fatal(err)
		}
		if n != 6 || maxNo != 6 || h.kra.Sales() != 6 || len(h.kra.Received) != 6 {
			t.Fatalf("%d accepted, numbers to %d, %d sales, %d requests", n, maxNo, h.kra.Sales(), len(h.kra.Received))
		}
	})
}
