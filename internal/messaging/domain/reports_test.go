package domain

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

func q(s string) url.Values {
	v, err := url.ParseQuery(s)
	if err != nil {
		panic(err)
	}
	return v
}

// TestKannelV3_Parse: v3's /v3/callback/create query (findings §5.1),
// the one source v4 reads now (OQ-28).
func TestKannelV3_Parse(t *testing.T) {
	p, ok := ParserFor("kannel_v3")
	if !ok {
		t.Fatal("no kannel_v3 parser")
	}
	if _, ok := ParserFor("safaricom_6d"); ok {
		t.Fatal("a 6D parser before its format is known")
	}
	cases := []struct {
		name  string
		query string
		want  Report
	}{
		{"delivered", "type=1&message_id=100000000000042&MSISDN=254700000003&dlrvalue=id%3AA1+sub%3A001+dlvrd%3A001+submit+date%3A2611231015+done+date%3A2611231016+stat%3ADELIVRD+err%3A000+text%3AHello",
			Report{Correlator: "100000000000042", Type: 1, Value: "id:A1 sub:001 dlvrd:001 submit date:2611231015 done date:2611231016 stat:DELIVRD err:000 text:Hello", Stat: "DELIVRD", Err: "000"}},
		{"failed", "type=2&message_id=100000000000042&dlrvalue=id%3AA1+stat%3AUNDELIV+err%3A001",
			Report{Correlator: "100000000000042", Type: 2, Value: "id:A1 stat:UNDELIV err:001", Stat: "UNDELIV", Err: "001"}},
		{"refused by the SMSC", "type=16&message_id=100000000000042&dlrvalue=NACK%2FREJECTED",
			Report{Correlator: "100000000000042", Type: 16, Value: "NACK/REJECTED"}},
		{"no correlator", "type=1&dlrvalue=stat%3ADELIVRD", Report{Type: 1, Value: "stat:DELIVRD", Stat: "DELIVRD"}},
		{"no dlrvalue", "type=8&message_id=5000000013", Report{Correlator: "5000000013", Type: 8}},
		{"spaces around the correlator", "type=1&message_id=+100000000000042+", Report{Correlator: "100000000000042", Type: 1}},
		{"text that looks like a stat", "type=2&message_id=1&dlrvalue=stat%3AUNDELIV+err%3A0B+text%3Astat%3ADELIVRD+err%3A000",
			Report{Correlator: "1", Type: 2, Value: "stat:UNDELIV err:0B text:stat:DELIVRD err:000", Stat: "UNDELIV", Err: "0B"}},
		{"only the message's text has a stat and err", "type=2&message_id=1&dlrvalue=id%3AX+text%3Ahi+stat%3ADELIVRD+err%3A000",
			Report{Correlator: "1", Type: 2, Value: "id:X text:hi stat:DELIVRD err:000"}},
		{"text: first", "type=2&message_id=1&dlrvalue=text%3Astat%3ADELIVRD+err%3A000", Report{Correlator: "1", Type: 2, Value: "text:stat:DELIVRD err:000"}},
		{"fields in another order", "type=2&message_id=1&dlrvalue=err%3A034+id%3AX+stat%3AREJECTD",
			Report{Correlator: "1", Type: 2, Value: "err:034 id:X stat:REJECTD", Stat: "REJECTD", Err: "034"}},
		{"key case ignored", "type=2&message_id=1&dlrvalue=Stat%3AUNDELIV+ERR%3A001", Report{Correlator: "1", Type: 2, Value: "Stat:UNDELIV ERR:001", Stat: "UNDELIV", Err: "001"}},
		{"a key inside a word isn't one", "type=2&message_id=1&dlrvalue=xstat%3ADELIVRD+myerr%3A9", Report{Correlator: "1", Type: 2, Value: "xstat:DELIVRD myerr:9"}},
		{"a stat with symbols kept out", "type=2&message_id=1&dlrvalue=stat%3AUN%3CDEL%3E+err%3A001", Report{Correlator: "1", Type: 2, Value: "stat:UN<DEL> err:001", Err: "001"}},
		{"a stat of 33 kept out", "type=2&message_id=1&dlrvalue=stat%3A" + strings.Repeat("S", 33), Report{Correlator: "1", Type: 2, Value: "stat:" + strings.Repeat("S", 33)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Parse(q(tc.query))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
	for name, query := range map[string]string{
		"no type":          "message_id=1&dlrvalue=stat%3ADELIVRD",
		"a type in words":  "type=delivered&message_id=1",
		"a negative type":  "type=-1&message_id=1",
		"a type too large": "type=99999999999&message_id=1",
		"two types":        "type=1&type=2&message_id=1",
		"two correlators":  "type=1&message_id=1&message_id=2",
		"a huge dlrvalue":  "type=1&message_id=1&dlrvalue=" + strings.Repeat("x", 4097),
	} {
		if _, err := p.Parse(q(query)); !errors.Is(err, ErrUnreadableReport) {
			t.Errorf("%s: %v, want ErrUnreadableReport", name, err)
		}
	}
}

// FuzzKannelV3 (ROADMAP 7.9): any query either parses or is refused as
// unreadable; never a panic, and what's read stays within its limits.
func FuzzKannelV3(f *testing.F) {
	for _, s := range []string{
		"type=1&message_id=100000000000042&dlrvalue=id%3AA+stat%3ADELIVRD+err%3A000+text%3Ax",
		"type=16&message_id=5000000013&dlrvalue=NACK%2FREJECTED",
		"type=2&dlrvalue=stat%3A+err%3A",
		"dlrvalue=stat:stat:stat:&type=4",
		"type=8&message_id=PRTAL%231234567890",
	} {
		f.Add(s)
	}
	p, _ := ParserFor("kannel_v3")
	f.Fuzz(func(t *testing.T, s string) {
		v, err := url.ParseQuery(s)
		if err != nil {
			return
		}
		r, err := p.Parse(v)
		if err != nil {
			if !errors.Is(err, ErrUnreadableReport) {
				t.Fatalf("%q: %v", s, err)
			}
			return
		}
		if r.Type < 0 || len(r.Value) > MaxReportValue || len(r.Stat) > 32 || len(r.Err) > 32 || len(r.Correlator) > 64 {
			t.Fatalf("%q: %+v", s, r)
		}
		if strings.ContainsAny(r.Stat+r.Err, " :") {
			t.Fatalf("%q: stat %q err %q", s, r.Stat, r.Err)
		}
	})
}

var rules = DLRRules{
	Reasons: []ReasonRule{
		{Stat: "UNDELIV", Code: "DLR-7003"},
		{Err: "001", Code: "DLR-7001"},
		{Network: "SAFARICOM", Err: "001", Code: "DLR-7020"},
		{Network: "SAFARICOM", Stat: "REJECTD", Code: "DLR-7099"},
		{Network: "SAFARICOM", Stat: "UNDELIV", Err: "069", Code: "DLR-7001"},
	},
	Permanent:          []PermanentRule{{Err: "0B"}, {Network: "AIRTEL_KE", Err: "045"}},
	BillUnknownFailure: true,
	Backoff:            []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 45 * time.Minute},
	MaxAttempts:        5,
}

// TestReasonFor: the entry naming the most of network, stat and err wins;
// on a tie, one naming err; none is DLR-7099.
func TestReasonFor(t *testing.T) {
	cases := []struct {
		name, network, stat, err, want string
	}{
		{"stat only", "AIRTEL_KE", "UNDELIV", "", "DLR-7003"},
		{"err only", "AIRTEL_KE", "", "001", "DLR-7001"},
		{"the operator's err before any err", "SAFARICOM", "", "001", "DLR-7020"},
		{"network, stat and err before two", "SAFARICOM", "UNDELIV", "069", "DLR-7001"},
		{"a tie of two: err wins over stat", "SAFARICOM", "REJECTD", "001", "DLR-7020"},
		{"stat ignoring case", "AIRTEL_KE", "undeliv", "", "DLR-7003"},
		{"another operator's entry not used", "TELKOM_KE", "REJECTD", "", "DLR-7099"},
		{"nothing matches", "AIRTEL_KE", "EXPIRED", "999", "DLR-7099"},
		{"nothing reported", "SAFARICOM", "", "", "DLR-7099"},
	}
	for _, tc := range cases {
		if got := rules.ReasonFor(tc.network, tc.stat, tc.err); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := (DLRRules{}).ReasonFor("SAFARICOM", "UNDELIV", "001"); got != "DLR-7099" {
		t.Errorf("an empty table (KE today): %s", got)
	}
}

// TestDecideReport: what one report does to its message (data model §11,
// OQ-28).
func TestDecideReport(t *testing.T) {
	now := time.Date(2026, 11, 24, 6, 0, 0, 0, time.UTC)
	sent := func(attempts int, accepted bool) MessageState {
		return MessageState{Status: StatusSent, Network: "SAFARICOM", HandoffAttempts: attempts, SMSCAccepted: accepted}
	}
	r := func(typ int, stat, err string) Report {
		return Report{Correlator: "1", Type: typ, Stat: stat, Err: err}
	}
	cases := []struct {
		name string
		m    MessageState
		r    Report
		want Decision
	}{
		{"delivered", sent(1, false), r(1, "DELIVRD", "000"), Decision{Effect: EffectDelivered, Billable: true}},
		{"delivered before the confirm is recorded", MessageState{Status: StatusAccepted, HandoffAttempts: 0}, r(1, "", ""), Decision{Effect: EffectDelivered, Billable: true}},
		{"delivered while waiting to be resubmitted", MessageState{Status: StatusAccepted, HandoffAttempts: 1, Waiting: true}, r(1, "", ""), Decision{Effect: EffectDelivered, Billable: true}},
		{"failed, reason mapped, not billable in the catalogue", sent(1, true), r(2, "UNDELIV", ""), Decision{Effect: EffectFailed, Reason: "DLR-7003"}},
		{"failed, reason unknown, after the SMSC accepted it: billable", sent(1, true), r(2, "EXPIRED", "999"), Decision{Effect: EffectFailed, Reason: "DLR-7099", Billable: true}},
		{"failed, reason unknown, never accepted: not billable", sent(1, false), r(2, "EXPIRED", "999"), Decision{Effect: EffectFailed, Reason: "DLR-7099"}},
		{"failed, reason unknown, the pack doesn't bill it", sent(1, true), r(2, "", ""), Decision{Effect: EffectFailed, Reason: "DLR-7099"}},
		{"buffered: sent", MessageState{Status: StatusAccepted}, r(4, "", ""), Decision{Effect: EffectSent}},
		{"buffered after sent: nothing", sent(1, false), r(4, "", ""), Decision{Effect: EffectNone}},
		{"accepted by the SMSC", sent(1, false), r(8, "", ""), Decision{Effect: EffectSMSCAccepted}},
		{"accepted by the SMSC before the confirm", MessageState{Status: StatusAccepted}, r(8, "", ""), Decision{Effect: EffectSMSCAccepted}},
		{"refused: handed off again after 1m", sent(1, false), r(16, "", ""), Decision{Effect: EffectResubmitted, NextHandoffAt: now.Add(time.Minute)}},
		{"refused on the 3rd attempt: 15m", sent(3, false), r(16, "", ""), Decision{Effect: EffectResubmitted, NextHandoffAt: now.Add(15 * time.Minute)}},
		{"refused on the 4th: 45m", sent(4, true), r(16, "", ""), Decision{Effect: EffectResubmitted, NextHandoffAt: now.Add(45 * time.Minute)}},
		{"refused on the last attempt: failed, never billable", sent(5, true), r(16, "", ""), Decision{Effect: EffectFailed, Reason: "DLR-7099"}},
		{"refused with a permanent err: failed at once", sent(1, true), r(16, "", "0B"), Decision{Effect: EffectFailed, Reason: "DLR-7099"}},
		{"refused with another operator's permanent err: retried", sent(1, false), r(16, "", "045"), Decision{Effect: EffectResubmitted, NextHandoffAt: now.Add(time.Minute)}},
		{"refused, its reason mapped once it gives up", sent(5, false), r(16, "", "001"), Decision{Effect: EffectFailed, Reason: "DLR-7020"}},
		{"refused while already waiting: nothing", MessageState{Status: StatusAccepted, HandoffAttempts: 1, Waiting: true}, r(16, "", ""), Decision{Effect: EffectNone}},
		{"refused before the confirm is recorded: nothing", MessageState{Status: StatusAccepted}, r(16, "", ""), Decision{Effect: EffectNone}},
		{"an unknown type", sent(1, false), r(32, "", ""), Decision{Effect: EffectNone}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := rules
			if strings.Contains(tc.name, "doesn't bill") {
				rr.BillUnknownFailure = false
			}
			if got := DecideReport(tc.m, tc.r, rr, now); got != tc.want {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
	// A final status is sticky: no report changes it (OQ-28).
	for _, s := range []Status{StatusDelivered, StatusFailed, StatusExpired, StatusRejected} {
		for _, typ := range []int{1, 2, 4, 8, 16} {
			if got := DecideReport(MessageState{Status: s, HandoffAttempts: 1}, r(typ, "", ""), rules, now); got != (Decision{Effect: EffectNone}) {
				t.Errorf("%s then type %d: %+v", s, typ, got)
			}
		}
	}
	// v3's bugs (findings §5.3) aren't repeated: 2, 4, 8 and 16 are never delivered.
	for _, typ := range []int{2, 4, 8, 16} {
		if got := DecideReport(sent(1, false), r(typ, "DELIVRD", "000"), rules, now); got.Effect == EffectDelivered {
			t.Errorf("type %d delivered", typ)
		}
	}
}

// TestDLRToken: the path token is an HMAC of the source under the key;
// another key, source or any change is refused.
func TestDLRToken(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	tok := DLRToken(key, "kannel_v3")
	if !ValidDLRToken(key, "kannel_v3", tok) {
		t.Fatal("round trip refused")
	}
	if len(tok) != 64 || strings.ToLower(tok) != tok {
		t.Fatalf("token %q", tok)
	}
	for name, ok := range map[string]bool{
		"another source": ValidDLRToken(key, "safaricom_6d", tok),
		"another key":    ValidDLRToken([]byte("fedcba9876543210fedcba9876543210"), "kannel_v3", tok),
		"upper case":     ValidDLRToken(key, "kannel_v3", strings.ToUpper(tok)),
		"empty":          ValidDLRToken(key, "kannel_v3", ""),
		"truncated":      ValidDLRToken(key, "kannel_v3", tok[:63]),
		"not hex":        ValidDLRToken(key, "kannel_v3", strings.Repeat("z", 64)),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
	for i := range tok {
		c := byte('0')
		if tok[i] == '0' {
			c = '1'
		}
		if ValidDLRToken(key, "kannel_v3", tok[:i]+string(c)+tok[i+1:]) {
			t.Fatalf("a change at %d accepted", i)
		}
	}
}
