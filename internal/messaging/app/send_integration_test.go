//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
)

func wantRefused(t *testing.T, err error, code problem.Code) {
	t.Helper()
	var r *app.Refused
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("got %v, want refused with %s", err, code)
	}
}

// TestSendMessage_Accepted: a message that passes every check is stored
// accepted, its tokens held for the validity plus an hour (task 7.2).
func TestSendMessage_Accepted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	m, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != "accepted" || m.To != "+254700000001" || m.Network != "SAFARICOM" || m.SenderID != "VASPRO" ||
		m.Encoding != "gsm7" || m.Segments != 1 || !m.Tokens.Equal(decimal.NewFromInt(1)) || m.ClientRef != "order-4471" {
		t.Fatalf("message %+v", m)
	}
	holds := h.ledger.Holds()
	hold, ok := holds[adapters.HoldRef{Type: adapters.HoldMessage, ID: m.ID}]
	if len(holds) != 1 || !ok || !hold.Tokens.Equal(decimal.NewFromInt(1)) || hold.Currency != "KES" || !hold.ExpiresAt.Equal(morning.Add(49*time.Hour)) {
		t.Fatalf("holds %+v", holds)
	}
	var correlator int64
	var hash []byte
	if err := h.super.QueryRow(ctx, `SELECT correlator, recipient_hash FROM messages WHERE id = $1`, m.ID).Scan(&correlator, &hash); err != nil {
		t.Fatal(err)
	}
	if correlator < 100_000_000_000_000 || len(hash) != 32 {
		t.Fatalf("correlator %d, hash %d bytes", correlator, len(hash))
	}

	t.Run("a long UCS-2 message costs its segments", func(t *testing.T) {
		req := sms("0700000002")
		req.Text = strings.Repeat("ê", 71)
		m, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req)
		if err != nil || m.Encoding != "ucs2" || m.Segments != 2 || !m.Tokens.Equal(decimal.NewFromInt(2)) {
			t.Fatalf("%+v, %v", m, err)
		}
	})
	t.Run("an API client of the account sends", func(t *testing.T) {
		if _, err := h.svc.SendMessage(ctx, h.client(), h.tenant, sms("0700000003")); err != nil {
			t.Fatal(err)
		}
	})
}

// TestSendMessage_Queued: a promotional message at night waits for the
// morning, its hold lasting from then.
func TestSendMessage_Queued(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.clk.Set(time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC)) // 22:00 in Nairobi
	req := sms("0700000004")
	req.Purpose = "promotional"
	m, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req)
	if err != nil {
		t.Fatal(err)
	}
	opens := time.Date(2026, 11, 25, 5, 0, 0, 0, time.UTC) // 08:00 in Nairobi
	if m.Status != "queued" || !m.SendAfter.Equal(opens) {
		t.Fatalf("message %+v", m)
	}
	if hold := h.ledger.Holds()[adapters.HoldRef{Type: adapters.HoldMessage, ID: m.ID}]; !hold.ExpiresAt.Equal(opens.Add(49 * time.Hour)) {
		t.Fatalf("hold expires %s", hold.ExpiresAt)
	}
	req.OutsideWindow = "reject"
	_, err = h.svc.SendMessage(ctx, h.sender, h.tenant, req)
	wantRefused(t, err, problem.CMP4030)
	req.Purpose = "transactional"
	if m, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req); err != nil || m.Status != "accepted" {
		t.Fatalf("a transactional message at night: %+v, %v", m, err)
	}
}

// TestSendMessage_Refusals: each refusal has its code, stores nothing,
// holds nothing and counts nothing against the limits.
func TestSendMessage_Refusals(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.contacts.Block("+254700000050", "opted_out")
	h.clk.Set(time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC))

	cases := []struct {
		name string
		req  func(r *app.SendRequest)
		code problem.Code
	}{
		{"not a number", func(r *app.SendRequest) { r.To = "07120" }, problem.VAL4020},
		{"no operator for the number", func(r *app.SendRequest) { r.To = "254130000001" }, problem.VAL4020},
		{"a network whose route is a placeholder", func(r *app.SendRequest) { r.To = "0733000001" }, problem.RTE6001},
		{"a sender ID VASPRO doesn't send on", func(r *app.SendRequest) { r.SenderID = "OTHER" }, problem.RTE6020},
		{"no text", func(r *app.SendRequest) { r.Text = "" }, problem.VAL4027},
		{"16 segments", func(r *app.SendRequest) { r.Text = strings.Repeat("a", 153*15+1) }, problem.VAL4027},
		{"the number opted out", func(r *app.SendRequest) { r.To = "0700000050" }, problem.CMP4030},
		{"promotional at night, refusal chosen", func(r *app.SendRequest) { r.Purpose, r.OutsideWindow = "promotional", "reject" }, problem.CMP4030},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := sms("0700000001")
			tc.req(&req)
			_, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req)
			wantRefused(t, err, tc.code)
		})
	}
	t.Run("not enough tokens, and the limit counted is given back", func(t *testing.T) {
		poor := newHarness(t)
		p := messagingdeps.Starter()
		p.TierCaps = []adapters.TierCap{{Metric: "sms_messages", Period: "day", Value: 1}}
		poor.accounts.Set(poor.tenant, p)
		poor.ledger.Fund(poor.tenant, decimal.NewFromInt(-90)) // 10 tokens left
		req := sms("0700000001")
		req.Text = strings.Repeat("a", 153*15) // 15 tokens
		_, err := poor.svc.SendMessage(ctx, poor.sender, poor.tenant, req)
		wantRefused(t, err, problem.BAL4002)
		// With a cap of 1 a day, this fits only if the refused send's
		// count was given back.
		if _, err := poor.svc.SendMessage(ctx, poor.sender, poor.tenant, sms("0700000001")); err != nil {
			t.Fatalf("the next send: %v", err)
		}
	})
	t.Run("no rate", func(t *testing.T) {
		h.ledger.RemoveRate("KE")
		defer h.ledger.SetRate("KE", decimal.NewFromInt(1))
		h.clk.Set(morning)
		defer h.clk.Set(time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC))
		_, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001"))
		wantRefused(t, err, problem.BAL4008)
	})
	t.Run("SMS not enabled on the account's tier", func(t *testing.T) {
		p := messagingdeps.Starter()
		p.Tier, p.Services = "sandbox", map[string]string{"sms": "selected"}
		h.accounts.Set(h.tenant, p)
		defer h.accounts.Set(h.tenant, messagingdeps.Starter())
		_, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001"))
		wantRefused(t, err, problem.KYC4020)
	})
	t.Run("a suspended account", func(t *testing.T) {
		p := messagingdeps.Starter()
		p.Status = "suspended"
		h.accounts.Set(h.tenant, p)
		defer h.accounts.Set(h.tenant, messagingdeps.Starter())
		_, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001"))
		wantRefused(t, err, problem.KYC4020)
	})
	t.Run("an unknown purpose", func(t *testing.T) {
		req := sms("0700000001")
		req.Purpose = "marketing"
		if _, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("got %v", err)
		}
	})
	if n := h.count(t, `SELECT count(*) FROM messages`); n != 0 {
		t.Fatalf("refusals stored %d messages", n)
	}
	if holds := h.ledger.Holds(); len(holds) != 0 {
		t.Fatalf("refusals left %d holds", len(holds))
	}
}

// TestSendMessage_Who: who may send, and accounts being down.
func TestSendMessage_Who(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	reader := app.Caller{User: uuid.New(), Session: uuid.New()}
	h.access.Grant(reader.User, h.tenant, app.PermRead)
	stranger := app.Caller{User: uuid.New(), Session: uuid.New()}
	cases := map[string]struct {
		c    app.Caller
		want error
	}{
		"a reader":                              {reader, app.ErrPermissionDenied},
		"a stranger":                            {stranger, app.ErrNotFound},
		"another account's API client":          {app.Caller{Client: uuid.New(), ClientTenant: uuid.New(), Environment: "live"}, app.ErrNotFound},
		"an API client of no known environment": {app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "staging"}, app.ErrNotFound},
		"nobody":                                {app.Caller{}, app.ErrNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := h.svc.SendMessage(ctx, tc.c, h.tenant, sms("0700000001")); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	t.Run("accounts down fails closed", func(t *testing.T) {
		h.access.Fail()
		if _, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001")); err == nil {
			t.Fatal("a send went ahead with accounts down")
		}
	})
	if n := h.count(t, `SELECT count(*) FROM messages`); n != 0 {
		t.Fatalf("%d messages stored", n)
	}
}

// TestSendMessage_Limits: VASPRO's tier cap and the client's own limits,
// counted all or nothing; a warning recorded once.
func TestSendMessage_Limits(t *testing.T) {
	ctx := context.Background()
	t.Run("the tier's cap, under 20 concurrent sends", func(t *testing.T) {
		h := newHarness(t)
		p := messagingdeps.Starter()
		p.TierCaps = []adapters.TierCap{{Metric: "sms_messages", Period: "day", Value: 10}}
		h.accounts.Set(h.tenant, p)
		var accepted, capped atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001"))
				var r *app.Refused
				switch {
				case err == nil:
					accepted.Add(1)
				case errors.As(err, &r) && r.Code == problem.LIM4506:
					capped.Add(1)
				default:
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if accepted.Load() != 10 || capped.Load() != 10 || h.count(t, `SELECT count(*) FROM messages`) != 10 || len(h.ledger.Holds()) != 10 {
			t.Fatalf("%d accepted, %d capped, %d stored, %d held; want 10, 10, 10, 10", accepted.Load(), capped.Load(), h.count(t, `SELECT count(*) FROM messages`), len(h.ledger.Holds()))
		}
	})
	t.Run("the client's daily limit, its warning once", func(t *testing.T) {
		h := newHarness(t)
		manager := app.Caller{User: uuid.New(), Session: uuid.New()}
		h.access.Grant(manager.User, h.tenant, app.PermManage, app.PermRead)
		h.identity.StepUp(manager.User, manager.Session)
		l, _, err := h.svc.SetLimit(ctx, manager, h.tenant, app.SetLimitRequest{Scope: "account", Metric: "messages", Period: "day", Value: "5", Hard: true})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			if _, err := h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001")); err != nil {
				t.Fatalf("send %d: %v", i+1, err)
			}
		}
		_, err = h.svc.SendMessage(ctx, h.sender, h.tenant, sms("0700000001"))
		wantRefused(t, err, problem.LIM4501)
		if n := h.count(t, `SELECT count(*) FROM limit_warnings WHERE limit_id = $1 AND period_start = '2026-11-24'`, l.ID); n != 1 {
			t.Fatalf("%d warnings, want 1 (at 4 of 5)", n)
		}
		if len(h.ledger.Holds()) != 5 {
			t.Fatalf("%d holds", len(h.ledger.Holds()))
		}
	})
}

// TestSendBatch: each message on its own, refused ones stored rejected
// with their codes, in the order sent.
func TestSendBatch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.contacts.Block("+254700000050", "opted_out")
	before := h.contacts.Calls()
	res, err := h.svc.SendBatch(ctx, h.sender, h.tenant, app.BatchRequest{
		SenderID: "VASPRO", Purpose: "transactional",
		Items: []app.BatchItem{
			{To: "0700000001", Text: "one", ClientRef: "a"},
			{To: "07120", Text: "two", ClientRef: "b"},
			{To: "0700000050", Text: "three", ClientRef: "c"},
			{To: "0733000001", Text: "four", ClientRef: "d"},
			{To: "0700000002", Text: "", ClientRef: "e"},
			{To: "+254700000003", Text: "six", ClientRef: "f"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ status, reason, to string }{
		{"accepted", "", "+254700000001"},
		{"rejected", "VAL-4020", ""},
		{"rejected", "CMP-4030", "+254700000050"},
		{"rejected", "RTE-6001", "+254733000001"},
		{"rejected", "VAL-4027", "+254700000002"},
		{"accepted", "", "+254700000003"},
	}
	if res.Accepted != 2 || res.Rejected != 4 || len(res.Messages) != len(want) {
		t.Fatalf("result %d accepted, %d rejected, %d messages", res.Accepted, res.Rejected, len(res.Messages))
	}
	for i, w := range want {
		m := res.Messages[i]
		if m.Status != w.status || m.ReasonCode != w.reason || m.To != w.to || m.ClientRef != string(rune('a'+i)) {
			t.Errorf("message %d = %s %s %q %q; want %+v", i, m.Status, m.ReasonCode, m.To, m.ClientRef, w)
		}
		if w.status == "rejected" && (!m.Tokens.IsZero() || m.FinalAt.IsZero()) {
			t.Errorf("message %d: rejected with tokens %s, final %s", i, m.Tokens, m.FinalAt)
		}
	}
	if calls := h.contacts.Calls() - before; calls != 1 {
		t.Errorf("%d consent calls, want 1 for the batch", calls)
	}
	if n := h.count(t, `SELECT count(*) FROM messages`); n != 6 {
		t.Errorf("%d stored, want 6", n)
	}
	if holds := h.ledger.Holds(); len(holds) != 2 {
		t.Errorf("%d holds, want 2", len(holds))
	}

	t.Run("a sender VASPRO doesn't send on refuses the whole batch", func(t *testing.T) {
		before := h.count(t, `SELECT count(*) FROM messages`)
		_, err := h.svc.SendBatch(ctx, h.sender, h.tenant, app.BatchRequest{SenderID: "OTHER", Purpose: "transactional", Items: []app.BatchItem{{To: "0700000001", Text: "x"}}})
		wantRefused(t, err, problem.RTE6020)
		if h.count(t, `SELECT count(*) FROM messages`) != before {
			t.Fatal("a refused batch stored messages")
		}
	})
	t.Run("sizes", func(t *testing.T) {
		for _, n := range []int{0, app.MaxBatch + 1} {
			if _, err := h.svc.SendBatch(ctx, h.sender, h.tenant, app.BatchRequest{SenderID: "VASPRO", Purpose: "transactional", Items: make([]app.BatchItem, n)}); !errors.Is(err, app.ErrValidation) {
				t.Errorf("%d messages: %v", n, err)
			}
		}
	})
}
