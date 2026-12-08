package app

import (
	"bytes"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"time"

	"rsc.io/qr"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// A document's page (task 9.10b): one self-contained HTML page, styles
// inline and the QR code a data URI, which Gotenberg turns into the PDF.

//go:embed templates/document.html
var templateFS embed.FS

var documentTemplate = template.Must(template.ParseFS(templateFS, "templates/document.html"))

// docParty is the seller or the buyer.
type docParty struct {
	Name, PIN, Address string
}

// docLine is one row of the table, amounts already formatted.
type docLine struct {
	No                        int
	Description, Period       string
	Quantity, Net, Tax, Total string
}

// docETIMS is KRA's stamp: its number, receipt and signature, and the QR
// code of the verification link.
type docETIMS struct {
	Number, ControlUnit, InternalData, Signature, IssuedAt string
	ReceiptNo                                              int64
	QR                                                     template.URL
}

// documentPage is everything the template shows.
type documentPage struct {
	Title, Number, Reference string
	IssuedOn, DueOn, Period  string
	Seller, BillTo           docParty
	Currency                 string
	Lines                    []docLine
	Subtotal, Tax, Total     string
	Paid, Credited, Owed     string
	ETIMS                    *docETIMS
	Note                     string
}

// pageLine is a line's amounts in minor units.
type pageLine struct {
	Description, Period, Quantity string
	NetMinor, TaxMinor            int64
}

// pageInput is a document's content before formatting.
type pageInput struct {
	Kind, Number, Reference  string
	IssuedAt, DueAt          time.Time // DueAt zero: none shown
	PeriodStart, PeriodEnd   time.Time // zero: none shown
	Zone                     *time.Location
	Seller, BillTo           docParty
	Currency                 string
	Exponent                 int
	Lines                    []pageLine
	PaidMinor, CreditedMinor int64
	ShowBalance              bool
	ETIMS                    *etimsStamp
	Note                     string
}

// etimsStamp is KRA's receipt as the page needs it.
type etimsStamp struct {
	Number, ControlUnit, InternalData, Signature, IssuedAt string
	ReceiptNo                                              int64
	VerifyURL                                              string
}

// renderPage writes a document's HTML.
func renderPage(in pageInput) ([]byte, error) {
	amount := func(m int64) string { return domain.FormatAmount(m, in.Exponent) }
	page := documentPage{Title: domain.DocumentTitle(in.Kind, in.ETIMS != nil), Number: in.Number, Reference: in.Reference,
		IssuedOn: in.IssuedAt.In(in.Zone).Format(time.DateOnly), Seller: in.Seller, BillTo: in.BillTo, Currency: in.Currency, Note: in.Note}
	if !in.DueAt.IsZero() {
		page.DueOn = in.DueAt.In(in.Zone).Format(time.DateOnly)
	}
	page.Period = periodText(in.PeriodStart, in.PeriodEnd)
	var net, tax int64
	for i, l := range in.Lines {
		net, tax = net+l.NetMinor, tax+l.TaxMinor
		page.Lines = append(page.Lines, docLine{No: i + 1, Description: l.Description, Period: l.Period, Quantity: l.Quantity,
			Net: amount(l.NetMinor), Tax: amount(l.TaxMinor), Total: amount(l.NetMinor + l.TaxMinor)})
	}
	page.Subtotal, page.Tax, page.Total = amount(net), amount(tax), amount(net+tax)
	if in.ShowBalance {
		if in.PaidMinor != 0 {
			page.Paid = amount(in.PaidMinor)
		}
		if in.CreditedMinor != 0 {
			page.Credited = amount(in.CreditedMinor)
		}
		page.Owed = amount(net + tax - in.PaidMinor - in.CreditedMinor)
	}
	if e := in.ETIMS; e != nil {
		code, err := qr.Encode(e.VerifyURL, qr.M)
		if err != nil {
			return nil, fmt.Errorf("app: the eTIMS QR code: %w", err)
		}
		code.Scale = 4
		page.ETIMS = &docETIMS{Number: e.Number, ControlUnit: e.ControlUnit, InternalData: e.InternalData, Signature: e.Signature,
			IssuedAt: e.IssuedAt, ReceiptNo: e.ReceiptNo,
			QR: template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()))} //nolint:gosec // G203: a PNG we encoded
	}
	var b bytes.Buffer
	if err := documentTemplate.Execute(&b, page); err != nil {
		return nil, fmt.Errorf("app: a document's page: %w", err)
	}
	return b.Bytes(), nil
}

// periodText shows a half-open period [start, end) as its first and last
// days; none when either is missing.
func periodText(start, end time.Time) string {
	if start.IsZero() || end.IsZero() {
		return ""
	}
	return start.Format(time.DateOnly) + " to " + end.AddDate(0, 0, -1).Format(time.DateOnly)
}
