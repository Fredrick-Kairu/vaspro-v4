package adapters

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// QueueName is a v3 queue's base name. The broker's names add suffixes,
// as v3's utils/Queue.php does (findings §2).
type QueueName string

// The queues v4 publishes to (ADR 0014). Never VASPRO_BULK_COMPOSE, whose
// consumer reads v3's contact tables; nor NESTED, OUTBOXTEST or DLR.
const (
	QueueQuick     QueueName = "VASPRO_QUICK"
	QueueQuick1    QueueName = "VASPRO_QUICK_1"
	QueueQuick2    QueueName = "VASPRO_QUICK_2"
	QueueQuick3    QueueName = "VASPRO_QUICK_3"
	QueueQuick5    QueueName = "VASPRO_QUICK_5"
	QueueQuick6    QueueName = "VASPRO_QUICK_6" // Ghana
	QueueQuick7    QueueName = "VASPRO_QUICK_7" // network_regex 2
	QueueOutboxAPI QueueName = "VASPRO_OUTBOX_API"
)

// AllowedQueues is every queue v4 may publish to.
func AllowedQueues() []QueueName {
	return []QueueName{QueueQuick, QueueQuick1, QueueQuick2, QueueQuick3, QueueQuick5, QueueQuick6, QueueQuick7, QueueOutboxAPI}
}

func allowed(q QueueName) bool {
	for _, a := range AllowedQueues() {
		if a == q {
			return true
		}
	}
	return false
}

// Queue is the queue's name on the broker.
func (q QueueName) Queue() string { return string(q) + "_QUEUE" }

// Exchange is the direct exchange published to.
func (q QueueName) Exchange() string { return string(q) + "_EXCHANGE" }

// RoutingKey is the key published with.
func (q QueueName) RoutingKey() string { return string(q) + "_ROUTE" }

// quickSlots is v3's rand(0,5) spread: 1, 2, 3 and 5 chose the numbered
// queue, 0 and 4 the base one (findings §2.1). v4 indexes it by the
// correlator mod 6, so a retry of a message goes to the same queue.
var quickSlots = [6]QueueName{QueueQuick, QueueQuick1, QueueQuick2, QueueQuick3, QueueQuick, QueueQuick5}

// ghanaNetwork is the network v3 sent on VASPRO_QUICK_6.
const ghanaNetwork = "GHANA_TRX"

// QuickQueueFor chooses a single send's queue (ADR 0014, recommendation
// 2): _6 for Ghana, _7 when network_regex is 2, otherwise v3's spread.
func QuickQueueFor(c domain.Correlator, network string, networkRegex int) QueueName {
	switch {
	case network == ghanaNetwork:
		return QueueQuick6
	case networkRegex == 2:
		return QueueQuick7
	default:
		return quickSlots[c.Int64()%6]
	}
}

// QuickHandOff is one message for the VASPRO_QUICK family (findings
// §3.1). Its network's routing fields (network_regex, gateway,
// alert_type) come from the routing table, never from the caller.
type QuickHandOff struct {
	Correlator domain.Correlator
	// CampaignID is v3's campaign_id: 0 when there's none.
	CampaignID int64
	// Pages is the segment count (task 7.3), sent as message_pages.
	Pages int
	// SMSID is v3's caller tag, sms-id (v3: the PHP function's name,
	// e.g. QUICKSENDVERIFICATION).
	SMSID     string
	Network   msisdn.Network // from the number's prefix (internal/msisdn)
	Recipient string         // E.164, sent without the +
	SenderID  string         // sent as short_code
	Text      string
	CreatedAt time.Time
	// Sandbox marks a sandbox credential's message: the engine refuses it,
	// and only the simulator takes it (task 7.13).
	Sandbox bool
}

// BatchItem is one message in a VASPRO_OUTBOX_API batch (findings §3.2).
type BatchItem struct {
	Correlator domain.Correlator
	Recipient  string // E.164, sent without the +
	Network    msisdn.Network
	Text       string
	SenderID   string
	SendAt     time.Time
	// Sandbox marks a sandbox credential's message: the engine refuses it,
	// and only the simulator takes it (task 7.13).
	Sandbox bool
}

// v3AuthToken is the constant v3 sends as auth_token: not a secret
// (findings §3.1).
const v3AuthToken = "auth_token_api" //nolint:gosec // G101: a fixed value v3 sends, not a credential (findings §3.1)

// v3Time is PHP's Y-m-d H:i:s.
const v3Time = "2006-01-02 15:04:05"

// quickPayload's field order is v3's (MessagingController.php 2981–2995).
type quickPayload struct {
	CampaignID   string `json:"campaign_id"`
	MessagePages int    `json:"message_pages"`
	SMSID        string `json:"sms-id"`
	NetworkRegex int    `json:"network_regex"`
	Network      string `json:"network"`
	AlertType    string `json:"alert_type"`
	Recipients   string `json:"recipients"`
	OutboxID     string `json:"outbox_id"`
	ShortCode    string `json:"short_code"`
	Gateway      int    `json:"gateway"`
	Message      string `json:"message"`
	DateCreated  string `json:"date_created"`
	DLRURL       string `json:"dlr_url"`
	AuthToken    string `json:"auth_token"`
}

type outboxItem struct {
	Correlator string `json:"correlator"`
	MSISDN     string `json:"msisdn"`
	Network    string `json:"network"`
	Message    string `json:"message"`
	ShortCode  string `json:"short_code"`
	SendTime   string `json:"send_time"`
}

func quickBody(h QuickHandOff, route routing.Route, dlrURL string, loc *time.Location) ([]byte, error) {
	number, err := checkMessage(h.Correlator, h.Recipient, h.Network, h.Text, h.SenderID)
	if err != nil {
		return nil, err
	}
	switch {
	case h.Pages < 1:
		return nil, fmt.Errorf("%w: %s has no pages", ErrInvalidHandOff, h.Correlator)
	case h.SMSID == "":
		return nil, fmt.Errorf("%w: %s has no sms-id", ErrInvalidHandOff, h.Correlator)
	case route.NetworkRegex < 1 || route.AlertType == "" || route.V3Network == "":
		return nil, fmt.Errorf("%w: %s's route is incomplete", ErrInvalidHandOff, h.Correlator)
	case h.CreatedAt.IsZero():
		return nil, fmt.Errorf("%w: %s has no creation time", ErrInvalidHandOff, h.Correlator)
	case h.CampaignID < 0:
		return nil, fmt.Errorf("%w: %s has a negative campaign ID", ErrInvalidHandOff, h.Correlator)
	}
	return phpJSON(quickPayload{
		CampaignID:   strconv.FormatInt(h.CampaignID, 10),
		MessagePages: h.Pages,
		SMSID:        h.SMSID,
		NetworkRegex: route.NetworkRegex,
		Network:      route.V3Network,
		AlertType:    route.AlertType,
		Recipients:   number,
		OutboxID:     h.Correlator.String(),
		ShortCode:    h.SenderID,
		Gateway:      route.NetworkRegex,
		Message:      h.Text,
		DateCreated:  h.CreatedAt.In(loc).Format(v3Time),
		DLRURL:       dlrURL,
		AuthToken:    v3AuthToken,
	})
}

// outboxAPIBody builds v3's object: campaignId, then the items under "0",
// "1", … in order (a PHP array with a string key and numeric keys).
func outboxAPIBody(campaignID int64, items []BatchItem, routes routing.Table, loc *time.Location) ([]byte, error) {
	if campaignID < 0 {
		return nil, fmt.Errorf("%w: a negative campaign ID", ErrInvalidHandOff)
	}
	var b bytes.Buffer
	b.WriteString(`{"campaignId":`)
	b.WriteString(strconv.FormatInt(campaignID, 10))
	for i, it := range items {
		number, err := checkMessage(it.Correlator, it.Recipient, it.Network, it.Text, it.SenderID)
		if err != nil {
			return nil, err
		}
		route, err := routes.For(it.Network)
		if err != nil {
			return nil, fmt.Errorf("sms engine: %s: %w", it.Correlator, err)
		}
		if it.SendAt.IsZero() {
			return nil, fmt.Errorf("%w: %s has no send time", ErrInvalidHandOff, it.Correlator)
		}
		item, err := phpJSON(outboxItem{
			Correlator: it.Correlator.String(),
			MSISDN:     number,
			Network:    route.V3Network,
			Message:    it.Text,
			ShortCode:  it.SenderID,
			SendTime:   it.SendAt.In(loc).Format(v3Time),
		})
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, `,"%d":`, i)
		b.Write(item)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// checkMessage checks what every hand-off carries and returns the number
// as v3 sends it: digits, no +. Errors name the correlator only.
func checkMessage(c domain.Correlator, recipient string, network msisdn.Network, text, sender string) (string, error) {
	switch {
	case c.Int64() == 0 || c.Legacy():
		return "", fmt.Errorf("%w: not a v4 correlator", ErrInvalidHandOff)
	case !e164.MatchString(recipient):
		return "", fmt.Errorf("%w: %s's number isn't E.164", ErrInvalidHandOff, c)
	case network == "", sender == "":
		return "", fmt.Errorf("%w: %s has no network or sender ID", ErrInvalidHandOff, c)
	case text == "" || !utf8.ValidString(text):
		return "", fmt.Errorf("%w: %s's text is empty or not UTF-8", ErrInvalidHandOff, c)
	}
	return recipient[1:], nil
}

// phpJSON encodes v as PHP's json_encode does with its default flags,
// which is how v3 built every body (findings §2): compact, "/" escaped as
// "\/", every non-ASCII character as \uXXXX (UTF-16, so an emoji is a
// surrogate pair), and <, > and & left alone.
func phpJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	in := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	// '/' and non-ASCII only occur inside strings in JSON text, so they
	// can be rewritten without parsing.
	out := make([]byte, 0, len(in)+len(in)/8)
	for i := 0; i < len(in); {
		r, size := utf8.DecodeRune(in[i:])
		switch {
		case r == '/':
			out = append(out, '\\', '/')
		case r >= utf8.RuneSelf:
			if r1, r2 := utf16.EncodeRune(r); r1 != utf8.RuneError {
				out = fmt.Appendf(out, `\u%04x\u%04x`, r1, r2)
			} else {
				out = fmt.Appendf(out, `\u%04x`, r)
			}
		default:
			out = append(out, in[i])
		}
		i += size
	}
	return out, nil
}
