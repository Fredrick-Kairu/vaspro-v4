//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// expiredHold writes an expired token hold of 1 token on a funded
// wallet and answers both.
func expiredHold(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (wallet, hold uuid.UUID, err error) {
	wallet, _, err = fundedServiceWallet(ctx, tx, tenant, 80000)
	if err != nil {
		return
	}
	hold = uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO holds (id, tenant_id, account_id, reference_type, reference_id, amount_minor, tokens, status, expires_at, settled_at)
		VALUES ($1, $2, $3, 'ussd_session', $4, 80, 1, 'expired', now(), now())`, hold, tenant, wallet, uuid.New())
	return
}

// uncollectedCharge writes an open charge for an expired hold.
func uncollectedCharge(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (uuid.UUID, error) {
	wallet, hold, err := expiredHold(ctx, tx, tenant)
	if err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO uncollected_charges (id, tenant_id, account_id, hold_id, tokens, events, status, created_at)
		VALUES ($1, $2, $3, $4, 1, 1, 'open', now())`, id, tenant, wallet, hold)
	return id, err
}

// TestWalletAlerts_Constraints (task 11.7): a level is whole (its value,
// who set it and when, together), positive, set by the system or a
// client; the state is one of three.
func TestWalletAlerts_Constraints(t *testing.T) {
	ctx := context.Background()
	db := newLedgerDB(t)
	insert := func(cols string, vals ...any) error {
		return inSuperTx(ctx, db, func(tx pgx.Tx) error {
			tenant := uuid.New()
			wallet, _, err := fundedServiceWallet(ctx, tx, tenant, 80000)
			if err != nil {
				return err
			}
			args := append([]any{wallet, tenant}, vals...)
			ph := ""
			for i := range vals {
				ph += ", $" + string(rune('3'+i))
			}
			_, err = tx.Exec(ctx, `INSERT INTO wallet_alerts (account_id, tenant_id`+cols+`) VALUES ($1, $2`+ph+`)`, args...)
			return err
		})
	}
	for _, tc := range []struct {
		name string
		cols string
		vals []any
		code string
	}{
		{"no level", "", nil, ""},
		{"a whole level", ", level_tokens, level_set_by, level_set_at", []any{"50", "system", "2026-12-15 09:00Z"}, ""},
		{"a client's level, low", ", level_tokens, level_set_by, level_set_at, state, low_armed", []any{"5", "client", "2026-12-15 09:00Z", "low_balance", false}, ""},
		{"a level with no setter", ", level_tokens", []any{"50"}, "23514"},
		{"a setter with no level", ", level_set_by, level_set_at", []any{"system", "2026-12-15 09:00Z"}, "23514"},
		{"a zero level", ", level_tokens, level_set_by, level_set_at", []any{"0", "system", "2026-12-15 09:00Z"}, "23514"},
		{"set by staff", ", level_tokens, level_set_by, level_set_at", []any{"5", "staff", "2026-12-15 09:00Z"}, "23514"},
		{"an unknown state", ", state", []any{"red"}, "23514"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := insert(tc.cols, tc.vals...)
			if tc.code == "" && err != nil {
				t.Fatal(err)
			}
			if tc.code != "" {
				wantCode(t, err, tc.code)
			}
		})
	}
}

// TestUncollected_Constraints (task 11.7): one charge per hold; each
// status carries what it needs; maker and checker apart; a late capture
// only on a captured hold.
func TestUncollected_Constraints(t *testing.T) {
	ctx := context.Background()
	db := newLedgerDB(t)
	maker, checker := uuid.New(), uuid.New()
	update := func(set string, args ...any) error {
		return inSuperTx(ctx, db, func(tx pgx.Tx) error {
			id, err := uncollectedCharge(ctx, tx, uuid.New())
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE uncollected_charges SET `+set+` WHERE id = $1`, append([]any{id}, args...)...)
			return err
		})
	}
	for _, tc := range []struct {
		name string
		set  string
		args []any
		code string
	}{
		{"collected", "status = 'collected', collected_at = now()", nil, ""},
		{"a write-off requested", "status = 'write_off_requested', requested_by = $2, request_reason = 'closed', requested_at = now()", []any{maker}, ""},
		{"written off by another", "status = 'written_off', requested_by = $2, request_reason = 'closed', requested_at = now(), decided_by = $3, decided_at = now()", []any{maker, checker}, ""},
		{"collected without a time", "status = 'collected'", nil, "23514"},
		{"a time without collecting", "collected_at = now()", nil, "23514"},
		{"requested without a reason", "status = 'write_off_requested', requested_by = $2, requested_at = now()", []any{maker}, "23514"},
		{"requested and decided", "status = 'write_off_requested', requested_by = $2, request_reason = 'x', requested_at = now(), decided_by = $3", []any{maker, checker}, "23514"},
		{"written off by its maker", "status = 'written_off', requested_by = $2, request_reason = 'x', requested_at = now(), decided_by = $2, decided_at = now()", []any{maker}, "23514"},
		{"written off undecided", "status = 'written_off'", nil, "23514"},
		{"no tokens", "tokens = 0", nil, "23514"},
		{"no events", "events = 0", nil, "23514"},
		{"an unknown status", "status = 'forgiven'", nil, "23514"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := update(tc.set, tc.args...)
			if tc.code == "" && err != nil {
				t.Fatal(err)
			}
			if tc.code != "" {
				wantCode(t, err, tc.code)
			}
		})
	}
	t.Run("one charge per hold", func(t *testing.T) {
		err := inSuperTx(ctx, db, func(tx pgx.Tx) error {
			tenant := uuid.New()
			id, err := uncollectedCharge(ctx, tx, tenant)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO uncollected_charges (id, tenant_id, account_id, hold_id, tokens, events, status, created_at)
				SELECT $2, tenant_id, account_id, hold_id, 1, 1, 'open', now() FROM uncollected_charges WHERE id = $1`, id, uuid.New())
			return err
		})
		wantCode(t, err, "23505")
	})
	t.Run("a late capture only on a captured hold", func(t *testing.T) {
		err := inSuperTx(ctx, db, func(tx pgx.Tx) error {
			_, hold, err := expiredHold(ctx, tx, uuid.New())
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE holds SET captured_late = true WHERE id = $1`, hold)
			return err
		})
		wantCode(t, err, "23514")
	})
	t.Run("an unknown change", func(t *testing.T) {
		err := inSuperTx(ctx, db, func(tx pgx.Tx) error {
			tenant := uuid.New()
			id, err := uncollectedCharge(ctx, tx, tenant)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO uncollected_charge_changes (id, tenant_id, charge_id, change, to_status, at)
				VALUES ($1, $2, $3, 'forgiven', 'open', now())`, uuid.New(), tenant, id)
			return err
		})
		wantCode(t, err, "23514")
	})
}

// TestUncollected_Roles (task 11.7): ledger_uncollected_review reads
// every client's charges and their changes, only inside WithRoleTx, and
// writes none; ledger_settlement sees only charges still to collect;
// the service can't rewrite or delete the audit trail.
func TestUncollected_Roles(t *testing.T) {
	ctx := context.Background()
	db := newLedgerDB(t)
	var collected uuid.UUID
	for i := range 2 {
		if err := inSuperTx(ctx, db, func(tx pgx.Tx) error {
			tenant := uuid.New()
			id, err := uncollectedCharge(ctx, tx, tenant)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO uncollected_charge_changes (id, tenant_id, charge_id, change, to_status, at)
				VALUES ($1, $2, $3, 'recorded', 'open', now())`, uuid.New(), tenant, id); err != nil {
				return err
			}
			if i == 1 {
				collected = id
				_, err = tx.Exec(ctx, `UPDATE uncollected_charges SET status = 'collected', collected_at = now() WHERE id = $1`, id)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(role, query string) int {
		t.Helper()
		var n int
		if err := db.app.WithRoleTx(ctx, role, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			n, err = count(ctx, tx, query)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := read("ledger_uncollected_review", `SELECT count(*) FROM uncollected_charges`); n != 2 {
		t.Fatalf("the review role sees %d charges, want 2", n)
	}
	if n := read("ledger_uncollected_review", `SELECT count(*) FROM uncollected_charge_changes`); n != 2 {
		t.Fatalf("the review role sees %d changes, want 2", n)
	}
	if n := read("ledger_settlement", `SELECT count(*) FROM uncollected_charges`); n != 1 {
		t.Fatalf("settlement sees %d charges, want the open 1", n)
	}
	if outside, err := count(ctx, db.app, `SELECT count(*) FROM uncollected_charges`); err != nil || outside != 0 {
		t.Fatalf("outside WithRoleTx: %d, %v", outside, err)
	}
	err := db.app.WithRoleTx(ctx, "ledger_uncollected_review", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE uncollected_charges SET status = 'open' WHERE id = $1`, collected)
		return err
	})
	wantCode(t, err, "42501")
	for _, stmt := range []string{`UPDATE uncollected_charge_changes SET reason = 'x'`, `DELETE FROM uncollected_charge_changes`, `DELETE FROM uncollected_charges`} {
		err := db.app.WithRoleTx(ctx, "ledger_service", func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
		wantCode(t, err, "42501")
	}
}
