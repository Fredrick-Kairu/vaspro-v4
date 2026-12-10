package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// Delivery (task 9.10b, your answers of 7 Dec): each issued invoice and
// credit note, once eTIMS accepted it or doesn't need it, is rendered as
// a PDF, stored sealed, and emailed to the billing email with the PDF
// attached and, for an invoice still owed, a fresh Pay now link. Only
// then is it delivered: an invoice falls due the client's payment
// terms on (the pack's, copied to its profile), and invoice.issued or credit_note.issued goes out. A document
// whose render, storage or email fails is left for the next sweep.

// deliveryBatch is how many documents one sweep takes.
const deliveryBatch = 100

// DocumentsKMSKeyID seals billing's PDFs.
const DocumentsKMSKeyID = "billing-documents" //nolint:gosec // G101: a KMS key's name, not a credential

// DeliverySummary is a sweep's count.
type DeliverySummary struct {
	Delivered, Failed int
}

// DeliverDocuments is the delivery sweep, run on every replica: each
// document under its own lock, skipped if another sweep holds it.
func (s *Service) DeliverDocuments(ctx context.Context) (DeliverySummary, error) {
	var sum DeliverySummary
	var due []store.ListDocumentsToDeliverRow
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListDocumentsToDeliver(ctx, deliveryBatch)
		return err
	}); err != nil {
		return sum, fmt.Errorf("app: finding documents to deliver: %w", err)
	}
	var first error
	for _, d := range due {
		delivered, err := s.deliver(ctx, d.DocumentType, d.TenantID, d.ID)
		switch {
		case err != nil:
			sum.Failed++
			s.logger.WarnContext(ctx, "billing: a document couldn't be delivered; the next sweep tries again", "alert", "billing_delivery_failed",
				"tenant_id", d.TenantID, "document_type", d.DocumentType, "document_id", d.ID, "error", err)
			if first == nil {
				first = err
			}
		case delivered:
			sum.Delivered++
		}
	}
	return sum, first
}

// deliver renders, stores and emails one document, then records it, in
// one transaction holding the document's lock: an email that fails rolls
// it all back, Pay now link included.
func (s *Service) deliver(ctx context.Context, kind string, tenant, id uuid.UUID) (bool, error) {
	if s.mailer == nil || s.pdf == nil || s.documents == nil {
		return false, errors.New("app: delivery needs a mailer, a PDF renderer and document storage")
	}
	delivered := false
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if kind == docTypeInvoice {
			delivered, err = s.deliverInvoice(ctx, q, tx, id)
		} else {
			delivered, err = s.deliverCreditNote(ctx, q, tx, id)
		}
		return err
	})
	return delivered, err
}

// deliverInvoice delivers an invoice, locked.
func (s *Service) deliverInvoice(ctx context.Context, q *store.Queries, tx pgx.Tx, id uuid.UUID) (bool, error) {
	inv, err := q.GetInvoiceForDelivery(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // another sweep has it
	}
	if err != nil {
		return false, err
	}
	if inv.DeliveredAt.Valid || inv.Status == store.BillingInvoiceStatusVoid || inv.Status == store.BillingInvoiceStatusDraft {
		return false, nil
	}
	profile, err := q.GetBillingProfile(ctx, inv.TenantID)
	if err != nil {
		return false, err
	}
	zone, cur, err := s.zoneAndCurrency(profile, inv.CountryCode, inv.Currency)
	if err != nil {
		return false, err
	}
	now := s.clock.Now().UTC()
	terms := int(profile.PaymentTermsDays) // the pack's terms, copied to the profile (task 9.2)
	if inv.PaymentTermsDays.Valid {
		terms = int(inv.PaymentTermsDays.Int16) // the invoice's own: an approved code's payment window (task 10.5)
	}
	due := domain.DueAt(now, terms, zone)
	lines, err := q.ListInvoiceLines(ctx, id)
	if err != nil {
		return false, err
	}
	in := pageInput{Kind: docInvoice, Number: inv.Number.String, IssuedAt: inv.IssuedAt.Time, DueAt: due, Zone: zone,
		Currency: inv.Currency, Exponent: cur.Exponent, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor, ShowBalance: true}
	if inv.Kind == store.BillingInvoiceKindTopupRequest {
		in.Kind, in.ShowBalance = docTopupRequest, false
		in.Note = "A request to top up your VASPRO main wallet: it isn't a tax invoice. Paying it credits your main wallet."
	}
	if inv.Kind == store.BillingInvoiceKindUsage {
		in.Note = "Usage is settled from your wallets as it happens; anything still owed is shown above."
	}
	if inv.PeriodStart.Valid && inv.PeriodEnd.Valid {
		in.PeriodStart, in.PeriodEnd = inv.PeriodStart.Time, inv.PeriodEnd.Time
	}
	for _, l := range lines {
		qty, _ := l.Quantity.Value()
		qs, _ := qty.(string)
		pl := pageLine{Description: l.Description, Quantity: trimZeros(qs), NetMinor: l.NetMinor, TaxMinor: l.TaxMinor}
		if l.ServicePeriod.Valid {
			pl.Period = periodText(l.ServicePeriod.Lower.Time, l.ServicePeriod.Upper.Time)
		}
		in.Lines = append(in.Lines, pl)
	}
	if err := s.fillParties(ctx, q, &in, inv.CountryCode, inv.BillTo, inv.EtimsStatus.String, inv.EtimsNumber.String,
		inv.EtimsSignature.String, inv.EtimsReceipt); err != nil {
		return false, err
	}
	key := fmt.Sprintf("invoices/%s/%s.pdf", inv.TenantID, inv.ID)
	pdf, err := s.renderAndStore(ctx, in, key)
	if err != nil {
		return false, err
	}
	mail := adapters.Delivery{To: profile.BillingEmail, BillingName: profile.BillingName, Kind: in.Kind, Number: inv.Number.String,
		Total: money.New(inv.TotalMinor, cur).String(), DueOn: due.In(zone).Format(time.DateOnly), PDF: pdf}
	if inv.Kind == store.BillingInvoiceKindTopupRequest {
		mail.DueOn = ""
	}
	if open(inv) && s.payBaseURL != "" {
		link, err := s.payLinkInTx(ctx, q, inv.TenantID, id)
		if err != nil {
			return false, err
		}
		mail.PayURL = link.URL
	}
	if err := s.mailer.SendDocument(ctx, mail); err != nil {
		return false, err
	}
	row, err := q.DeliverInvoice(ctx, store.DeliverInvoiceParams{ID: id, DeliveredAt: pgtype.Timestamptz{Time: now, Valid: true},
		DueAt: pgtype.Timestamptz{Time: due, Valid: true}, PdfObjectKey: pgtype.Text{String: key, Valid: true}})
	if err != nil {
		return false, err
	}
	data := map[string]any{"tenant_id": row.TenantID, "environment": "live", "invoice_id": row.ID, "number": row.Number.String,
		"kind": string(row.Kind), "currency": row.Currency, "subtotal_minor": row.SubtotalMinor, "tax_minor": row.TaxMinor,
		"total_minor": row.TotalMinor, "period_start": nil, "period_end": nil, "issued_at": row.IssuedAt.Time.UTC().Format(time.RFC3339),
		"due_at": row.DueAt.Time.UTC().Format(time.RFC3339), "etims_number": nil}
	if row.PeriodStart.Valid && row.PeriodEnd.Valid {
		data["period_start"], data["period_end"] = row.PeriodStart.Time.Format(time.DateOnly), row.PeriodEnd.Time.Format(time.DateOnly)
	}
	if row.EtimsNumber.Valid {
		data["etims_number"] = row.EtimsNumber.String
	}
	return true, s.invoiceEvent(ctx, tx, "invoice.issued", row, data)
}

// deliverCreditNote delivers a credit note, locked.
func (s *Service) deliverCreditNote(ctx context.Context, q *store.Queries, tx pgx.Tx, id uuid.UUID) (bool, error) {
	n, err := q.GetCreditNoteForDelivery(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if n.DeliveredAt.Valid || n.Status != "issued" {
		return false, nil
	}
	inv, err := q.GetInvoice(ctx, n.InvoiceID)
	if err != nil {
		return false, err
	}
	profile, err := q.GetBillingProfile(ctx, n.TenantID)
	if err != nil {
		return false, err
	}
	zone, cur, err := s.zoneAndCurrency(profile, inv.CountryCode, inv.Currency)
	if err != nil {
		return false, err
	}
	lines, err := q.ListCreditNoteLines(ctx, id)
	if err != nil {
		return false, err
	}
	in := pageInput{Kind: docCreditNote, Number: n.Number.String, Reference: inv.Number.String, IssuedAt: n.IssuedAt.Time, Zone: zone,
		Currency: inv.Currency, Exponent: cur.Exponent, Note: "Reason: " + n.Reason}
	for _, l := range lines {
		in.Lines = append(in.Lines, pageLine{Description: l.Description, Quantity: "1", NetMinor: l.NetMinor, TaxMinor: l.TaxMinor})
	}
	if err := s.fillParties(ctx, q, &in, inv.CountryCode, inv.BillTo, n.EtimsStatus.String, n.EtimsNumber.String,
		n.EtimsSignature.String, n.EtimsReceipt); err != nil {
		return false, err
	}
	key := fmt.Sprintf("credit-notes/%s/%s.pdf", n.TenantID, n.ID)
	pdf, err := s.renderAndStore(ctx, in, key)
	if err != nil {
		return false, err
	}
	if err := s.mailer.SendDocument(ctx, adapters.Delivery{To: profile.BillingEmail, BillingName: profile.BillingName, Kind: docCreditNote,
		Number: n.Number.String, Total: money.New(n.NetMinor+n.TaxMinor, cur).String(), PDF: pdf}); err != nil {
		return false, err
	}
	now := s.clock.Now().UTC()
	row, err := q.DeliverCreditNote(ctx, store.DeliverCreditNoteParams{ID: id, DeliveredAt: pgtype.Timestamptz{Time: now, Valid: true},
		PdfObjectKey: pgtype.Text{String: key, Valid: true}})
	if err != nil {
		return false, err
	}
	data := map[string]any{"tenant_id": row.TenantID, "environment": "live", "credit_note_id": row.ID, "number": row.Number.String,
		"invoice_id": inv.ID, "invoice_number": inv.Number.String, "currency": inv.Currency, "net_minor": row.NetMinor, "tax_minor": row.TaxMinor,
		"receivable_minor": row.ReceivableMinor, "wallet_credit_minor": row.WalletCreditMinor,
		"issued_at": row.IssuedAt.Time.UTC().Format(time.RFC3339), "etims_number": nil}
	if row.EtimsNumber.Valid {
		data["etims_number"] = row.EtimsNumber.String
	}
	eventID, err := ids.New()
	if err != nil {
		return false, err
	}
	env, err := events.New(eventID, "credit_note.issued", 1, row.TenantID, now, "", data)
	if err != nil {
		return false, err
	}
	return true, outbox.Write(ctx, tx, "credit_note", row.ID, env)
}

// zoneAndCurrency are the client's zone and the document's currency.
func (s *Service) zoneAndCurrency(profile store.BillingBillingProfile, country, currency string) (*time.Location, money.Currency, error) {
	zone, err := time.LoadLocation(profile.Timezone)
	if err != nil {
		return nil, money.Currency{}, fmt.Errorf("app: the client's time zone: %w", err)
	}
	cur := money.Currency{Code: currency, Exponent: 2}
	if p, ok := s.packs[country]; ok && p.Currency.Code == currency {
		cur = p.Currency
	}
	return zone, cur, nil
}

// fillParties sets the seller (VASPRO, with its KRA PIN from the eTIMS
// device), the buyer as billed, and KRA's stamp when it accepted the
// document.
func (s *Service) fillParties(ctx context.Context, q *store.Queries, in *pageInput, country string, billTo []byte,
	etimsStatus, etimsNumber, signature string, receipt []byte) error {
	in.Seller = docParty{Name: s.sellerName}
	var to struct {
		Name    string `json:"name"`
		TaxPin  string `json:"tax_pin"`
		Address string `json:"postal_address"`
	}
	if err := json.Unmarshal(billTo, &to); err != nil {
		return fmt.Errorf("app: the document's bill-to: %w", err)
	}
	in.BillTo = docParty{Name: to.Name, PIN: to.TaxPin, Address: to.Address}
	if etimsStatus != "accepted" {
		return nil
	}
	dev, err := q.GetEtimsDevice(ctx, country)
	if err != nil {
		return fmt.Errorf("app: the eTIMS device for an accepted document: %w", err)
	}
	in.Seller.PIN = dev.Tin
	var r adapters.ETIMSReceipt
	if err := json.Unmarshal(receipt, &r); err != nil {
		return fmt.Errorf("app: KRA's receipt: %w", err)
	}
	issued := r.IssuedAt // KRA's yyyyMMddHHmmss, its own local time
	if t, err := time.Parse("20060102150405", r.IssuedAt); err == nil {
		issued = t.Format(time.DateTime)
	}
	in.ETIMS = &etimsStamp{Number: etimsNumber, ControlUnit: r.SDCID, InternalData: r.InternalData, Signature: signature,
		IssuedAt: issued, ReceiptNo: r.ReceiptNo, VerifyURL: domain.ETIMSVerifyURL(dev.Tin, dev.BranchID, signature)}
	return nil
}

// renderAndStore makes the PDF and keeps it, sealed, under key (the same
// key on a retry, so a document has one PDF).
func (s *Service) renderAndStore(ctx context.Context, in pageInput, key string) ([]byte, error) {
	html, err := renderPage(in)
	if err != nil {
		return nil, err
	}
	pdf, err := s.pdf.Render(ctx, html)
	if err != nil {
		return nil, err
	}
	if err := s.documents.Put(ctx, key, pdf); err != nil {
		return nil, err
	}
	return pdf, nil
}

// DocumentPDF is a delivered invoice's or credit note's PDF (billing:read):
// not found until it has been delivered.
func (s *Service) DocumentPDF(ctx context.Context, user, tenant uuid.UUID, kind string, id uuid.UUID) ([]byte, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return nil, err
	}
	if s.documents == nil {
		return nil, fmt.Errorf("%w: no document storage", ErrNotFound)
	}
	var key pgtype.Text
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		switch kind {
		case docTypeInvoice:
			inv, err := q.GetInvoice(ctx, id)
			if err != nil {
				return err
			}
			key = inv.PdfObjectKey
			if !inv.DeliveredAt.Valid {
				key = pgtype.Text{}
			}
		case docTypeCreditNote:
			n, err := q.GetCreditNote(ctx, id)
			if err != nil {
				return err
			}
			key = n.PdfObjectKey
			if !n.DeliveredAt.Valid {
				key = pgtype.Text{}
			}
		default:
			return fmt.Errorf("%w: document type %q", ErrValidation, kind)
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !key.Valid) {
		return nil, fmt.Errorf("%w: %s %s", ErrNotFound, kind, id)
	}
	if err != nil {
		return nil, err
	}
	return s.documents.Get(ctx, key.String)
}
