package domain_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

func shadowInputs(t *testing.T) domain.ShadowInputs {
	t.Helper()
	routes, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	return domain.ShadowInputs{
		Senders: []string{"VASPRO"}, Routes: routes, Rate: decimal.NewFromInt(1),
		Window: domain.SendWindow{Start: "08:00", End: "20:00"}, WindowZone: nairobi, V3Zone: nairobi,
	}
}

// v3Quick is a v3 quick hand-off v4 would make the same way.
func v3Quick() domain.V3Record {
	return domain.V3Record{
		OutboxID: "5000000001", ClientID: "42", Recipients: "254700000001", Network: "SAFARICOM", NetworkRegex: 1,
		AlertType: "TRANSACTIONAL", MessagePages: 1, ShortCode: "VASPRO", Message: "Your order 4471 is on its way.",
		DateCreated: "2026-11-23 10:15:00", Units: "1",
	}
}

// diffs is a result as "field:category:explained", sorted.
func diffs(r domain.ShadowResult) string {
	var out []string
	for _, d := range r.Differences {
		out = append(out, fmt.Sprintf("%s:%s:%v", d.Field, d.Category, d.Explained))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestCompareShadow(t *testing.T) {
	in := shadowInputs(t)
	long := strings.Repeat("a", 160) + "€" // 161 characters: GSM-7, 162 septets, 2 segments either way
	ucs := strings.Repeat("ê", 71)         // UCS-2: 2 segments; v3 counted 1 page
	cases := []struct {
		name   string
		change func(*domain.V3Record)
		want   string
	}{
		{"the same decisions", func(*domain.V3Record) {}, ""},
		{"v3's pages by characters", func(r *domain.V3Record) { r.Message, r.MessagePages, r.Units = ucs, 1, "1" }, "pages:v3_pages_by_characters:true tokens:v3_units_follow_pages:true"},
		{"pages agreeing on a long GSM-7 text", func(r *domain.V3Record) { r.Message, r.MessagePages, r.Units = long, 2, "2" }, ""},
		{"pages that don't follow either rule", func(r *domain.V3Record) { r.MessagePages, r.Units = 3, "3" }, "pages:pages:false tokens:tokens:false"},
		{"units that don't follow v3's pages", func(r *domain.V3Record) { r.Units = "2" }, "tokens:tokens:false"},
		{"no units recorded", func(r *domain.V3Record) { r.Units = "" }, ""},
		{"a placeholder network v4 doesn't route yet", func(r *domain.V3Record) {
			r.Recipients, r.Network, r.NetworkRegex, r.AlertType = "254733000001", "AIRTEL_KE", 2, "TRANSACTIONAL"
		}, "route:placeholder_route:true"},
		{"another network", func(r *domain.V3Record) { r.Network = "TELKOM_KE" }, "network:network:false"},
		{"another network_regex", func(r *domain.V3Record) { r.NetworkRegex = 3 }, "network_regex:network_regex:false"},
		{"another alert type", func(r *domain.V3Record) { r.AlertType = "INTERNATIONAL" }, "alert_type:alert_type:false"},
		{"a sender not in the pack", func(r *domain.V3Record) { r.ShortCode = "TESTSENDER" }, "check:sender_not_in_pack:true"},
		{"a number v4 refuses", func(r *domain.V3Record) { r.Recipients = "12345" }, "check:number:false"},
		{"an empty text", func(r *domain.V3Record) { r.Message = "" }, "check:text:false"},
		{"promotional outside the window", func(r *domain.V3Record) { r.Purpose, r.DateCreated = "promotional", "2026-11-23 21:15:00" }, "window:window:false"},
		{"promotional inside it", func(r *domain.V3Record) { r.Purpose = "promotional" }, ""},
		{"transactional at night", func(r *domain.V3Record) { r.Purpose, r.DateCreated = "transactional", "2026-11-23 23:59:00" }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := v3Quick()
			c.change(&rec)
			got := domain.CompareShadow(rec, in)
			if d := diffs(got); d != c.want {
				t.Fatalf("got  %q\nwant %q", d, c.want)
			}
			if got.OutboxID != rec.OutboxID {
				t.Fatalf("outbox %q", got.OutboxID)
			}
			if !strings.Contains(strings.Join(got.NotCompared, ","), "consent") || !strings.Contains(strings.Join(got.NotCompared, ","), "limits") {
				t.Fatalf("not compared: %v", got.NotCompared)
			}
			for _, d := range got.Differences {
				if strings.Contains(d.V3+d.V4, "2547") || strings.Contains(d.V3+d.V4, "order") {
					t.Fatalf("a number or text in %+v", d)
				}
			}
		})
	}
}
