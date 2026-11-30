//go:build contract_provisional

package domain_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	v3 "github.com/Fredrick-Kairu/vaspro-v4/internal/contract/v3"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

// The v4 mapping's source of truth is test/contract/v3/dlr/
// expected-status-mapping.json (ADR 0014, recommendation 5). It also
// records what each v3 handler stored, so v3's bugs (findings §5.3) are
// checked as things v4 must not do.

const mappingFile = "dlr/expected-status-mapping.json"

// v3Meaning is what a v3 outbox_dlr status says happened (findings §5.2).
// 200 is a stray value with no meaning, so it has no entry.
var v3Meaning = map[int]domain.DLRStatus{
	2001: domain.DLRFailed,
	2002: domain.DLRDelivered,
}

var v3Recorded = regexp.MustCompile(`^([0-9]+)( \(BUG\))?$`)

type mappingRow struct {
	kannelType int
	v4         domain.DLRStatus
	v3         map[string]v3Record // handler → what it stored
}

type v3Record struct {
	code int
	bug  bool
}

func loadMapping(t *testing.T) []mappingRow {
	t.Helper()
	s := v3.LoadJSON(t, mappingFile)
	var doc struct {
		KannelType map[string]map[string]any `json:"kannel_type"`
	}
	if err := json.Unmarshal(s.Raw, &doc); err != nil {
		t.Fatalf("%s: %v", mappingFile, err)
	}
	if len(doc.KannelType) == 0 {
		t.Fatalf("%s has no kannel_type rows", mappingFile)
	}
	var rows []mappingRow
	for typ, fields := range doc.KannelType {
		n, err := strconv.Atoi(typ)
		if err != nil {
			t.Fatalf("%s: type %q isn't a number", mappingFile, typ)
		}
		row := mappingRow{kannelType: n, v3: map[string]v3Record{}}
		for k, v := range fields {
			if k == "v4" {
				s, ok := v.(string)
				if !ok {
					t.Fatalf("%s: type %d: v4 is %T, want a string", mappingFile, n, v)
				}
				row.v4 = domain.DLRStatus(s)
				continue
			}
			text := strings.TrimSuffix(fmt.Sprint(v), ".0")
			m := v3Recorded.FindStringSubmatch(text)
			if m == nil {
				t.Fatalf("%s: type %d: %s = %q isn't \"<code>\" or \"<code> (BUG)\"", mappingFile, n, k, text)
			}
			code, _ := strconv.Atoi(m[1])
			row.v3[k] = v3Record{code: code, bug: m[2] != ""}
		}
		if row.v4 == "" {
			t.Fatalf("%s: type %d has no v4 status", mappingFile, n)
		}
		rows = append(rows, row)
	}
	return rows
}

// TestMapKannelDLR_MatchesTheMapping: each Kannel type gives the v4
// status the mapping file names, whatever the SMSC's text says.
func TestMapKannelDLR_MatchesTheMapping(t *testing.T) {
	texts := []string{
		"",
		"id:ABCDEF0001 sub:001 dlvrd:001 submit date:2611231015 done date:2611231016 stat:DELIVRD err:000 text:x",
		"id:ABCDEF0003 sub:001 dlvrd:000 submit date:2611231015 done date:2611231016 stat:UNDELIV err:001 text:x",
		"NACK/REJECTED",
	}
	for _, row := range loadMapping(t) {
		for _, text := range texts {
			t.Run(fmt.Sprintf("type %d, dlrvalue %.20q", row.kannelType, text), func(t *testing.T) {
				if got := domain.MapKannelDLR(row.kannelType, text); got != row.v4 {
					t.Fatalf("MapKannelDLR(%d, %q) = %s, want %s", row.kannelType, text, got, row.v4)
				}
			})
		}
	}
}

// TestMapKannelDLR_DoesNotRepeatV3Bugs: where a v3 handler recorded the
// wrong outcome, v4 must give a different one. Where v3 was right, v4
// agrees, which checks the file's own v3 columns.
func TestMapKannelDLR_DoesNotRepeatV3Bugs(t *testing.T) {
	bugs := 0
	for _, row := range loadMapping(t) {
		for handler, rec := range row.v3 {
			name := fmt.Sprintf("type %d in %s: v3 stored %d", row.kannelType, handler, rec.code)
			t.Run(name, func(t *testing.T) {
				got := domain.MapKannelDLR(row.kannelType, "")
				meaning, known := v3Meaning[rec.code]
				switch {
				case rec.bug && known:
					if got == meaning {
						t.Fatalf("v4 gives %s, which is v3's bug", got)
					}
				case rec.bug:
					// 200 means nothing; v4 must still give a real outcome.
					if got == domain.DLRUnknown {
						t.Fatalf("v4 gives %s for a type Kannel defines", got)
					}
				case known && got != meaning:
					t.Fatalf("v3 was right (%s) but v4 gives %s", meaning, got)
				}
			})
			if rec.bug {
				bugs++
			}
		}
	}
	if bugs == 0 {
		t.Fatalf("%s marks no v3 bug: the negative tests test nothing", mappingFile)
	}
}

// TestMapKannelDLR_Samples: each Kannel DLR sample, read as v4's endpoint
// will read it, maps to the mapping file's status for its type.
func TestMapKannelDLR_Samples(t *testing.T) {
	want := map[int]domain.DLRStatus{}
	for _, row := range loadMapping(t) {
		want[row.kannelType] = row.v4
	}
	samples := []struct {
		file string
		typ  int
	}{
		{"dlr/v3_callback_create.delivered.query.txt", 1},
		{"dlr/v3_callback_create.failed-type2.query.txt", 2},
		{"dlr/v3_callback_create.rejected.query.txt", 16},
		{"dlr/kannel_dlr.delivered.query.txt", 1},
	}
	for _, s := range samples {
		t.Run(s.file, func(t *testing.T) {
			r := v3.LoadRequest(t, s.file)
			typ, err := strconv.Atoi(r.Query.Get("type"))
			if err != nil || typ != s.typ {
				t.Fatalf("type = %q, want %d", r.Query.Get("type"), s.typ)
			}
			if _, err := domain.ParseCorrelator(r.Query.Get("message_id")); err != nil {
				t.Fatalf("message_id %q: %v", r.Query.Get("message_id"), err)
			}
			if got := domain.MapKannelDLR(typ, r.Query.Get("dlrvalue")); got != want[typ] {
				t.Fatalf("MapKannelDLR = %s, want %s", got, want[typ])
			}
		})
	}
}

// TestKannelV3Parser_Samples (task 7.9): the kannel_v3 parser reads each
// sample's type, correlator, stat and err as the samples carry them, and
// a sample's own dlrvalue decides nothing the type doesn't.
func TestKannelV3Parser_Samples(t *testing.T) {
	p, ok := domain.ParserFor("kannel_v3")
	if !ok {
		t.Fatal("no kannel_v3 parser")
	}
	samples := []struct {
		file      string
		typ       int
		stat, err string
	}{
		{"dlr/v3_callback_create.delivered.query.txt", 1, "DELIVRD", "000"},
		{"dlr/v3_callback_create.failed-type2.query.txt", 2, "UNDELIV", "001"},
		{"dlr/v3_callback_create.rejected.query.txt", 16, "", ""},
		{"dlr/kannel_dlr.delivered.query.txt", 1, "DELIVRD", "000"},
	}
	for _, s := range samples {
		t.Run(s.file, func(t *testing.T) {
			r := v3.LoadRequest(t, s.file)
			got, err := p.Parse(r.Query)
			if err != nil {
				t.Fatal(err)
			}
			if got.Type != s.typ || got.Stat != s.stat || got.Err != s.err || got.Correlator != r.Query.Get("message_id") || got.Value != r.Query.Get("dlrvalue") {
				t.Fatalf("parsed %+v", got)
			}
			if _, err := domain.ParseCorrelator(got.Correlator); err != nil {
				t.Fatalf("correlator %q: %v", got.Correlator, err)
			}
		})
	}
}
