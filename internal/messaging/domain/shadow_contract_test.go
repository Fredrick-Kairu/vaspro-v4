//go:build contract_provisional

package domain_test

import (
	"encoding/json"
	"testing"

	v3 "github.com/Fredrick-Kairu/vaspro-v4/internal/contract/v3"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

// TestShadow_ReadsV3QuickSample: the shadow run's input is v3's quick
// hand-off (task 7.14, OQ-33), so v3's captured VASPRO_QUICK message
// reads as a record and compares with v4's decisions. Its sender is v3's
// test sender, not one of the KE pack's: the one, explained, difference.
func TestShadow_ReadsV3QuickSample(t *testing.T) {
	s := v3.LoadJSON(t, "queues/vaspro_quick.message.json")
	var rec domain.V3Record
	if err := json.Unmarshal(s.Raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.OutboxID == "" || rec.Recipients == "" || rec.Network == "" || rec.MessagePages == 0 || rec.DateCreated == "" {
		t.Fatalf("the sample doesn't read as a record: %+v", rec)
	}
	got := domain.CompareShadow(rec, shadowInputs(t))
	if d := diffs(got); d != "check:sender_not_in_pack:true" {
		t.Fatalf("differences %q", d)
	}
}
