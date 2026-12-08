//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

// cardMethod is a live saved card of tenant's.
func cardMethod(tenant uuid.UUID) row {
	return row{
		"id": uuid.New(), "tenant_id": tenant, "environment": "live", "provider": "paystack", "token_ciphertext": []byte{1, 2, 3},
		"kms_key_id": "payments-card-tokens", "brand": "visa", "last4": "4242", "exp_month": int16(12), "exp_year": int16(2030),
		"first_intent_id": uuid.New(), "consented_by": uuid.New(), "consented_at": now, "status": "active",
	}
}

// TestCardPaymentMethods: saved cards (task 9.7b-1, data model §7): every
// CHECK and key both ways, RLS, and a token never rewritten, a card
// removed but never deleted.
func TestCardPaymentMethods(t *testing.T) {
	db := newPaymentsDB(t)
	ctx := context.Background()
	tenant := uuid.New()
	c := func(r row) row { return with(cardMethod(tenant), r) }
	first := cardMethod(tenant)
	runConstraintCases(t, db, []constraintCase{
		{name: "a card", table: "card_payment_methods", r: c(row{})},
		{name: "a card with the email it was saved under", table: "card_payment_methods", r: c(row{"payer_email": "ada@example.test"})},
		{name: "the sandbox's fake in sandbox", table: "card_payment_methods", r: c(row{"environment": "sandbox", "provider": "fake"})},
		{name: "the fake holding a live card", table: "card_payment_methods", r: c(row{"provider": "fake"}), code: checkViolation},
		{name: "a real provider in sandbox", table: "card_payment_methods", r: c(row{"environment": "sandbox"}), code: checkViolation},
		{name: "an unknown provider", table: "card_payment_methods", r: c(row{"provider": "stripe"}), code: checkViolation},
		{name: "last four letters", table: "card_payment_methods", r: c(row{"last4": "42a2"}), code: checkViolation},
		{name: "month 13", table: "card_payment_methods", r: c(row{"exp_month": int16(13)}), code: checkViolation},
		{name: "year 1999", table: "card_payment_methods", r: c(row{"exp_year": int16(1999)}), code: checkViolation},
		{name: "removed with a time", table: "card_payment_methods", r: c(row{"status": "removed", "removed_at": now})},
		{name: "removed with no time", table: "card_payment_methods", r: c(row{"status": "removed"}), code: checkViolation},
		{name: "a removal time while active", table: "card_payment_methods", r: c(row{"removed_at": now}), code: checkViolation},
		{name: "two cards from one payment", table: "card_payment_methods", before: []tableRow{{"card_payment_methods", first}},
			r: c(row{"first_intent_id": first["first_intent_id"]}), code: uniqueViolation},
	})

	t.Run("RLS", func(t *testing.T) {
		testkit.AssertRowLevelSecurity(t, db.app,
			func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
				return insert(ctx, tx, "card_payment_methods", cardMethod(tenant))
			},
			func(ctx context.Context, tx pgx.Tx) (int, error) {
				return count(ctx, tx, `SELECT count(*) FROM card_payment_methods`), nil
			})
	})

	t.Run("the token is never rewritten, a card never deleted", func(t *testing.T) {
		owned := cardMethod(tenant)
		mustInsert(t, db.super, "card_payment_methods", owned)
		for name, sql := range map[string]string{
			"the token":     `UPDATE card_payment_methods SET token_ciphertext = '\x00' WHERE id = $1`,
			"the provider":  `UPDATE card_payment_methods SET provider = 'dpo' WHERE id = $1`,
			"the last four": `UPDATE card_payment_methods SET last4 = '0000' WHERE id = $1`,
			"a delete":      `DELETE FROM card_payment_methods WHERE id = $1`,
		} {
			err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, sql, owned["id"])
				return err
			})
			if pgCode(err) != rlsViolation {
				t.Errorf("%s: %v, want permission denied", name, err)
			}
		}
		if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE card_payment_methods SET status = 'removed', removed_at = $2 WHERE id = $1`, owned["id"], time.Now())
			return err
		}); err != nil {
			t.Fatalf("removing: %v", err)
		}
	})
}
