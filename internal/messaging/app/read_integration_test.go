//go:build integration

package app_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
)

// TestReadMessages: one message, and pages of them newest first,
// filtered; another account's are never seen.
func TestReadMessages(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var ids []uuid.UUID
	for i := range 5 {
		h.clk.Set(morning.Add(time.Duration(i) * time.Minute))
		req := sms("0700000001")
		req.ClientRef = fmt.Sprintf("ref-%d", i)
		m, err := h.svc.SendMessage(ctx, h.sender, h.tenant, req)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	other := newHarness(t)
	if _, err := other.svc.SendMessage(ctx, other.sender, other.tenant, sms("0700000002")); err != nil {
		t.Fatal(err)
	}

	m, err := h.svc.GetMessage(ctx, h.sender, h.tenant, ids[2])
	if err != nil || m.ClientRef != "ref-2" || m.To != "+254700000001" {
		t.Fatalf("GetMessage = %+v, %v", m, err)
	}
	if _, err := h.svc.GetMessage(ctx, h.sender, h.tenant, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown message: %v", err)
	}
	if _, err := h.svc.GetMessage(ctx, h.client(), h.tenant, ids[0]); err != nil {
		t.Fatalf("an API client reads: %v", err)
	}

	var seen []uuid.UUID
	cursor := ""
	for pages := 0; ; pages++ {
		page, err := h.svc.ListMessages(ctx, h.sender, h.tenant, app.ListFilter{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range page.Messages {
			seen = append(seen, m.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		if pages > 5 {
			t.Fatal("paging doesn't end")
		}
	}
	if len(seen) != 5 {
		t.Fatalf("paged %d messages, want 5 (the other account's left out)", len(seen))
	}
	for i := range seen {
		if seen[i] != ids[4-i] {
			t.Fatalf("not newest first: %v", seen)
		}
	}
	page, err := h.svc.ListMessages(ctx, h.sender, h.tenant, app.ListFilter{ClientRef: "ref-3"})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].ID != ids[3] {
		t.Fatalf("by client reference: %+v, %v", page, err)
	}
	if page, _ := h.svc.ListMessages(ctx, h.sender, h.tenant, app.ListFilter{Status: "rejected"}); len(page.Messages) != 0 {
		t.Fatalf("rejected: %d", len(page.Messages))
	}
	for name, f := range map[string]app.ListFilter{
		"a page of 101":     {Limit: 101},
		"an unknown status": {Status: "bounced"},
		"a made-up cursor":  {Cursor: "not-a-cursor"},
	} {
		if _, err := h.svc.ListMessages(ctx, h.sender, h.tenant, f); !errors.Is(err, app.ErrValidation) {
			t.Errorf("%s: %v", name, err)
		}
	}
	stranger := app.Caller{User: uuid.New(), Session: uuid.New()}
	if _, err := h.svc.ListMessages(ctx, stranger, h.tenant, app.ListFilter{}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a stranger: %v", err)
	}
}
