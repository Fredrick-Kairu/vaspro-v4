package adapters

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// GatewayRequest is one request from a USSD gateway in the engine's terms
// (task 11.2, data model §14): a step, or the gateway's notice that a
// session is over.
type GatewayRequest struct {
	SessionID string
	// Code is as dialled, e.g. *309*12#.
	Code string
	// MSISDN is digits only, the country code first.
	MSISDN string
	// Network is the pack's network; empty when the gateway's code for it
	// isn't in the pack, which the caller answers as unavailable.
	Network        string
	GatewayNetwork string
	// Text is the gateway's text as sent; Gateway.Input reads the step's
	// input from it.
	Text string
	// Ended marks the end notice; EndEvent is how the session ended, or
	// empty when the app's own END had ended it.
	Ended    bool
	EndEvent domain.Event
}

// Answer is v4's answer to a step: a screen, and whether the session
// continues.
type Answer struct {
	Continue bool
	Screen   string
}

// ErrMalformed: the request can't be read as the gateway's.
var ErrMalformed = errors.New("ussd: the gateway's request can't be read")

// Gateway is one USSD gateway's format. Today it's the VASPRO USSD
// gateway's (OQ-59); per-operator adapters implement it too if v4 ever
// replaces that gateway.
type Gateway interface {
	Name() string
	// Parse reads a request; ErrMalformed when it can't.
	Parse(r *http.Request) (GatewayRequest, error)
	// Input is the user's input in text, given the text of the step
	// answered before (empty after the start); repeat when text is that
	// step again (the gateway's retry).
	Input(prev, text string) (input string, repeat bool, err error)
	// Write sends an answer to a step.
	Write(w http.ResponseWriter, a Answer) error
	// Ack answers an end notice.
	Ack(w http.ResponseWriter)
	// Rewrite is a step's body as sent, with only its text replaced: a
	// forward node's request (task 11.4). ErrMalformed when it can't.
	Rewrite(body []byte, text string) ([]byte, error)
}

// NewGateway is the named gateway's adapter, with its network codes from
// the pack.
func NewGateway(name string, u *packs.USSD) (Gateway, error) {
	if u == nil {
		return nil, errors.New("ussd: the country has no USSD block")
	}
	if _, ok := u.Gateways[name]; !ok {
		return nil, fmt.Errorf("ussd: the pack lists no gateway %q", name)
	}
	switch name {
	case vasproName:
		return &vasproGateway{pack: u}, nil
	}
	return nil, fmt.Errorf("ussd: no adapter for gateway %q", name)
}

const vasproName = "vaspro"

// vasproGateway is the VASPRO USSD gateway, PROVISIONAL: assumed to send
// Africa's Talking's USSD shape (form fields, text as every input so far
// joined by *, an end notice with a status) and to take CON/END answers,
// until OQ-60's captures (test/contract/v3/MANIFEST.md).
type vasproGateway struct{ pack *packs.USSD }

// maxGatewayBody caps a request's body: a step is a few hundred bytes.
const maxGatewayBody = 8 << 10

var (
	sessionIDPattern = regexp.MustCompile(`^[\x21-\x7e]{1,100}$`)
	codePattern      = regexp.MustCompile(`^\*[0-9]{1,10}(\*[0-9]{1,10}){0,5}#$`)
	msisdnPattern    = regexp.MustCompile(`^\+?([0-9]{9,15})$`)
	networkPattern   = regexp.MustCompile(`^[0-9A-Za-z_-]{1,20}$`)
)

// vasproEndStatuses: the end notice's status to how it ended. Africa's
// Talking's Incomplete doesn't tell the user's cancel from a timeout (OQ-60
// asks); it's read as the cancel.
var vasproEndStatuses = map[string]domain.Event{
	"Success":    "",
	"Incomplete": domain.EventUserCancel,
	"Failed":     domain.EventNetworkEnd,
}

func (g *vasproGateway) Name() string { return vasproName }

func (g *vasproGateway) Parse(r *http.Request) (GatewayRequest, error) {
	form, err := readForm(r)
	if err != nil {
		return GatewayRequest{}, err
	}
	one := func(name string) (string, bool) {
		v, ok := form[name]
		if !ok || len(v) != 1 {
			return "", false
		}
		return v[0], true
	}
	var req GatewayRequest
	var ok bool
	if req.SessionID, ok = one("sessionId"); !ok || !sessionIDPattern.MatchString(req.SessionID) {
		return GatewayRequest{}, fmt.Errorf("%w: sessionId", ErrMalformed)
	}
	if req.Code, ok = one("serviceCode"); !ok || !codePattern.MatchString(req.Code) {
		return GatewayRequest{}, fmt.Errorf("%w: serviceCode", ErrMalformed)
	}
	number, _ := one("phoneNumber")
	m := msisdnPattern.FindStringSubmatch(number)
	if m == nil {
		return GatewayRequest{}, fmt.Errorf("%w: phoneNumber", ErrMalformed)
	}
	req.MSISDN = m[1]
	if req.GatewayNetwork, ok = one("networkCode"); !ok || !networkPattern.MatchString(req.GatewayNetwork) {
		return GatewayRequest{}, fmt.Errorf("%w: networkCode", ErrMalformed)
	}
	req.Network, _ = g.pack.GatewayNetwork(vasproName, req.GatewayNetwork)

	if _, notice := form["status"]; notice {
		status, _ := one("status")
		ev, known := vasproEndStatuses[status]
		if !known {
			return GatewayRequest{}, fmt.Errorf("%w: end status %q", ErrMalformed, status)
		}
		req.Ended, req.EndEvent = true, ev
		return req, nil
	}
	if req.Text, ok = one("text"); !ok {
		return GatewayRequest{}, fmt.Errorf("%w: text", ErrMalformed)
	}
	return req, nil
}

// readForm reads a form body only (never the query), within the cap.
func readForm(r *http.Request) (url.Values, error) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" {
		return nil, fmt.Errorf("%w: not a form", ErrMalformed)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxGatewayBody+1))
	if err != nil {
		return nil, fmt.Errorf("ussd: reading the gateway's request: %w", err)
	}
	if len(b) > maxGatewayBody {
		return nil, fmt.Errorf("%w: body over %d bytes", ErrMalformed, maxGatewayBody)
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return form, nil
}

func (g *vasproGateway) Input(prev, text string) (string, bool, error) {
	if text == prev {
		return "", true, nil
	}
	if prev == "" {
		return text, false, nil
	}
	input, ok := strings.CutPrefix(text, prev+"*")
	if !ok {
		return "", false, fmt.Errorf("%w: text doesn't extend the last step's", ErrMalformed)
	}
	return input, false, nil
}

func (g *vasproGateway) Write(w http.ResponseWriter, a Answer) error {
	marker := "END "
	if a.Continue {
		if a.Screen == "" {
			return errors.New("ussd: a continue needs a screen")
		}
		marker = "CON "
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, marker+a.Screen); err != nil {
		return fmt.Errorf("ussd: writing the answer: %w", err)
	}
	return nil
}

func (g *vasproGateway) Ack(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }

// Rewrite keeps every pair of the form as it came, byte for byte, and
// replaces text's value only.
func (g *vasproGateway) Rewrite(body []byte, text string) ([]byte, error) {
	if _, err := url.ParseQuery(string(body)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	pairs := strings.Split(string(body), "&")
	found := 0
	for i, p := range pairs {
		if name, _, _ := strings.Cut(p, "="); name == "text" {
			pairs[i] = "text=" + url.QueryEscape(text)
			found++
		}
	}
	if found != 1 {
		return nil, fmt.Errorf("%w: text must appear once", ErrMalformed)
	}
	return []byte(strings.Join(pairs, "&")), nil
}

// SimulatorName is the handset simulator's gateway (task 11.8): its
// sessions are keyed apart from the real gateways'.
const SimulatorName = "simulator"

// simulatorGateway speaks the VASPRO gateway's format, so an app the
// simulator runs for real receives exactly what the gateway would send.
type simulatorGateway struct{ vasproGateway }

// NewSimulatorGateway is the simulator's gateway on the country's USSD.
func NewSimulatorGateway(u *packs.USSD) Gateway { return &simulatorGateway{vasproGateway{pack: u}} }

func (g *simulatorGateway) Name() string { return SimulatorName }

// SimulatorRequest is the step the simulator sends, as the VASPRO gateway
// would: its request and its body. network is the pack's; text every
// input so far joined by *.
func SimulatorRequest(u *packs.USSD, sessionID, code, msisdn, network, text string) (GatewayRequest, []byte) {
	gwCode := ""
	for c, n := range u.Gateways[vasproName].Networks {
		if n == network {
			gwCode = c
		}
	}
	body := url.Values{"sessionId": {sessionID}, "serviceCode": {code}, "phoneNumber": {"+" + msisdn},
		"networkCode": {gwCode}, "text": {text}}.Encode()
	return GatewayRequest{SessionID: sessionID, Code: code, MSISDN: msisdn, Network: network, GatewayNetwork: gwCode, Text: text}, []byte(body)
}
