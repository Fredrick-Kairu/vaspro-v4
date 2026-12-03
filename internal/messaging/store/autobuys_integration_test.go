//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// messaging.auto_buys (task 8.2b): what a send's or a batch's hold bought.

func autoBuyRow(tenant, message any) row {
	return row{
		"id": newID(), "tenant_id": tenant, "message_id": message, "tokens": "1000", "cost_minor": 80000,
		"currency": "XTS", "transaction_id": newID(), "created_at": time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}
}

func TestAutoBuys(t *testing.T) {
	db := newMessagingDB(t)
	ctx := context.Background()
	a, b := newID(), newID()
	msgA, msgB := messageRow(a), messageRow(b)
	mustInsert(t, ctx, db.super, "messages", msgA)
	mustInsert(t, ctx, db.super, "messages", msgB)
	camp := campaignRow(a)
	mustInsert(t, ctx, db.super, "campaigns", camp)
	batch := batchRow(a, camp["id"].(uuid.UUID))
	mustInsert(t, ctx, db.super, "handoff_batches", batch)

	t.Run("a client records its message's and its batch's", func(t *testing.T) {
		if err := db.app.WithTenantTx(ctx, a, func(ctx context.Context, tx pgx.Tx) error {
			if err := insert(ctx, tx, "auto_buys", autoBuyRow(a, msgA["id"])); err != nil {
				return err
			}
			return insert(ctx, tx, "auto_buys", with(autoBuyRow(a, nil), row{"message_id": drop, "batch_id": batch["id"]}))
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("never on another client's message, even knowing its ID", func(t *testing.T) {
		err := db.app.WithTenantTx(ctx, a, func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "auto_buys", autoBuyRow(a, msgB["id"]))
		})
		wantCode(t, err, "23503")
	})
	t.Run("RLS: another client sees none and can't write one for a", func(t *testing.T) {
		if err := db.app.WithTenantTx(ctx, b, func(ctx context.Context, tx pgx.Tx) error {
			if n := count(ctx, tx, `SELECT count(*) FROM messaging.auto_buys`); n != 0 {
				t.Errorf("b sees %d", n)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		err := db.app.WithTenantTx(ctx, b, func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "auto_buys", autoBuyRow(a, msgA["id"]))
		})
		wantCode(t, err, "42501")
	})
	t.Run("constraints", func(t *testing.T) {
		for name, c := range map[string]struct {
			r    row
			code string
		}{
			"both a message and a batch": {with(autoBuyRow(a, msgA["id"]), row{"batch_id": batch["id"]}), "23514"},
			"neither":                    {with(autoBuyRow(a, nil), row{"message_id": drop}), "23514"},
			"a second for one message":   {autoBuyRow(a, msgA["id"]), "23505"},
			"no tokens":                  {with(autoBuyRow(a, msgA["id"]), row{"tokens": "0"}), "23514"},
			"no cost":                    {with(autoBuyRow(a, msgA["id"]), row{"cost_minor": 0}), "23514"},
			"a lower-case currency":      {with(autoBuyRow(a, msgA["id"]), row{"currency": "xts"}), "23514"},
		} {
			err := pgx.BeginFunc(ctx, db.super, func(tx pgx.Tx) error { return insert(ctx, tx, "auto_buys", c.r) })
			if pgCode(err) != c.code {
				t.Errorf("%s: %q, %v; want %s", name, pgCode(err), err, c.code)
			}
		}
	})
	t.Run("the service can't change or delete one", func(t *testing.T) {
		for _, stmt := range []string{`UPDATE messaging.auto_buys SET tokens = 1`, `DELETE FROM messaging.auto_buys`} {
			err := db.app.WithTenantTx(ctx, a, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, stmt); return err })
			wantCode(t, err, "42501")
		}
	})
}
