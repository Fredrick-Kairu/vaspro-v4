package domain

import (
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// Shadow mode (task 7.14, OQ-33): for a copy of v3's traffic, what v4
// would have decided about each message, compared with what v3 did,
// without storing, holding or sending anything.

// V3Record is one message v3 handed to the engine: its VASPRO_QUICK
// payload (findings §3.1) and what v3 charged, as the shadow run's input
// records it. The columns beyond the payload's are assumed until a v3
// traffic copy confirms them.
type V3Record struct {
	OutboxID     string `json:"outbox_id"`
	ClientID     string `json:"client_id"` // v3's client
	Recipients   string `json:"recipients"`
	Network      string `json:"network"`
	NetworkRegex int    `json:"network_regex"`
	AlertType    string `json:"alert_type"`
	MessagePages int    `json:"message_pages"`
	ShortCode    string `json:"short_code"`
	Message      string `json:"message"`
	CampaignID   string `json:"campaign_id"`
	DateCreated  string `json:"date_created"` // Y-m-d H:i:s, in v3's zone
	Units        string `json:"units"`        // what v3 charged; empty when not recorded
	Purpose      string `json:"purpose"`      // transactional or promotional; empty when not recorded
}

// ShadowInputs are the rules v4 decides with: the country pack's sender
// IDs, rate (tokens per segment) and promotional window, and the routes.
type ShadowInputs struct {
	Senders    []string
	Routes     routing.Table
	Rate       decimal.Decimal
	Window     SendWindow
	WindowZone *time.Location
	V3Zone     *time.Location // date_created's
}

// ShadowDifference is one decision v4 makes differently: the field, both
// values (never a number or text), and whether it's a difference v4 makes
// on purpose (Explained) with its category.
type ShadowDifference struct {
	Field, V3, V4, Category string
	Explained               bool
}

// ShadowResult is one record's comparison.
type ShadowResult struct {
	OutboxID    string
	ClientID    string
	Differences []ShadowDifference
	// NotCompared names what v4 decides but can't compare here: consent
	// and limits always (v3 clients' contacts and limits aren't in v4
	// yet), the window without a purpose, tokens without units.
	NotCompared []string
}

// Categories v4 differs in on purpose (OQ-33).
const (
	CategoryPagesByCharacters = "v3_pages_by_characters" // v3: ceil(characters / 160) (ADR 0014 point 19)
	CategoryUnitsFollowPages  = "v3_units_follow_pages"  // v3 charged its own pages
	CategoryPlaceholderRoute  = "placeholder_route"      // a network v4 has no route for yet (RTE-6001)
	CategorySenderNotInPack   = "sender_not_in_pack"     // v4 sends only the pack's sender IDs
)

// CompareShadow decides one v3 message as v4 would, with in's rules, and
// lists every difference. A number or text v4 refuses ends the
// comparison there: nothing further would be decided.
func CompareShadow(rec V3Record, in ShadowInputs) ShadowResult {
	res := ShadowResult{OutboxID: rec.OutboxID, ClientID: rec.ClientID, NotCompared: []string{"consent", "limits"}}
	if rec.Purpose == "" {
		res.NotCompared = append(res.NotCompared, "window")
	}
	if rec.Units == "" {
		res.NotCompared = append(res.NotCompared, "tokens")
	}
	diff := func(field, v3, v4, category string, explained bool) {
		res.Differences = append(res.Differences, ShadowDifference{Field: field, V3: v3, V4: v4, Category: category, Explained: explained})
	}

	rcpt, err := ParseRecipient(rec.Recipients)
	if err != nil {
		diff("check", "sent", "VAL-4020", "number", false)
		return res
	}
	if route, err := in.Routes.For(rcpt.Network); err != nil {
		diff("route", rec.Network, "RTE-6001", CategoryPlaceholderRoute, true)
	} else {
		if route.V3Network != rec.Network {
			diff("network", rec.Network, route.V3Network, "network", false)
		}
		if route.NetworkRegex != rec.NetworkRegex {
			diff("network_regex", strconv.Itoa(rec.NetworkRegex), strconv.Itoa(route.NetworkRegex), "network_regex", false)
		}
		if route.AlertType != rec.AlertType {
			diff("alert_type", rec.AlertType, route.AlertType, "alert_type", false)
		}
	}
	if _, err := SenderID(rec.ShortCode, in.Senders); err != nil {
		diff("check", rec.ShortCode, "RTE-6020", CategorySenderNotInPack, true)
	}
	_, segments, err := Segments(rec.Message)
	if err != nil {
		diff("check", "sent", "VAL-4027", "text", false)
		return res
	}

	byCharacters := (utf8.RuneCountInString(rec.Message) + 159) / 160
	pagesExplained := false
	if segments != rec.MessagePages {
		pagesExplained = rec.MessagePages == byCharacters
		category := "pages"
		if pagesExplained {
			category = CategoryPagesByCharacters
		}
		diff("pages", strconv.Itoa(rec.MessagePages), strconv.Itoa(segments), category, pagesExplained)
	}
	if rec.Units != "" {
		tokens := decimal.NewFromInt(int64(segments)).Mul(in.Rate)
		units, err := decimal.NewFromString(rec.Units)
		switch {
		case err != nil:
			diff("tokens", "unreadable", tokens.String(), "tokens", false)
		case !units.Equal(tokens):
			followsPages := pagesExplained && units.Equal(decimal.NewFromInt(int64(rec.MessagePages)).Mul(in.Rate))
			category := "tokens"
			if followsPages {
				category = CategoryUnitsFollowPages
			}
			diff("tokens", units.String(), tokens.String(), category, followsPages)
		}
	}
	if rec.Purpose == string(Promotional) {
		at, err := time.ParseInLocation("2006-01-02 15:04:05", rec.DateCreated, in.V3Zone)
		if err != nil {
			diff("window", "unreadable date", "", "window", false)
			return res
		}
		opening, inside, err := NextSendTime(in.Window, in.WindowZone, at)
		if err == nil && !inside {
			diff("window", "sent", "queued until "+opening.In(in.WindowZone).Format("15:04"), "window", false)
		}
	}
	return res
}
