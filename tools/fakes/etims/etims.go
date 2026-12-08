// Package etims fakes KRA's eTIMS online sales control unit (OSCU) API
// for tests (task 9.10a): a real HTTP server answering device
// initialisation (selectInitOsdcInfo) and sales (saveTrnsSalesOsdc) as
// KRA's OSCU specification describes them, with its headers (tin, bhfId,
// cmcKey), result codes and receipts. Built from the specification, not
// a captured exchange: provisional until KRA's sandbox is.
package etims

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"time"
)

// Outcome is a scripted answer to the next sale.
type Outcome struct {
	// Code and Message: a rejection, KRA's result code and message.
	Code, Message string
	// Status answers with an HTTP status instead (503: KRA down), with
	// Body when given.
	Status int
	Body   string
	// Delay holds the answer back (a timeout).
	Delay time.Duration
}

type sale struct {
	body    []byte
	receipt map[string]any
	refund  bool
}

// Fake is one taxpayer branch's control unit.
type Fake struct {
	server           *httptest.Server
	mu               sync.Mutex
	tin, bhf, serial string
	cmcKey           string
	sales            map[int64]*sale
	receipts         int64
	script           []Outcome
	Received         []map[string]any
	Inits            int
	clock            func() time.Time
}

// SetClock dates receipts by now (default the real clock), so a test's
// documents are the same every run.
func (f *Fake) SetClock(now func() time.Time) { f.mu.Lock(); f.clock = now; f.mu.Unlock() }

// now is called with the lock held.
func (f *Fake) now() time.Time {
	if f.clock != nil {
		return f.clock()
	}
	return time.Now()
}

// New is a control unit for VASPRO's TIN, branch and device serial.
func New(tin, branch, serial string) *Fake {
	f := &Fake{tin: tin, bhf: branch, serial: serial, cmcKey: "fake-cmc-key-" + serial, sales: map[int64]*sale{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /selectInitOsdcInfo", f.init)
	mux.HandleFunc("POST /saveTrnsSalesOsdc", f.save)
	f.server = httptest.NewServer(mux)
	return f
}

// URL is the API's base URL.
func (f *Fake) URL() string { return f.server.URL }

// Close stops the server.
func (f *Fake) Close() { f.server.Close() }

// CMCKey is the communication key the device was given.
func (f *Fake) CMCKey() string { return f.cmcKey }

// Next scripts the next sales' answers, in order.
func (f *Fake) Next(o ...Outcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = append(f.script, o...)
}

// Sales is how many distinct sales were accepted.
func (f *Fake) Sales() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sales)
}

func reply(w http.ResponseWriter, code, msg string, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"resultCd": code, "resultMsg": msg, "resultDt": time.Now().UTC().Format("20060102150405"), "data": data})
}

func (f *Fake) init(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Tin, BhfID, DvcSrlNo string
	}
	var raw map[string]string
	_ = json.NewDecoder(r.Body).Decode(&raw)
	in.Tin, in.BhfID, in.DvcSrlNo = raw["tin"], raw["bhfId"], raw["dvcSrlNo"]
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.Tin != f.tin || in.BhfID != f.bhf || in.DvcSrlNo != f.serial {
		reply(w, "901", "It is not valid device", nil)
		return
	}
	f.Inits++
	reply(w, "000", "It is succeeded", map[string]any{"info": map[string]any{"tin": f.tin, "bhfId": f.bhf, "dvcId": f.serial,
		"sdcId": "KRACU0100000001", "mrcNo": "WIS00000001", "cmcKey": f.cmcKey}})
}

// num reads a JSON number as minor units of a 2-decimal amount.
func num(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := n.String()
	whole, frac := s, ""
	if i := bytes.IndexByte([]byte(s), '.'); i >= 0 {
		whole, frac = s[:i], s[i+1:]
	}
	if len(frac) > 2 {
		return 0, false
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	fr, _ := strconv.ParseInt((frac + "00")[:2], 10, 64)
	return w*100 + fr, true
}

func (f *Fake) save(w http.ResponseWriter, r *http.Request) {
	body := new(bytes.Buffer)
	_, _ = body.ReadFrom(r.Body)
	f.mu.Lock()
	var o *Outcome
	if len(f.script) > 0 {
		o = &f.script[0]
		f.script = f.script[1:]
	}
	f.mu.Unlock()
	if o != nil && o.Delay > 0 {
		time.Sleep(o.Delay)
	}
	if o != nil && o.Status != 0 {
		w.WriteHeader(o.Status)
		_, _ = w.Write([]byte(o.Body))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("tin") != f.tin || r.Header.Get("bhfId") != f.bhf || r.Header.Get("cmcKey") != f.cmcKey {
		reply(w, "901", "It is not valid device", nil)
		return
	}
	dec := json.NewDecoder(bytes.NewReader(body.Bytes()))
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil {
		reply(w, "899", "Invalid request", nil)
		return
	}
	f.Received = append(f.Received, in)
	if o != nil && o.Code != "" {
		reply(w, o.Code, o.Message, nil)
		return
	}
	no, _ := strconv.ParseInt(fmt.Sprint(in["invcNo"]), 10, 64)
	if no <= 0 || in["tin"] != f.tin || in["bhfId"] != f.bhf {
		reply(w, "899", "invcNo, tin or bhfId is not valid", nil)
		return
	}
	if prev, ok := f.sales[no]; ok {
		if bytes.Equal(prev.body, body.Bytes()) {
			reply(w, "000", "It is succeeded", prev.receipt)
			return
		}
		reply(w, "924", "The invoice number is already used", nil)
		return
	}
	refund := in["rcptTyCd"] == "R"
	switch {
	case in["rcptTyCd"] != "S" && !refund:
		reply(w, "899", "rcptTyCd is not valid", nil)
		return
	case refund:
		org, _ := strconv.ParseInt(fmt.Sprint(in["orgInvcNo"]), 10, 64)
		if s, ok := f.sales[org]; !ok || s.refund {
			reply(w, "922", "The original invoice doesn't exist", nil)
			return
		}
	}
	if msg := checkTotals(in); msg != "" {
		reply(w, "899", msg, nil)
		return
	}
	f.receipts++
	receipt := map[string]any{"rcptNo": f.receipts, "intrlData": fmt.Sprintf("FAKEINTRL%010d", f.receipts),
		"rcptSign": fmt.Sprintf("FAKESIGN%010d", f.receipts), "totRcptNo": f.receipts,
		"vsdcRcptPbctDate": f.now().UTC().Format("20060102150405"), "sdcId": "KRACU0100000001", "mrcNo": "WIS00000001"}
	f.sales[no] = &sale{body: body.Bytes(), receipt: receipt, refund: refund}
	reply(w, "000", "It is succeeded", receipt)
}

// checkTotals checks the sale adds up: each item's total is its taxable
// amount; each tax type's taxable amount and tax are its items'; the
// totals are their sums.
func checkTotals(in map[string]any) string {
	items, _ := in["itemList"].([]any)
	if len(items) == 0 || fmt.Sprint(in["totItemCnt"]) != strconv.Itoa(len(items)) {
		return "itemList or totItemCnt is not valid"
	}
	taxbl, tax := map[string]int64{}, map[string]int64{}
	var tot int64
	for _, it := range items {
		m, _ := it.(map[string]any)
		tt, _ := m["taxTyCd"].(string)
		tb, ok1 := num(m["taxblAmt"])
		ta, ok2 := num(m["taxAmt"])
		ta2, ok3 := num(m["totAmt"])
		if !ok1 || !ok2 || !ok3 || ta2 != tb || m["itemCd"] == "" || tt == "" {
			return "an item is not valid"
		}
		taxbl[tt] += tb
		tax[tt] += ta
		tot += ta2
	}
	var totTax int64
	for _, tt := range []string{"A", "B", "C", "D", "E"} {
		tb, _ := num(in["taxblAmt"+tt])
		ta, _ := num(in["taxAmt"+tt])
		if tb != taxbl[tt] || ta != tax[tt] {
			return "taxblAmt" + tt + " or taxAmt" + tt + " doesn't add up"
		}
		totTax += ta
	}
	if t, _ := num(in["totAmt"]); t != tot {
		return "totAmt doesn't add up"
	}
	if t, _ := num(in["totTaxAmt"]); t != totTax {
		return "totTaxAmt doesn't add up"
	}
	return ""
}
