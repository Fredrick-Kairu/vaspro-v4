package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/etims"
)

const testTIN = "P051234567X"

func newOSCU(t *testing.T, timeout time.Duration) (*adapters.OSCU, *etims.Fake, adapters.ETIMSDevice) {
	t.Helper()
	fake := etims.New(testTIN, "00", "VASPRO-OSCU-1")
	t.Cleanup(fake.Close)
	nbo, _ := time.LoadLocation("Africa/Nairobi")
	o := adapters.NewOSCU(fake.URL(), &http.Client{Timeout: timeout}, nbo)
	info, err := o.InitDevice(context.Background(), testTIN, "00", "VASPRO-OSCU-1")
	if err != nil || info.CMCKey == "" || info.SDCID == "" {
		t.Fatalf("init %+v, %v", info, err)
	}
	return o, fake, adapters.ETIMSDevice{TIN: testTIN, BranchID: "00", Serial: "VASPRO-OSCU-1", CMCKey: info.CMCKey}
}

func sale(no int64) adapters.ETIMSSale {
	return adapters.ETIMSSale{InvoiceNo: no, BuyerPIN: "P000111222Z", BuyerName: "Example Ltd",
		ConfirmedAt: time.Date(2026, 12, 7, 21, 30, 0, 0, time.UTC), Lines: []domain.ETIMSLine{
			{Seq: 1, ItemCode: "KE2NTX0000001", Name: "*384*7# rental, December", TaxType: "B", TaxableMinor: 116000, TaxMinor: 16000},
			{Seq: 2, ItemCode: "KE2NTX0000002", Name: "Gold plan", TaxType: "B", TaxableMinor: 5800, TaxMinor: 800},
		}}
}

// TestOSCU_Sales: sales and refunds as KRA's OSCU specification has
// them (task 9.10a, provisional): the device's headers, amounts as
// decimal numbers, totals per tax type, times in Nairobi; KRA's receipt
// read back; a repeat of the same sale answered with its receipt.
func TestOSCU_Sales(t *testing.T) {
	ctx := context.Background()
	o, fake, dev := newOSCU(t, 5*time.Second)

	res, err := o.SaveSale(ctx, dev, sale(1))
	if err != nil || res.Receipt.ReceiptNo != 1 || res.Receipt.Signature == "" || res.Receipt.InternalData == "" || res.Receipt.SDCID == "" ||
		res.Receipt.IssuedAt == "" {
		t.Fatalf("sale %+v, %v", res, err)
	}
	in := fake.Received[len(fake.Received)-1]
	items, _ := in["itemList"].([]any)
	first, _ := items[0].(map[string]any)
	for field, want := range map[string]any{"tin": testTIN, "bhfId": "00", "invcNo": json.Number("1"), "rcptTyCd": "S", "salesTyCd": "N",
		"custTin": "P000111222Z", "custNm": "Example Ltd", "salesDt": "20261208", "cfmDt": "20261208003000", "totItemCnt": json.Number("2"),
		"taxblAmtB": json.Number("1218.00"), "taxAmtB": json.Number("168.00"), "taxRtB": json.Number("16"), "taxblAmtA": json.Number("0.00"),
		"totTaxblAmt": json.Number("1218.00"), "totTaxAmt": json.Number("168.00"), "totAmt": json.Number("1218.00")} {
		if in[field] != want {
			t.Errorf("%s: %v, want %v", field, in[field], want)
		}
	}
	for field, want := range map[string]any{"itemSeq": json.Number("1"), "itemCd": "KE2NTX0000001", "itemNm": "*384*7# rental, December",
		"qty": json.Number("1"), "prc": json.Number("1160.00"), "splyAmt": json.Number("1160.00"), "taxTyCd": "B",
		"taxblAmt": json.Number("1160.00"), "taxAmt": json.Number("160.00"), "totAmt": json.Number("1160.00")} {
		if first[field] != want {
			t.Errorf("item %s: %v, want %v", field, first[field], want)
		}
	}
	if strings.Contains(string(res.Request), dev.CMCKey) || !strings.Contains(string(res.Request), `"invcNo":1`) || len(res.Response) == 0 {
		t.Fatalf("the recorded request %s", res.Request)
	}

	again, err := o.SaveSale(ctx, dev, sale(1))
	if err != nil || again.Receipt != res.Receipt || fake.Sales() != 1 {
		t.Fatalf("the same sale again: %+v, %v", again, err)
	}

	refund := sale(2)
	refund.Refund, refund.OriginalInvoiceNo = true, 1
	refund.Lines = refund.Lines[:1]
	if _, err := o.SaveSale(ctx, dev, refund); err != nil {
		t.Fatalf("the refund: %v", err)
	}
	r := fake.Received[len(fake.Received)-1]
	if r["rcptTyCd"] != "R" || r["orgInvcNo"] != json.Number("1") || r["rfdRsnCd"] == "" || r["rfdDt"] == "" {
		t.Fatalf("refund %v", r)
	}
	bad := sale(3)
	bad.Refund, bad.OriginalInvoiceNo = true, 99
	var rej *adapters.ETIMSRejected
	if _, err := o.SaveSale(ctx, dev, bad); !errors.As(err, &rej) || rej.Code != "922" {
		t.Fatalf("a refund of nothing: %v", err)
	}
	changed := sale(1)
	changed.Lines = changed.Lines[:1]
	if _, err := o.SaveSale(ctx, dev, changed); !errors.As(err, &rej) || rej.Code != "924" {
		t.Fatalf("another sale under a used number: %v", err)
	}
}

// TestOSCU_Failures: KRA refusing is a rejection with its code; KRA down,
// slow or answering 999 is unavailable, to be tried again; a device KRA
// doesn't know can't be initialised.
func TestOSCU_Failures(t *testing.T) {
	ctx := context.Background()
	o, fake, dev := newOSCU(t, 300*time.Millisecond)
	fake.Next(etims.Outcome{Code: "910", Message: "Request parameter error"})
	var rej *adapters.ETIMSRejected
	res, err := o.SaveSale(ctx, dev, sale(1))
	if !errors.As(err, &rej) || rej.Code != "910" || rej.Message != "Request parameter error" || len(res.Request) == 0 || len(res.Response) == 0 {
		t.Fatalf("rejected: %+v, %v", res, err)
	}
	for name, o2 := range map[string]etims.Outcome{
		"down": {Status: http.StatusServiceUnavailable},
		// A 5xx is KRA down, whatever its body says.
		"down, answering a refusal": {Status: http.StatusBadGateway, Body: `{"resultCd":"910","resultMsg":"Request parameter error"}`},
		"too slow":                  {Delay: time.Second},
		"999":                       {Code: "999", Message: "An unknown error"},
	} {
		fake.Next(o2)
		if res, err := o.SaveSale(ctx, dev, sale(5)); !errors.Is(err, adapters.ErrETIMSUnavailable) || len(res.Request) == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	wrong := dev
	wrong.CMCKey = "not-the-key"
	if _, err := o.SaveSale(ctx, wrong, sale(6)); !errors.As(err, &rej) || rej.Code != "901" {
		t.Fatalf("a wrong key: %v", err)
	}
	if _, err := o.InitDevice(ctx, testTIN, "00", "ANOTHER"); !errors.As(err, &rej) || rej.Code != "901" {
		t.Fatalf("an unknown device: %v", err)
	}
}
