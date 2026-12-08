package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// ErrETIMSUnavailable: KRA didn't answer, answered 5xx, or answered its
// unknown error (999): the submission is tried again (task 9.10a).
var ErrETIMSUnavailable = errors.New("adapters: eTIMS is unavailable")

// ETIMSRejected is KRA refusing a request, with its result code.
type ETIMSRejected struct {
	Code, Message string
}

func (e *ETIMSRejected) Error() string {
	return fmt.Sprintf("adapters: eTIMS refused it (%s): %s", e.Code, e.Message)
}

// ETIMSDevice is VASPRO's control unit: its TIN, branch, serial and
// KRA's communication key (sent as a header, never recorded).
type ETIMSDevice struct {
	TIN, BranchID, Serial, CMCKey string
}

// ETIMSDeviceInfo is what initialising a device gives back.
type ETIMSDeviceInfo struct {
	CMCKey, SDCID, MRCNo string
}

// ETIMSSale is an invoice (a sale) or a credit note (a refund of an
// earlier sale) as eTIMS takes it.
type ETIMSSale struct {
	InvoiceNo         int64
	Refund            bool
	OriginalInvoiceNo int64
	BuyerPIN          string // empty: a buyer with no PIN
	BuyerName         string
	ConfirmedAt       time.Time
	Lines             []domain.ETIMSLine
}

// ETIMSReceipt is KRA's receipt for a sale: printed on the document with
// its QR code (9.10b).
type ETIMSReceipt struct {
	ReceiptNo      int64  `json:"rcpt_no"`
	TotalReceiptNo int64  `json:"tot_rcpt_no"`
	InternalData   string `json:"intrl_data"`
	Signature      string `json:"rcpt_sign"`
	SDCID          string `json:"sdc_id"`
	MRCNo          string `json:"mrc_no"`
	IssuedAt       string `json:"vsdc_rcpt_pbct_date"`
}

// ETIMSResult is a submission: KRA's receipt when accepted, and the
// request and response as sent and received, for the record.
type ETIMSResult struct {
	Receipt  ETIMSReceipt
	Request  []byte
	Response []byte
}

// ETIMS is KRA's eTIMS for VASPRO's own invoices and credit notes.
type ETIMS interface {
	InitDevice(ctx context.Context, tin, branchID, serial string) (ETIMSDeviceInfo, error)
	SaveSale(ctx context.Context, dev ETIMSDevice, sale ETIMSSale) (ETIMSResult, error)
}

// OSCU is ETIMS over KRA's online sales control unit API (task 9.10a,
// OQ-45). Built from KRA's published OSCU specification: provisional
// until KRA's sandbox has accepted an invoice and a credit note (Phase
// 9's exit gate). Amounts are decimal numbers written from minor units,
// never floats; times are in the country's zone.
type OSCU struct {
	base string
	http *http.Client
	loc  *time.Location
}

// NewOSCU is the adapter for KRA's API at base.
func NewOSCU(base string, client *http.Client, loc *time.Location) *OSCU {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &OSCU{base: strings.TrimRight(base, "/"), http: client, loc: loc}
}

// oscuAnswer is KRA's envelope.
type oscuAnswer struct {
	ResultCd  string          `json:"resultCd"`
	ResultMsg string          `json:"resultMsg"`
	Data      json.RawMessage `json:"data"`
}

// transientCodes are KRA's result codes tried again (provisional).
var transientCodes = map[string]bool{"999": true}

func (o *OSCU) call(ctx context.Context, path string, headers map[string]string, body []byte) ([]byte, oscuAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, oscuAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := o.http.Do(req) //nolint:gosec // G704: KRA's API, from operator configuration
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, oscuAnswer{}, fmt.Errorf("%w: %v", ErrETIMSUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode >= 500 {
		return raw, oscuAnswer{}, fmt.Errorf("%w: KRA answered %d", ErrETIMSUnavailable, resp.StatusCode)
	}
	var ans oscuAnswer
	if err := json.Unmarshal(raw, &ans); err != nil || ans.ResultCd == "" {
		return raw, oscuAnswer{}, fmt.Errorf("%w: KRA's answer (%d) can't be read", ErrETIMSUnavailable, resp.StatusCode)
	}
	switch {
	case ans.ResultCd == "000":
		return raw, ans, nil
	case transientCodes[ans.ResultCd]:
		return raw, ans, fmt.Errorf("%w: %s %s", ErrETIMSUnavailable, ans.ResultCd, ans.ResultMsg)
	}
	return raw, ans, &ETIMSRejected{Code: ans.ResultCd, Message: ans.ResultMsg}
}

// InitDevice initialises VASPRO's device with KRA (selectInitOsdcInfo)
// and returns KRA's communication key.
func (o *OSCU) InitDevice(ctx context.Context, tin, branchID, serial string) (ETIMSDeviceInfo, error) {
	body, _ := json.Marshal(map[string]string{"tin": tin, "bhfId": branchID, "dvcSrlNo": serial})
	_, ans, err := o.call(ctx, "/selectInitOsdcInfo", nil, body)
	if err != nil {
		return ETIMSDeviceInfo{}, err
	}
	var d struct {
		Info struct {
			SDCID  string `json:"sdcId"`
			MRCNo  string `json:"mrcNo"`
			CMCKey string `json:"cmcKey"`
		} `json:"info"`
	}
	if err := json.Unmarshal(ans.Data, &d); err != nil || d.Info.CMCKey == "" {
		return ETIMSDeviceInfo{}, fmt.Errorf("%w: no communication key in KRA's answer", ErrETIMSUnavailable)
	}
	return ETIMSDeviceInfo{CMCKey: d.Info.CMCKey, SDCID: d.Info.SDCID, MRCNo: d.Info.MRCNo}, nil
}

// amount writes minor units as a 2-decimal JSON number.
func amount(minor int64) json.Number {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	return json.Number(fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100))
}

// taxRates are each tax type's rate as KRA's request states it.
var taxRates = map[string]json.Number{"A": "0", "B": "16", "C": "0", "D": "0", "E": "8"}

// SaveSale submits a sale or refund (saveTrnsSalesOsdc). The request is
// returned for the record even when KRA refuses or doesn't answer.
func (o *OSCU) SaveSale(ctx context.Context, dev ETIMSDevice, s ETIMSSale) (ETIMSResult, error) {
	local := s.ConfirmedAt.In(o.loc)
	rcpt := "S"
	if s.Refund {
		rcpt = "R"
	}
	taxbl, tax := map[string]int64{}, map[string]int64{}
	var total, totalTax int64
	items := make([]map[string]any, len(s.Lines))
	for i, l := range s.Lines {
		taxbl[l.TaxType] += l.TaxableMinor
		tax[l.TaxType] += l.TaxMinor
		total += l.TaxableMinor
		totalTax += l.TaxMinor
		items[i] = map[string]any{"itemSeq": l.Seq, "itemCd": l.ItemCode, "itemClsCd": l.ItemCode, "itemNm": l.Name, "pkgUnitCd": "NT",
			"pkg": 1, "qtyUnitCd": "U", "qty": 1, "prc": amount(l.TaxableMinor), "splyAmt": amount(l.TaxableMinor), "dcRt": 0, "dcAmt": amount(0),
			"taxTyCd": l.TaxType, "taxblAmt": amount(l.TaxableMinor), "taxAmt": amount(l.TaxMinor), "totAmt": amount(l.TaxableMinor)}
	}
	body := map[string]any{"tin": dev.TIN, "bhfId": dev.BranchID, "invcNo": s.InvoiceNo, "orgInvcNo": s.OriginalInvoiceNo,
		"custTin": s.BuyerPIN, "custNm": s.BuyerName, "salesTyCd": "N", "rcptTyCd": rcpt, "pmtTyCd": "07", "salesSttsCd": "02",
		"cfmDt": local.Format("20060102150405"), "salesDt": local.Format("20060102"), "totItemCnt": len(items),
		"totTaxblAmt": amount(total), "totTaxAmt": amount(totalTax), "totAmt": amount(total), "prchrAcptcYn": "N",
		"regrId": "vaspro", "regrNm": "VASPRO billing", "modrId": "vaspro", "modrNm": "VASPRO billing", "itemList": items,
		"receipt": map[string]any{"custTin": s.BuyerPIN, "trdeNm": s.BuyerName, "prchrAcptcYn": "N"}}
	if s.Refund {
		body["rfdDt"], body["rfdRsnCd"] = local.Format("20060102150405"), "06"
	}
	for _, tt := range []string{"A", "B", "C", "D", "E"} {
		body["taxblAmt"+tt], body["taxRt"+tt], body["taxAmt"+tt] = amount(taxbl[tt]), taxRates[tt], amount(tax[tt])
	}
	req, err := json.Marshal(body)
	if err != nil {
		return ETIMSResult{}, err
	}
	out := ETIMSResult{Request: req}
	raw, ans, err := o.call(ctx, "/saveTrnsSalesOsdc", map[string]string{"tin": dev.TIN, "bhfId": dev.BranchID, "cmcKey": dev.CMCKey}, req)
	out.Response = raw
	if err != nil {
		return out, err
	}
	var d struct {
		RcptNo           json.Number `json:"rcptNo"`
		TotRcptNo        json.Number `json:"totRcptNo"`
		IntrlData        string      `json:"intrlData"`
		RcptSign         string      `json:"rcptSign"`
		SdcID            string      `json:"sdcId"`
		MrcNo            string      `json:"mrcNo"`
		VsdcRcptPbctDate string      `json:"vsdcRcptPbctDate"`
	}
	if err := json.Unmarshal(ans.Data, &d); err != nil || d.RcptSign == "" {
		return out, fmt.Errorf("%w: KRA accepted it with no receipt", ErrETIMSUnavailable)
	}
	no, _ := strconv.ParseInt(d.RcptNo.String(), 10, 64)
	tot, _ := strconv.ParseInt(d.TotRcptNo.String(), 10, 64)
	out.Receipt = ETIMSReceipt{ReceiptNo: no, TotalReceiptNo: tot, InternalData: d.IntrlData, Signature: d.RcptSign, SDCID: d.SdcID,
		MRCNo: d.MrcNo, IssuedAt: d.VsdcRcptPbctDate}
	return out, nil
}
