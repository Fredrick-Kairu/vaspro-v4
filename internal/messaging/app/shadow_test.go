package app_test

import (
	"bytes"
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

func TestRunShadow(t *testing.T) {
	routes, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	in := domain.ShadowInputs{Senders: []string{"VASPRO"}, Routes: routes, Rate: decimal.NewFromInt(1),
		Window: domain.SendWindow{Start: "08:00", End: "20:00"}, WindowZone: nairobi, V3Zone: nairobi}
	jsonl := strings.Join([]string{
		`{"outbox_id":"1","client_id":"42","recipients":"254700000001","network":"SAFARICOM","network_regex":1,"alert_type":"TRANSACTIONAL","message_pages":1,"short_code":"VASPRO","message":"Karibu","date_created":"2026-11-23 10:00:00","units":"1"}`,
		`{"outbox_id":"2","client_id":"42","recipients":"254700000002","network":"SAFARICOM","network_regex":1,"alert_type":"TRANSACTIONAL","message_pages":1,"short_code":"TESTSENDER","message":"` + strings.Repeat("ê", 71) + `","date_created":"2026-11-23 10:00:00","units":"1"}`,
		``,
		`not json`,
		`{"outbox_id":"3","client_id":"7","recipients":"254700000003","network":"TELKOM_KE","network_regex":1,"alert_type":"TRANSACTIONAL","message_pages":1,"short_code":"VASPRO","message":"Karibu","date_created":"2026-11-23 10:00:00","purpose":"promotional"}`,
	}, "\n")
	var out bytes.Buffer
	sum, err := app.RunShadow(strings.NewReader(jsonl), in, &out)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Records != 3 || sum.Unreadable != 1 || sum.Matching != 1 || sum.Explained != 3 || sum.Unexplained != 1 {
		t.Fatalf("%+v", sum)
	}
	if sum.NotCompared["tokens"] != 1 || sum.NotCompared["window"] != 2 || sum.NotCompared["consent"] != 3 {
		t.Fatalf("not compared %v", sum.NotCompared)
	}
	rows, err := csv.NewReader(&out).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"v3_outbox_id", "v3_client_id", "field", "v3", "v4", "category", "explained"},
		{"2", "42", "check", "TESTSENDER", "RTE-6020", "sender_not_in_pack", "true"},
		{"2", "42", "pages", "1", "2", "v3_pages_by_characters", "true"},
		{"2", "42", "tokens", "1", "2", "v3_units_follow_pages", "true"},
		{"3", "7", "network", "TELKOM_KE", "SAFARICOM", "network", "false"},
	}
	if len(rows) != len(want) {
		t.Fatalf("%v", rows)
	}
	for i := range want {
		if strings.Join(rows[i], ",") != strings.Join(want[i], ",") {
			t.Fatalf("row %d: %v, want %v", i, rows[i], want[i])
		}
	}
	if strings.Contains(out.String(), "2547") || strings.Contains(out.String(), "Karibu") {
		t.Fatal("a number or text in the report")
	}
	text := sum.String()
	for _, s := range []string{"3 records", "1 line unreadable", "1 with no difference", "sender_not_in_pack: 1", "network/network: 1", "consent: 3"} {
		if !strings.Contains(text, s) {
			t.Errorf("summary lacks %q:\n%s", s, text)
		}
	}
}
