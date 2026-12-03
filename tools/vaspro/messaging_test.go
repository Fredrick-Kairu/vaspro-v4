package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMessagingShadow: the CLI reads a v3 file and writes the summary and
// differences, exiting 3 while any difference is unexplained.
func TestMessagingShadow(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "v3.jsonl")
	rec := `{"outbox_id":"1","client_id":"42","recipients":"254700000001","network":"SAFARICOM","network_regex":1,"alert_type":"TRANSACTIONAL","message_pages":1,"short_code":"VASPRO","message":"Karibu","date_created":"2026-11-23 10:00:00","units":"1"}`
	if err := os.WriteFile(in, []byte(rec+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "report")
	if code := runMessaging([]string{"shadow", "-in", in, "-out", out, "-packs", "../../packs"}); code != 0 {
		t.Fatalf("exit %d for a matching record", code)
	}
	summary, err := os.ReadFile(filepath.Join(out, "summary.txt")) //nolint:gosec // G304: the test's own temp directory
	if err != nil || !strings.Contains(string(summary), "1 with no difference") {
		t.Fatalf("%s %v", summary, err)
	}
	diffs, err := os.ReadFile(filepath.Join(out, "differences.csv")) //nolint:gosec // G304: the test's own temp directory
	if err != nil || strings.Count(string(diffs), "\n") != 1 {
		t.Fatalf("differences: %q %v", diffs, err)
	}

	bad := strings.Replace(rec, `"network":"SAFARICOM"`, `"network":"TELKOM_KE"`, 1)
	if err := os.WriteFile(in, []byte(bad+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runMessaging([]string{"shadow", "-in", in, "-out", out, "-packs", "../../packs"}); code != 3 {
		t.Fatalf("exit %d with an unexplained difference", code)
	}
	for _, args := range [][]string{{"shadow"}, {"shadow", "-in", in}, {"other"}} {
		if code := runMessaging(args); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if code := runMessaging([]string{"shadow", "-in", filepath.Join(dir, "missing.jsonl"), "-out", out, "-packs", "../../packs"}); code != 1 {
		t.Errorf("a missing file: exit %d", code)
	}
}
