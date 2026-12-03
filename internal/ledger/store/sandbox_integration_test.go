//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Task 8.2b's schema (data model §12): sandbox money is XTS, kept apart
// from live money by the database too.

func xts(l line) line { l.currency = "XTS"; return l }

func TestSandbox_AccountsAndPostings(t *testing.T) {
	db := newLedgerDB(t)
	ctx := context.Background()
	tenant := uuid.New()

	var main, mainKES uuid.UUID
	if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
		var err error
		if main, err = insertAccount(ctx, tx, account{tenant: &tenant, typ: "main_wallet", currency: "XTS"}); err != nil {
			return err
		}
		mainKES, err = insertAccount(ctx, tx, account{tenant: &tenant, typ: "main_wallet"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var issuance uuid.UUID
	if err := asSystem(ctx, db.app, func(tx pgx.Tx) error {
		var err error
		issuance, err = insertAccount(ctx, tx, account{typ: "sandbox_issuance", currency: "XTS"})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("an account's environment follows its currency", func(t *testing.T) {
		for acct, want := range map[uuid.UUID]string{main: "sandbox", mainKES: "live", issuance: "sandbox"} {
			var env string
			if err := db.super.QueryRow(ctx, `SELECT environment FROM accounts WHERE id = $1`, acct).Scan(&env); err != nil || env != want {
				t.Errorf("%s: %q, %v; want %s", acct, env, err, want)
			}
		}
		_, err := db.super.Exec(ctx, `UPDATE accounts SET environment = 'live' WHERE id = $1`, main)
		wantCode(t, err, "428C9") // a generated column can't be written
	})

	t.Run("refused accounts", func(t *testing.T) {
		for name, a := range map[string]account{
			"sandbox issuance in KES":       {typ: "sandbox_issuance"},
			"sandbox issuance for a client": {tenant: &tenant, typ: "sandbox_issuance", currency: "XTS"},
			"VAT payable in XTS (no VAT)":   {typ: "tax_payable", currency: "XTS"},
		} {
			err := inSuperTx(ctx, db, func(tx pgx.Tx) error { _, err := insertAccount(ctx, tx, a); return err })
			if code := pgCode(err); code != "23514" {
				t.Errorf("%s: %q, %v; want 23514", name, code, err)
			}
		}
	})

	t.Run("the monthly credit balances in XTS", func(t *testing.T) {
		tx := tenantTx(t, db, tenant)
		if _, err := post(ctx, tx, &tenant, xts(debit(issuance, 100000)), xts(credit(main, 100000))); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if b, _, _, _ := balanceOf(t, db, main); b != 100000 {
			t.Fatalf("sandbox main wallet %d", b)
		}
	})

	t.Run("a transaction can't mix sandbox and live money, even balanced in each", func(t *testing.T) {
		var recv uuid.UUID
		if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
			var err error
			recv, err = insertAccount(ctx, tx, account{tenant: &tenant, typ: "receivable"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		tx := tenantTx(t, db, tenant)
		if _, err := post(ctx, tx, &tenant,
			xts(debit(main, 100)), xts(credit(issuance, 100)),
			debit(recv, 100), credit(mainKES, 100)); err != nil {
			t.Fatal(err)
		}
		wantErr(t, tx.Commit(ctx), "23514", "mixes sandbox money with live money")
	})
}

func TestSandbox_Credits(t *testing.T) {
	db := newLedgerDB(t)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	insert := func(tx pgx.Tx, tenant uuid.UUID, month string, amount int64, txn *uuid.UUID) error {
		_, err := tx.Exec(ctx, `INSERT INTO sandbox_credits (tenant_id, month, amount_minor, transaction_id, created_at) VALUES ($1, $2, $3, $4, $5)`,
			tenant, month, amount, txn, at)
		return err
	}

	t.Run("once per account and month; ON CONFLICT DO NOTHING lets the second carry on", func(t *testing.T) {
		if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, "2026-12", 0, nil) }); err != nil {
			t.Fatal(err)
		}
		err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, "2026-12", 0, nil) })
		wantCode(t, err, "23505")
		if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `INSERT INTO sandbox_credits (tenant_id, month, amount_minor, created_at) VALUES ($1, '2026-12', 0, $2) ON CONFLICT DO NOTHING`, tenant, at)
			if err == nil && tag.RowsAffected() != 0 {
				t.Error("a second credit for the month was written")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, "2027-01", 0, nil) }); err != nil {
			t.Errorf("the next month: %v", err)
		}
	})

	t.Run("RLS", func(t *testing.T) {
		if err := asTenant(ctx, db.app, other, func(tx pgx.Tx) error {
			n, err := count(ctx, tx, `SELECT count(*) FROM sandbox_credits`)
			if err == nil && n != 0 {
				t.Errorf("another account sees %d credits", n)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		err := asTenant(ctx, db.app, other, func(tx pgx.Tx) error { return insert(tx, tenant, "2027-02", 0, nil) })
		wantCode(t, err, "42501")
	})

	t.Run("constraints", func(t *testing.T) {
		some := uuid.New()
		for name, c := range map[string]struct {
			month  string
			amount int64
			txn    *uuid.UUID
		}{
			"a month that isn't YYYY-MM": {"2026-13", 0, nil},
			"a month as a date":          {"2026-12-01", 0, nil},
			"a negative amount":          {"2027-03", -1, nil},
			"an amount with no posting":  {"2027-04", 100, nil},
			"a posting with no amount":   {"2027-05", 0, &some},
		} {
			err := inSuperTx(ctx, db, func(tx pgx.Tx) error { return insert(tx, tenant, c.month, c.amount, c.txn) })
			if code := pgCode(err); code != "23514" && code != "23503" {
				t.Errorf("%s: %q, %v", name, code, err)
			}
		}
	})

	t.Run("the service can't change or delete a credit", func(t *testing.T) {
		err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE sandbox_credits SET amount_minor = 5 WHERE tenant_id = $1`, tenant)
			return err
		})
		wantCode(t, err, "42501")
		err = asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM sandbox_credits WHERE tenant_id = $1`, tenant)
			return err
		})
		wantCode(t, err, "42501")
	})
}
