package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// ETIMSKMSKeyID seals KRA's communication key for VASPRO's devices.
const ETIMSKMSKeyID = "billing-etims-devices" //nolint:gosec // G101: a KMS key's name, not a credential

// ErrNotFailed: only a document eTIMS failed is resubmitted (VAL-4014).
var ErrNotFailed = errors.New("app: the document hasn't failed in eTIMS")

const (
	docTypeInvoice    = "invoice"
	docTypeCreditNote = "credit_note"
	// etimsBatch is how many documents one sweep submits at most.
	etimsBatch = 100
	// etimsNoDeviceWait and etimsWaitForInvoice: how long a document
	// waits when its country has no device, or a credit note for its
	// invoice's acceptance.
	etimsNoDeviceWait   = time.Hour
	etimsWaitForInvoice = 5 * time.Minute
)

var (
	tinRe    = regexp.MustCompile(`^[A-Z][0-9]{9}[A-Z]$`)
	branchRe = regexp.MustCompile(`^[0-9]{2}$`)
)

// ETIMSSummary is what one sweep did.
type ETIMSSummary struct{ Accepted, Retried, Failed, Waiting int }

// ETIMSFailure is a document KRA refused or never answered.
type ETIMSFailure struct {
	DocumentType string
	ID, TenantID uuid.UUID
	Number       string
	CountryCode  string
	Attempts     int
	LastResponse []byte
}

// InitETIMSDevice initialises VASPRO's eTIMS device for a country with
// KRA (the ops CLI, task 9.10a): staff by email; KRA's communication
// key sealed. Initialising again keeps the device's invoice numbers.
func (s *Service) InitETIMSDevice(ctx context.Context, staffEmail, country, tin, branch, serial string) error {
	if s.identity == nil {
		return errors.New("app: no identity adapter for staff checks")
	}
	staff, err := s.identity.StaffByEmail(ctx, staffEmail)
	if errors.Is(err, adapters.ErrNotStaff) {
		return ErrNotStaff
	}
	if err != nil {
		return fmt.Errorf("app: checking staff: %w", err)
	}
	pack, ok := s.packs[country]
	switch {
	case !ok || pack.Billing == nil || !pack.Billing.ETIMS:
		return fmt.Errorf("%w: %s doesn't use eTIMS", ErrValidation, country)
	case !tinRe.MatchString(tin):
		return fmt.Errorf("%w: the PIN isn't a KRA PIN", ErrValidation)
	case !branchRe.MatchString(branch):
		return fmt.Errorf("%w: the branch is two digits", ErrValidation)
	case serial == "" || len(serial) > 100:
		return fmt.Errorf("%w: the device serial is 1 to 100 characters", ErrValidation)
	case s.etims == nil || s.kms == nil:
		return errors.New("app: no eTIMS adapter or KMS")
	}
	info, err := s.etims.InitDevice(ctx, tin, branch, serial)
	if err != nil {
		return err
	}
	sealed, err := vascrypto.NewEnvelope(s.kms).Seal(ctx, ETIMSKMSKeyID, []byte(info.CMCKey))
	if err != nil {
		return fmt.Errorf("app: sealing KRA's key: %w", err)
	}
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return store.New(tx).UpsertEtimsDevice(ctx, store.UpsertEtimsDeviceParams{CountryCode: country, Tin: tin, BranchID: branch,
			DeviceSerial: serial, CmcKeyCiphertext: sealed, KmsKeyID: ETIMSKMSKeyID, SdcID: text(info.SDCID), MrcNo: text(info.MRCNo),
			InitializedBy: staff, InitializedAt: s.clock.Now().UTC()})
	}); err != nil {
		return fmt.Errorf("app: storing the device: %w", err)
	}
	s.logger.InfoContext(ctx, "billing: staff initialised an eTIMS device", "staff_id", staff, "country", country, "branch", branch,
		"sdc_id", info.SDCID)
	return nil
}

func text(v string) pgtype.Text { return pgtype.Text{String: v, Valid: v != ""} }

// SubmitETIMS is eTIMS's sweep (task 9.10a, your answers of 7 Dec), on
// every replica: each invoice and credit note waiting for KRA whose next
// attempt is due. One document's failure is logged and the rest carry on.
func (s *Service) SubmitETIMS(ctx context.Context) (ETIMSSummary, error) {
	var sum ETIMSSummary
	if s.etims == nil {
		return sum, errors.New("app: no eTIMS adapter")
	}
	var due []store.ListEtimsDueRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListEtimsDue(ctx, store.ListEtimsDueParams{Column1: s.clock.Now().UTC(), Limit: etimsBatch})
		return err
	}); err != nil {
		return sum, fmt.Errorf("app: finding documents for eTIMS: %w", err)
	}
	var first error
	for _, d := range due {
		outcome, err := s.submitETIMS(ctx, d.DocumentType, d.TenantID, d.ID)
		if err != nil {
			s.logger.WarnContext(ctx, "billing: an eTIMS submission failed; the next sweep retries", "document_type", d.DocumentType,
				"document_id", d.ID, "error", err)
			if first == nil {
				first = err
			}
			continue
		}
		switch outcome {
		case "accepted":
			sum.Accepted++
		case "failed":
			sum.Failed++
		case "retry":
			sum.Retried++
		default:
			sum.Waiting++
		}
	}
	return sum, first
}

// etimsDoc is a document as a submission needs it.
type etimsDoc struct {
	kind              string
	id, tenant        uuid.UUID
	status            string
	next, first       pgtype.Timestamptz
	invoiceNo         pgtype.Int8
	country, currency string
	issuedAt          time.Time
	billTo            []byte
	original          *store.BillingInvoice // a credit note's invoice
	lines             []domain.ETIMSLineIn
}

// loadETIMSDoc reads and locks a document with its lines.
func loadETIMSDoc(ctx context.Context, q *store.Queries, kind string, id uuid.UUID) (etimsDoc, error) {
	d := etimsDoc{kind: kind, id: id}
	rate := func(n pgtype.Numeric) string {
		v, _ := n.Value()
		r, _ := v.(string)
		return r
	}
	if kind == docTypeInvoice {
		inv, err := q.GetInvoiceForUpdate(ctx, id)
		if err != nil {
			return d, err
		}
		d.tenant, d.status, d.next, d.first, d.invoiceNo = inv.TenantID, inv.EtimsStatus.String, inv.EtimsNextAttemptAt, inv.EtimsFirstAttemptAt, inv.EtimsInvoiceNo
		d.country, d.currency, d.issuedAt, d.billTo = inv.CountryCode, inv.Currency, inv.IssuedAt.Time, inv.BillTo
		lines, err := q.ListInvoiceLines(ctx, id)
		for _, l := range lines {
			d.lines = append(d.lines, domain.ETIMSLineIn{Description: l.Description, RevenueCode: l.RevenueCode.String, NetMinor: l.NetMinor,
				TaxMinor: l.TaxMinor, TaxRate: rate(l.TaxRate)})
		}
		return d, err
	}
	n, err := q.GetCreditNoteForUpdate(ctx, id)
	if err != nil {
		return d, err
	}
	inv, err := q.GetInvoice(ctx, n.InvoiceID)
	if err != nil {
		return d, err
	}
	d.tenant, d.status, d.next, d.first, d.invoiceNo = n.TenantID, n.EtimsStatus.String, n.EtimsNextAttemptAt, n.EtimsFirstAttemptAt, n.EtimsInvoiceNo
	d.country, d.currency, d.issuedAt, d.billTo, d.original = inv.CountryCode, inv.Currency, n.IssuedAt.Time, inv.BillTo, &inv
	lines, err := q.ListCreditNoteLines(ctx, id)
	for _, l := range lines {
		d.lines = append(d.lines, domain.ETIMSLineIn{Description: "Credit: " + l.Description, RevenueCode: l.RevenueCode.String,
			NetMinor: l.NetMinor, TaxMinor: l.TaxMinor, TaxRate: rate(l.TaxRate)})
	}
	return d, err
}

// setETIMS writes KRA's answer, or the wait, on the document.
func setETIMS(ctx context.Context, q *store.Queries, d etimsDoc, status string, receipt *adapters.ETIMSReceipt, next, first pgtype.Timestamptz) error {
	var number, sign pgtype.Text
	var raw []byte
	if receipt != nil {
		number, sign = text(fmt.Sprintf("%s/%d", receipt.SDCID, receipt.ReceiptNo)), text(receipt.Signature)
		raw, _ = json.Marshal(receipt)
	}
	if d.kind == docTypeInvoice {
		return q.SetInvoiceEtims(ctx, store.SetInvoiceEtimsParams{ID: d.id, Status: text(status), Number: number, Signature: sign, Receipt: raw,
			NextAttemptAt: next, FirstAttemptAt: first})
	}
	return q.SetCreditNoteEtims(ctx, store.SetCreditNoteEtimsParams{ID: d.id, Status: text(status), Number: number, Signature: sign, Receipt: raw,
		NextAttemptAt: next, FirstAttemptAt: first})
}

func ts(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// submitETIMS submits one document (task 9.10a). First, in one
// transaction: the checks that need no KRA (a device; every line's item
// code, else failed with an alert; a credit note's invoice accepted
// first) and its number on the device, taken once under the device's
// lock. Then, in another, under the document's lock: the sale sent, the
// attempt recorded, and KRA's answer applied: accepted with its receipt,
// a rejection failed with an alert, no answer tried again on the
// schedule until 24 hours have passed.
func (s *Service) submitETIMS(ctx context.Context, kind string, tenant, id uuid.UUID) (string, error) {
	now := s.clock.Now().UTC()
	outcome := ""
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		d, err := loadETIMSDoc(ctx, q, kind, id)
		if err != nil {
			return err
		}
		if d.status != "pending" || (d.next.Valid && d.next.Time.After(now)) {
			outcome = "skipped"
			return nil
		}
		if _, err := q.GetEtimsDevice(ctx, d.country); errors.Is(err, pgx.ErrNoRows) {
			s.logger.WarnContext(ctx, "billing: no eTIMS device for the country; the document waits", "alert", "billing_etims_no_device",
				"country", d.country, "document_type", kind, "document_id", id)
			outcome = "waiting"
			return setETIMS(ctx, q, d, "pending", nil, ts(now.Add(etimsNoDeviceWait)), d.first)
		} else if err != nil {
			return err
		}
		pack, ok := s.packs[d.country]
		if !ok || pack.Billing == nil {
			return fmt.Errorf("%w: %s", ErrNoBillingRules, d.country)
		}
		if _, err := domain.ETIMSLines(d.lines, pack.Billing.ItemCode); err != nil {
			s.logger.ErrorContext(ctx, "billing: a document can't go to eTIMS; staff must act", "alert", "billing_etims_failed",
				"document_type", kind, "document_id", id, "error", err)
			outcome = "failed"
			return setETIMS(ctx, q, d, "failed", nil, pgtype.Timestamptz{}, d.first)
		}
		if d.original != nil && (d.original.EtimsStatus.String != "accepted" || !d.original.EtimsInvoiceNo.Valid) {
			outcome = "waiting"
			return setETIMS(ctx, q, d, "pending", nil, ts(now.Add(etimsWaitForInvoice)), d.first)
		}
		if d.invoiceNo.Valid {
			return nil
		}
		no, err := q.TakeEtimsInvoiceNo(ctx, d.country)
		if err != nil {
			return err
		}
		if kind == docTypeInvoice {
			return q.SetInvoiceEtimsNo(ctx, store.SetInvoiceEtimsNoParams{ID: id, EtimsInvoiceNo: pgtype.Int8{Int64: no, Valid: true}})
		}
		return q.SetCreditNoteEtimsNo(ctx, store.SetCreditNoteEtimsNoParams{ID: id, EtimsInvoiceNo: pgtype.Int8{Int64: no, Valid: true}})
	})
	if err != nil || outcome != "" {
		return outcome, err
	}

	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		d, err := loadETIMSDoc(ctx, q, kind, id)
		if err != nil {
			return err
		}
		if d.status != "pending" || (d.next.Valid && d.next.Time.After(now)) || !d.invoiceNo.Valid {
			outcome = "skipped" // another sweep got there first
			return nil
		}
		dev, err := q.GetEtimsDevice(ctx, d.country)
		if err != nil {
			return err
		}
		key, err := vascrypto.NewEnvelope(s.kms).Open(ctx, dev.KmsKeyID, dev.CmcKeyCiphertext)
		if err != nil {
			return fmt.Errorf("app: opening KRA's key: %w", err)
		}
		lines, err := domain.ETIMSLines(d.lines, s.packs[d.country].Billing.ItemCode)
		if err != nil {
			return err
		}
		var to struct {
			Name   string `json:"name"`
			TaxPin string `json:"tax_pin"`
		}
		_ = json.Unmarshal(d.billTo, &to)
		sale := adapters.ETIMSSale{InvoiceNo: d.invoiceNo.Int64, BuyerPIN: to.TaxPin, BuyerName: to.Name, ConfirmedAt: d.issuedAt, Lines: lines}
		if d.original != nil {
			sale.Refund, sale.OriginalInvoiceNo = true, d.original.EtimsInvoiceNo.Int64
		}
		attempts, err := q.CountEtimsAttempts(ctx, store.CountEtimsAttemptsParams{DocumentType: kind, DocumentID: id})
		if err != nil {
			return err
		}
		res, callErr := s.etims.SaveSale(ctx, adapters.ETIMSDevice{TIN: dev.Tin, BranchID: dev.BranchID, Serial: dev.DeviceSerial, CMCKey: string(key)}, sale)
		var rejected *adapters.ETIMSRejected
		recorded := "error"
		switch {
		case callErr == nil:
			recorded = "accepted"
		case errors.As(callErr, &rejected):
			recorded = "rejected"
		case !errors.Is(callErr, adapters.ErrETIMSUnavailable):
			return callErr
		}
		sid, err := ids.New()
		if err != nil {
			return err
		}
		request := res.Request
		if len(request) == 0 {
			request = []byte("{}")
		}
		var response []byte
		if json.Valid(res.Response) {
			response = res.Response
		}
		if err := q.RecordEtimsAttempt(ctx, store.RecordEtimsAttemptParams{ID: sid, TenantID: tenant, DocumentType: kind, DocumentID: id,
			Attempt: int16(attempts + 1), Request: request, Response: response, Outcome: recorded, SubmittedAt: now}); err != nil { //nolint:gosec // G115: attempts are few
			return err
		}
		first := d.first
		if !first.Valid {
			first = ts(now)
		}
		switch recorded {
		case "accepted":
			outcome = "accepted"
			return setETIMS(ctx, q, d, "accepted", &res.Receipt, pgtype.Timestamptz{}, first)
		case "rejected":
			s.logger.ErrorContext(ctx, "billing: KRA refused a document; staff must act", "alert", "billing_etims_failed",
				"document_type", kind, "document_id", id, "code", rejected.Code, "message", rejected.Message)
			outcome = "failed"
			return setETIMS(ctx, q, d, "failed", nil, pgtype.Timestamptz{}, first)
		}
		next, giveUp := domain.ETIMSRetry(first.Time, now, int(attempts)+1)
		if giveUp {
			s.logger.ErrorContext(ctx, "billing: KRA hasn't answered for 24 hours; staff must act", "alert", "billing_etims_failed",
				"document_type", kind, "document_id", id, "error", callErr)
			outcome = "failed"
			return setETIMS(ctx, q, d, "failed", nil, pgtype.Timestamptz{}, first)
		}
		outcome = "retry"
		return setETIMS(ctx, q, d, "pending", nil, ts(next), first)
	})
	return outcome, err
}

// ListETIMSFailures is staff's list of documents eTIMS failed, across
// clients, with their attempts and KRA's last answer.
func (s *Service) ListETIMSFailures(ctx context.Context, staff uuid.UUID) ([]ETIMSFailure, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return nil, err
	}
	var out []ETIMSFailure
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListEtimsFailures(ctx)
		for _, r := range rows {
			out = append(out, ETIMSFailure{DocumentType: r.DocumentType, ID: r.ID, TenantID: r.TenantID, Number: r.Number.String,
				CountryCode: r.CountryCode, Attempts: int(r.Attempts), LastResponse: r.LastResponse})
		}
		return err
	})
	return out, err
}

// ResubmitETIMS puts a failed document back in the queue (staff, fresh
// step-up; your answers of 7 Dec), keeping its number on the device.
func (s *Service) ResubmitETIMS(ctx context.Context, staff, session uuid.UUID, kind string, id uuid.UUID) error {
	if err := s.staffAndStepUp(ctx, staff, session); err != nil {
		return err
	}
	if kind != docTypeInvoice && kind != docTypeCreditNote {
		return fmt.Errorf("%w: the document type is invoice or credit_note", ErrValidation)
	}
	tenant, err := s.tenantOf(ctx, func(q *store.Queries) (uuid.UUID, error) {
		if kind == docTypeInvoice {
			r, err := q.FindInvoiceEtims(ctx, id)
			return r.TenantID, err
		}
		r, err := q.FindCreditNoteEtims(ctx, id)
		return r.TenantID, err
	}, kind+" "+id.String())
	if err != nil {
		return err
	}
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		d, err := loadETIMSDoc(ctx, q, kind, id)
		if err != nil {
			return err
		}
		if d.status != "failed" {
			return fmt.Errorf("%w: it is %s", ErrNotFailed, d.status)
		}
		return setETIMS(ctx, q, d, "pending", nil, pgtype.Timestamptz{}, pgtype.Timestamptz{})
	}); err != nil {
		return err
	}
	s.logger.InfoContext(ctx, "billing: staff resubmitted a document to eTIMS", "staff_id", staff, "document_type", kind, "document_id", id,
		"tenant_id", tenant)
	return nil
}
