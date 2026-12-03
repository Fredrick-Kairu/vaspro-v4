package adapters

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

// ErrWrongEnvironment is a sandbox push given to Daraja, or a live one
// to the simulator (task 8.2c): refused before anything is sent.
var ErrWrongEnvironment = fmt.Errorf("payments rail: a push from the other environment: %w", environment.ErrWrong)

// STKSimulator answers sandbox STK pushes in place of Daraja (task
// 8.2c, data model §12, OQ-37): by the whole amount's last digit, as the
// country's sandbox file scripts it, and only for its reserved payers.
// Its callbacks are Daraja's own JSON, handed to deliver, which records
// and applies them as a real callback is; a push scripted no_callback is
// never answered, and a query on it stays pending until it expires.
type STKSimulator struct {
	sandbox *packs.Sandbox
	clk     clock.Clock
	loc     *time.Location
	deliver func(ctx context.Context, railAccountID uuid.UUID, body []byte) error

	mu      sync.Mutex
	results map[string]STKResult // by CheckoutRequestID, answered pushes only
}

// NewSTKSimulator answers from sb's scripts, in loc (the country's zone,
// for the callback's TransactionDate).
func NewSTKSimulator(sb *packs.Sandbox, clk clock.Clock, loc *time.Location) *STKSimulator {
	return &STKSimulator{sandbox: sb, clk: clk, loc: loc, results: map[string]STKResult{}}
}

// Deliver sets where the simulator's callbacks go: the payments
// service's sandbox intake, set once the service exists.
func (s *STKSimulator) Deliver(fn func(ctx context.Context, railAccountID uuid.UUID, body []byte) error) {
	s.deliver = fn
}

// The Daraja result codes each scripted outcome answers with.
var stkResultCodes = map[string]struct {
	code int
	desc string
}{
	"success":            {0, "The service request is processed successfully."},
	"insufficient_funds": {1, "The balance is insufficient for the transaction."},
	"cancelled":          {1032, "Request cancelled by user"},
	"wrong_pin":          {2001, "The initiator information is invalid."},
	"timeout":            {1037, "DS timeout user cannot be reached"},
}

// STKPush implements the rail client for sandbox pushes.
func (s *STKSimulator) STKPush(ctx context.Context, req STKPushRequest) (STKPushResponse, error) {
	if !req.Sandbox {
		return STKPushResponse{}, fmt.Errorf("%w: a live push never reaches the simulator", ErrWrongEnvironment)
	}
	if req.AmountMinor <= 0 || req.AmountMinor%100 != 0 {
		return STKPushResponse{}, fmt.Errorf("%w: STK amounts are whole units", ErrInvalidRequest)
	}
	if _, ok := s.sandbox.Lookup(req.PhoneE164); !ok {
		return STKPushResponse{}, fmt.Errorf("%w: a sandbox push prompts only the reserved test numbers", ErrInvalidRequest)
	}
	resp := STKPushResponse{MerchantRequestID: "sbx-" + randomHex(6), CheckoutRequestID: "ws_SBX_" + randomHex(10)}
	outcome := s.sandbox.STKOutcome(req.AmountMinor / 100)
	if outcome == "no_callback" {
		return resp, nil
	}
	rc, ok := stkResultCodes[outcome]
	if !ok {
		return STKPushResponse{}, fmt.Errorf("payments rail: the sandbox has no script %q", outcome)
	}
	now := s.clk.Now()
	result := STKResult{
		MerchantRequestID: resp.MerchantRequestID, CheckoutRequestID: resp.CheckoutRequestID,
		ResultCode: rc.code, ResultDesc: rc.desc,
	}
	if rc.code == 0 {
		result.Receipt = "SBX" + strings.ToUpper(randomHex(4))[:7]
		result.AmountMinor, result.PhoneE164, result.PaidAt = req.AmountMinor, req.PhoneE164, now.Truncate(time.Second).UTC()
	}
	s.mu.Lock()
	s.results[resp.CheckoutRequestID] = result
	s.mu.Unlock()
	if s.deliver == nil {
		return STKPushResponse{}, errors.New("payments rail: the simulator has nowhere to deliver its callback")
	}
	body, err := s.callbackBody(result)
	if err != nil {
		return STKPushResponse{}, err
	}
	// Delivered before the push's answer, as Daraja's sometimes are: the
	// intake parks it until the push is recorded (task 4.4).
	if err := s.deliver(ctx, req.RailAccountID, body); err != nil {
		return STKPushResponse{}, fmt.Errorf("payments rail: delivering the sandbox callback: %w", err)
	}
	return resp, nil
}

// STKQuery implements the rail client: an answered push's result, else
// pending (no_callback: the rail never reports).
func (s *STKSimulator) STKQuery(_ context.Context, _ uuid.UUID, checkoutRequestID string) (STKResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.results[checkoutRequestID]; ok {
		q := r
		q.Receipt, q.AmountMinor, q.PhoneE164, q.PaidAt = "", 0, "", time.Time{} // a query doesn't report these
		return q, nil
	}
	return STKResult{CheckoutRequestID: checkoutRequestID, Pending: true}, nil
}

// CheckCredentials implements the rail client: the simulator has none.
func (s *STKSimulator) CheckCredentials(context.Context, uuid.UUID) error { return nil }

// RegisterC2BURLs implements the rail client: the sandbox has no paybill
// to register (C2B sandbox payments aren't part of 8.2c).
func (s *STKSimulator) RegisterC2BURLs(context.Context, uuid.UUID, string, string) error {
	return fmt.Errorf("%w: the sandbox simulator takes no C2B registration", ErrInvalidRequest)
}

// callbackBody is result as Daraja's STK callback.
func (s *STKSimulator) callbackBody(r STKResult) ([]byte, error) {
	type item struct {
		Name  string `json:"Name"`
		Value any    `json:"Value"`
	}
	cb := map[string]any{
		"MerchantRequestID": r.MerchantRequestID, "CheckoutRequestID": r.CheckoutRequestID,
		"ResultCode": r.ResultCode, "ResultDesc": r.ResultDesc,
	}
	if r.ResultCode == 0 {
		cb["CallbackMetadata"] = map[string]any{"Item": []item{
			{"Amount", r.AmountMinor / 100},
			{"MpesaReceiptNumber", r.Receipt},
			{"TransactionDate", json.Number(r.PaidAt.In(s.loc).Format(darajaTimeFmt))},
			{"PhoneNumber", json.Number(strings.TrimPrefix(r.PhoneE164, "+"))},
		}}
	}
	return json.Marshal(map[string]any{"Body": map[string]any{"stkCallback": cb}})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand doesn't fail on supported platforms
	return hex.EncodeToString(b)
}
