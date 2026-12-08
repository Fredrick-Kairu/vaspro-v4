//go:build integration && etims_sandbox

package adapters_test

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// TestETIMSSandbox runs the OSCU adapter against KRA's eTIMS sandbox
// (task 9.10a; Phase 9's exit gate: KRA's sandbox accepts an invoice and
// a credit note). It runs nightly (.github/workflows/etims-nightly.yml),
// never on a PR, and skips until the KRA_SANDBOX_* secrets exist.
func TestETIMSSandbox(t *testing.T) {
	tin, serial, item := os.Getenv("KRA_SANDBOX_TIN"), os.Getenv("KRA_SANDBOX_SERIAL"), os.Getenv("KRA_SANDBOX_ITEM_CODE")
	if tin == "" || serial == "" || item == "" {
		t.Skip("KRA_SANDBOX_TIN, _SERIAL or _ITEM_CODE not set")
	}
	base := os.Getenv("KRA_SANDBOX_BASE_URL")
	if base == "" {
		base = "https://etims-api-sbx.kra.go.ke/etims-api"
	}
	branch := os.Getenv("KRA_SANDBOX_BRANCH")
	if branch == "" {
		branch = "00"
	}
	nbo, _ := time.LoadLocation("Africa/Nairobi")
	o := adapters.NewOSCU(base, &http.Client{Timeout: 60 * time.Second}, nbo)
	ctx := context.Background()
	info, err := o.InitDevice(ctx, tin, branch, serial)
	if err != nil {
		t.Fatalf("initialising: %v", err)
	}
	dev := adapters.ETIMSDevice{TIN: tin, BranchID: branch, Serial: serial, CMCKey: info.CMCKey}
	no := time.Now().Unix()
	invoice := adapters.ETIMSSale{InvoiceNo: no, BuyerName: "VASPRO sandbox check", ConfirmedAt: time.Now(), Lines: []domain.ETIMSLine{
		{Seq: 1, ItemCode: item, Name: "Sandbox check", TaxType: "B", TaxableMinor: 11600, TaxMinor: 1600}}}
	res, err := o.SaveSale(ctx, dev, invoice)
	if err != nil {
		t.Fatalf("the invoice: %v\nrequest %s\nresponse %s", err, res.Request, res.Response)
	}
	t.Logf("invoice %d: receipt %d, signature %s", no, res.Receipt.ReceiptNo, res.Receipt.Signature)
	credit := invoice
	credit.InvoiceNo, credit.Refund, credit.OriginalInvoiceNo = no+1, true, no
	res, err = o.SaveSale(ctx, dev, credit)
	if err != nil {
		t.Fatalf("the credit note: %v\nrequest %s\nresponse %s", err, res.Request, res.Response)
	}
	t.Logf("credit note %d: receipt %d", no+1, res.Receipt.ReceiptNo)
}
