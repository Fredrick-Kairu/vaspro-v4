package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/signing"
)

// The headers a developer callback carries (task 11.5): VASPRO's v1
// signature (platform/signing) under the app's secret.
const (
	HeaderUSSDTimestamp = "Vaspro-Ussd-Timestamp"
	HeaderUSSDSignature = "Vaspro-Ussd-Signature"
	USSDUserAgent       = "VASPRO-USSD/1"
)

// maxAppAnswer is the longest answer read from a client's URL. A screen
// longer than the pack's passes through (v3's behaviour); this only caps
// what v4 reads.
const maxAppAnswer = 4096

// ErrAppFailed: the client's URL didn't give a usable answer in time (a
// refused URL, no connection, the deadline, a non-2xx status, no CON/END
// marker, too long). The caller tries the failover, then the default
// message.
var ErrAppFailed = errors.New("ussd: the app's URL failed")

// AppRequest is one call to a client's URL.
type AppRequest struct {
	URL         string
	Body        []byte
	ContentType string
	// Secret signs a developer callback; nil for external mode, which
	// passes the gateway's request through as v3 did.
	Secret []byte
}

// AppCaller calls clients' URLs.
type AppCaller interface {
	// Call is a step's call to an app's URL: CON/END back.
	Call(ctx context.Context, req AppRequest) (Answer, error)
	// CallAPI is a menu's api_call node (task 11.4): JSON back.
	CallAPI(ctx context.Context, req AppRequest) (APIAnswer, error)
}

// APIAnswer is an api_call node's answer: a branch it declares, or a
// screen and whether the session continues on the node.
type APIAnswer struct {
	Branch   string
	Screen   string
	Continue bool
}

// ClientURLs is AppCaller over platform/egress: never a private address,
// a proxy or a redirect.
type ClientURLs struct {
	client   *http.Client
	insecure bool
	clk      clock.Clock
}

var _ AppCaller = (*ClientURLs)(nil)

// NewClientURLs builds a ClientURLs; each call's deadline is the
// caller's context (the response budget).
func NewClientURLs(cfg egress.Config, clk clock.Clock) *ClientURLs {
	cfg.MaxIdleConnsPerHost = 64
	return &ClientURLs{client: egress.NewClient(cfg), insecure: cfg.AllowInsecure, clk: clk}
}

// Call implements AppCaller. Its errors wrap ErrAppFailed and never name
// the URL, which may carry the client's own tokens.
func (c *ClientURLs) Call(ctx context.Context, req AppRequest) (Answer, error) {
	body, err := c.post(ctx, req)
	if err != nil {
		return Answer{}, err
	}
	return ParseAppAnswer(string(body))
}

// post is the guarded, signed POST both calls make: the URL checked, a
// 2xx, at most maxAppAnswer bytes back.
func (c *ClientURLs) post(ctx context.Context, req AppRequest) ([]byte, error) {
	if err := egress.CheckURL(req.URL, c.insecure); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAppFailed, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return nil, fmt.Errorf("%w: not a URL v4 can call", ErrAppFailed)
	}
	httpReq.Header.Set("Content-Type", req.ContentType)
	httpReq.Header.Set("User-Agent", USSDUserAgent)
	if req.Secret != nil {
		ts, sig := signing.SignV1([][]byte{req.Secret}, c.clk.Now(), req.Body)
		httpReq.Header.Set(HeaderUSSDTimestamp, ts)
		httpReq.Header.Set(HeaderUSSDSignature, sig)
	}
	resp, err := c.client.Do(httpReq) //nolint:gosec // G704: the URL is checked above and every dialled address by egress.NewClient
	if err != nil {
		var uerr interface{ Unwrap() error }
		if errors.As(err, &uerr) {
			err = uerr.Unwrap() // url.Error's text names the URL
		}
		return nil, fmt.Errorf("%w: %v", ErrAppFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%w: status %d", ErrAppFailed, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAppAnswer+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading the answer: %v", ErrAppFailed, err)
	}
	if len(body) > maxAppAnswer {
		return nil, fmt.Errorf("%w: an answer over %d bytes", ErrAppFailed, maxAppAnswer)
	}
	return body, nil
}

// ParseAppAnswer reads CON <screen> or END [<screen>], a trailing newline
// dropped.
func ParseAppAnswer(text string) (Answer, error) {
	text = strings.TrimRight(text, "\r\n")
	if screen, ok := strings.CutPrefix(text, "CON "); ok && screen != "" {
		return Answer{Continue: true, Screen: screen}, nil
	}
	if text == "END" {
		return Answer{}, nil
	}
	if screen, ok := strings.CutPrefix(text, "END "); ok {
		return Answer{Screen: screen}, nil
	}
	return Answer{}, fmt.Errorf("%w: no CON or END marker", ErrAppFailed)
}

// CallAPI implements AppCaller: the same guarded, signed POST as Call,
// and a JSON answer: {"branch": key} or {"screen": text, "end": bool}.
func (c *ClientURLs) CallAPI(ctx context.Context, req AppRequest) (APIAnswer, error) {
	body, err := c.post(ctx, req)
	if err != nil {
		return APIAnswer{}, err
	}
	return ParseAPIAnswer(body)
}

// ParseAPIAnswer reads an api_call's answer strictly: one object, no
// unknown field, a non-empty branch or a screen with end; a screen that
// continues has something on it.
func ParseAPIAnswer(body []byte) (APIAnswer, error) {
	var a struct {
		Branch *string `json:"branch"`
		Screen *string `json:"screen"`
		End    *bool   `json:"end"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return APIAnswer{}, fmt.Errorf("%w: not the api_call's JSON answer", ErrAppFailed)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return APIAnswer{}, fmt.Errorf("%w: data after the answer", ErrAppFailed)
	}
	switch {
	case a.Branch != nil && a.Screen == nil && a.End == nil && *a.Branch != "":
		return APIAnswer{Branch: *a.Branch}, nil
	case a.Branch == nil && a.Screen != nil && a.End != nil && (*a.End || *a.Screen != ""):
		return APIAnswer{Screen: *a.Screen, Continue: !*a.End}, nil
	}
	return APIAnswer{}, fmt.Errorf("%w: an answer is a branch, or a screen and end", ErrAppFailed)
}
