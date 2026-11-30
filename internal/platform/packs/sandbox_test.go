package packs_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

const (
	realSandboxSchemaPath = "../../../packs/sandbox.schema.json"
	realKESandboxPath     = "../../../packs/ke/sandbox.yaml"
)

// TestSandbox_KE: KE's reserved test numbers and what each does
// (ROADMAP §8.4, task 7.4): the sandbox and the fakes use this table.
func TestSandbox_KE(t *testing.T) {
	s, err := packs.LoadSandbox(realSandboxSchemaPath, realKESandboxPath)
	if err != nil {
		t.Fatal(err)
	}
	if s.CountryCode != "KE" {
		t.Fatalf("country %q", s.CountryCode)
	}
	cases := map[string]packs.SandboxNumber{
		"+254700000001": {Outcome: "delivered"},
		"+254700000049": {Outcome: "delivered"},
		"+254700000050": {Outcome: "absent_subscriber"},
		"+254700000065": {Outcome: "unknown_number"},
		"+254700000070": {Outcome: "rejected"},
		"+254700000085": {Outcome: "delivered", DelaySeconds: 60},
		"+254700000099": {Outcome: "no_report"},
	}
	for number, want := range cases {
		got, ok := s.Lookup(number)
		if !ok || got != want {
			t.Errorf("Lookup(%s) = %+v, %v; want %+v", number, got, ok, want)
		}
	}
	for _, outside := range []string{"+254700000000", "+254700000100", "+254712000001", "254700000001", "", "+0254700000050", "+", "+-254700000050"} {
		if got, ok := s.Lookup(outside); ok {
			t.Errorf("Lookup(%q) = %+v: not a reserved number", outside, got)
		}
	}
	covered := 0
	for i := 1; i <= 99; i++ {
		if _, ok := s.Lookup("+2547000000" + twoDigits(i)); ok {
			covered++
		}
	}
	if covered != 99 {
		t.Fatalf("%d of 99 reserved numbers have an outcome", covered)
	}
	if s.DailyCap != 1000 {
		t.Fatalf("daily cap %d", s.DailyCap)
	}
	for outcome, want := range map[string]packs.SandboxFailure{
		"absent_subscriber": {Stat: "UNDELIV", Err: "001", Code: "DLR-7003"},
		"unknown_number":    {Stat: "UNDELIV", Err: "002", Code: "DLR-7001"},
		"rejected":          {Stat: "REJECTD", Err: "088"},
	} {
		if got, ok := s.Failure(outcome); !ok || got != want {
			t.Errorf("Failure(%s) = %+v, %v; want %+v", outcome, got, ok, want)
		}
	}
	if _, ok := s.Failure("delivered"); ok {
		t.Error("a delivered number has a failure")
	}
}

func twoDigits(i int) string { return fmt.Sprintf("%02d", i) }

func TestSandbox_Refusals(t *testing.T) {
	schema := readFile(t, realSandboxSchemaPath)
	base := string(readFile(t, realKESandboxPath))
	if _, err := packs.ParseSandbox(schema, []byte(base)); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string][2]string{
		"an unknown outcome":        {"outcome: absent_subscriber", "outcome: busy"},
		"ranges overlapping":        {`from: "+254700000050"`, `from: "+254700000049"`},
		"a range backwards":         {`to: "+254700000059"`, `to: "+254700000049"`},
		"not E.164":                 {`from: "+254700000050"`, `from: "0700000050"`},
		"a delay on a non-delivery": {"outcome: absent_subscriber", "outcome: absent_subscriber\n    delay_seconds: 5"},
		"a negative delay":          {"delay_seconds: 60", "delay_seconds: -1"},
		"another length in a range": {"    outcome: no_report\n", "    outcome: no_report\n  - from: \"+254700000100\"\n    to: \"+2547000001000\"\n    outcome: delivered\n"},
		"no daily cap":              {"daily_cap: 1000\n", ""},
		"a daily cap of 0":          {"daily_cap: 1000", "daily_cap: 0"},
		"a failure with no stat":    {"    stat: UNDELIV\n    err: \"001\"", "    err: \"001\""},
		"a failure for delivered":   {"  rejected:", "  delivered:\n    stat: DELIVRD\n    err: \"000\"\n  rejected:"},
		"a code that isn't DLR-":    {"code: DLR-7003", "code: RTE-6001"},
		"a failure missing":         {"  unknown_number:\n    stat: UNDELIV\n    err: \"002\"\n    code: DLR-7001\n", ""},
	} {
		changed := strings.Replace(base, bad[0], bad[1], 1)
		if changed == base {
			t.Fatalf("%s: KE's sandbox has no %q", name, bad[0])
		}
		if _, err := packs.ParseSandbox(schema, []byte(changed)); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}
