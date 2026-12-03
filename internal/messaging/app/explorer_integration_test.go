//go:build integration

package app_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
)

// TestExplorer_MessagesRecordWhoSentThem: a message sent from the
// portal's API explorer runs as the account's sandbox client and records
// the dashboard user behind it (task 8.3, OQ-40), single sends and a
// batch's, refused ones included. Ordinary sends record nobody.
func TestExplorer_MessagesRecordWhoSentThem(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.accounts.Set(h.tenant, sandboxAccount())
	sbx := h.sandboxClient()
	user := uuid.New()
	explorer := sbx
	explorer.ExplorerUser = user

	m, err := h.svc.SendMessage(ctx, explorer, h.tenant, sms(reserved(1)))
	if err != nil {
		t.Fatal(err)
	}
	if m.ExplorerUser != user {
		t.Fatalf("sent %+v", m)
	}
	read, err := h.svc.GetMessage(ctx, sbx, h.tenant, m.ID)
	if err != nil || read.ExplorerUser != user {
		t.Fatalf("read back %+v %v", read, err)
	}
	res, err := h.svc.SendBatch(ctx, explorer, h.tenant, app.BatchRequest{SenderID: "VASPRO", Purpose: "transactional",
		Items: []app.BatchItem{{To: reserved(2), Text: "Karibu"}, {To: "0712000001", Text: "Karibu"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range res.Messages {
		if m.ExplorerUser != user {
			t.Fatalf("a batch's message %+v", m)
		}
	}
	plain, err := h.svc.SendMessage(ctx, sbx, h.tenant, sms(reserved(3)))
	if err != nil || plain.ExplorerUser != uuid.Nil {
		t.Fatalf("an ordinary send %+v %v", plain, err)
	}

	t.Run("never on a live message", func(t *testing.T) {
		_, err := h.super.Exec(ctx, `UPDATE messages SET explorer_user_id = $1 WHERE id = $2`, user, plain.ID)
		if err != nil {
			t.Fatal(err) // a sandbox message may carry it
		}
		_, err = h.super.Exec(ctx, `UPDATE messages SET explorer_user_id = $1, environment = 'live' WHERE id = $2`, user, plain.ID)
		if err == nil || !strings.Contains(err.Error(), "messages_explorer_sandbox_only") {
			t.Fatalf("a live message with an explorer user: %v", err)
		}
	})
	t.Run("no role can rewrite it", func(t *testing.T) {
		for _, role := range []string{"messaging_service", "messaging_system"} {
			tx, err := h.super.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, "SET LOCAL ROLE "+role)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE messages SET explorer_user_id = NULL WHERE id = $1`, m.ID)
			}
			_ = tx.Rollback(ctx)
			if err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Fatalf("%s: %v", role, err)
			}
		}
	})
}
