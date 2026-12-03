//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx" database/sql driver, for goose's Down round trip only
	"github.com/pressly/goose/v3"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

const rlsViolation = "42501" // also insufficient_privilege

// TestMigration_DownThenUp: Down really undoes Up, schema, type, sequence
// and both roles.
func TestMigration_DownThenUp(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	if _, err := db.super.Exec(ctx, `DROP ROLE messaging_app`); err != nil {
		t.Fatalf("drop messaging_app: %v", err)
	}
	sqlDB, err := sql.Open("pgx", db.pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS(migrationsDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("DownTo(0): %v", err)
	}
	var schema, roles int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = 'messaging'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_roles WHERE rolname IN ('messaging_service', 'messaging_system')`).Scan(&roles); err != nil {
		t.Fatal(err)
	}
	if schema != 0 || roles != 0 {
		t.Fatalf("after DownTo(0): %d messaging schema(s), %d messaging role(s) remain", schema, roles)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
}

// TestRLS_StandardTables: every client table carries the standard tenant
// policy, checked the canonical way. Each case counts only its own rows.
func TestRLS_StandardTables(t *testing.T) {
	db := newMessagingDB(t)
	parentCampaign := func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (uuid.UUID, error) {
		r := campaignRow(tenant)
		return r["id"].(uuid.UUID), insert(ctx, tx, "campaigns", r)
	}
	parentMessage := func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (uuid.UUID, error) {
		r := messageRow(tenant)
		return r["id"].(uuid.UUID), insert(ctx, tx, "messages", r)
	}
	cases := []struct {
		table  string
		insert func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error
	}{
		{"campaigns", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			_, err := parentCampaign(ctx, tx, tenant)
			return err
		}},
		{"handoff_batches", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			c, err := parentCampaign(ctx, tx, tenant)
			if err != nil {
				return err
			}
			return insert(ctx, tx, "handoff_batches", batchRow(tenant, c))
		}},
		{"messages", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			_, err := parentMessage(ctx, tx, tenant)
			return err
		}},
		{"handoffs", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			m, err := parentMessage(ctx, tx, tenant)
			if err != nil {
				return err
			}
			return insert(ctx, tx, "handoffs", handoffRow(tenant, m))
		}},
		{"limits", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			return insert(ctx, tx, "limits", limitRow(tenant))
		}},
		{"limit_warnings", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			l := limitRow(tenant)
			if err := insert(ctx, tx, "limits", l); err != nil {
				return err
			}
			return insert(ctx, tx, "limit_warnings", row{"tenant_id": tenant, "limit_id": l["id"], "period_start": "2026-11-23"})
		}},
		{"uploads", func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			return insert(ctx, tx, "uploads", uploadRow(tenant))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			var mine []uuid.UUID
			testkit.AssertRowLevelSecurity(t, db.app,
				func(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
					mine = append(mine, tenant)
					return tc.insert(ctx, tx, tenant)
				},
				func(ctx context.Context, tx pgx.Tx) (int, error) {
					var n int
					err := tx.QueryRow(ctx, "SELECT count(*) FROM messaging."+tc.table+" WHERE tenant_id = ANY($1)", mine).Scan(&n)
					return n, err
				})
		})
	}
}

// TestKeys_StayInsideTheTenant: a foreign key check ignores RLS, so
// children reference their parent by (id, tenant_id). A client can't
// attach its rows to another client's, even knowing the IDs.
func TestKeys_StayInsideTheTenant(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	a, b := newID(), newID()
	camp, msg := campaignRow(b), messageRow(b)
	batch := batchRow(b, camp["id"].(uuid.UUID))
	if err := db.app.WithTenantTx(ctx, b, func(ctx context.Context, tx pgx.Tx) error {
		for _, ins := range []struct {
			table string
			r     row
		}{{"campaigns", camp}, {"handoff_batches", batch}, {"messages", msg}} {
			if err := insert(ctx, tx, ins.table, ins.r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(ctx context.Context, tx pgx.Tx) error{
		"a message in B's campaign": func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "messages", with(messageRow(a), row{"campaign_id": camp["id"]}))
		},
		"a message under B's batch": func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "messages", with(messageRow(a), row{"batch_id": batch["id"]}))
		},
		"a batch in B's campaign": func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "handoff_batches", batchRow(a, camp["id"].(uuid.UUID)))
		},
		"a hand-off of B's message": func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "handoffs", handoffRow(a, msg["id"].(uuid.UUID)))
		},
		"a hand-off of B's batch": func(ctx context.Context, tx pgx.Tx) error {
			return insert(ctx, tx, "handoffs", with(handoffRow(a, uuid.Nil), row{"message_id": drop, "batch_id": batch["id"]}))
		},
	}
	for name, try := range cases {
		t.Run(name, func(t *testing.T) {
			err := db.app.WithTenantTx(ctx, a, try)
			wantCode(t, err, "23503")
		})
	}
}

// TestSystemRole: messaging_system takes delivery reports and moves
// messages across clients, nothing more, and only inside WithRoleTx.
func TestSystemRole(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	a, b := newID(), newID()
	ma, mb := messageRow(a), messageRow(b)
	mustInsert(t, ctx, db.super, "messages", ma)
	mustInsert(t, ctx, db.super, "messages", mb)
	ca := with(startedCampaign(a), row{"status": "sending", "expanded_at": time.Now()})
	mustInsert(t, ctx, db.super, "campaigns", ca)
	ba := batchRow(a, ca["id"].(uuid.UUID))
	mustInsert(t, ctx, db.super, "handoff_batches", ba)
	ua, ub := with(uploadRow(a), row{"status": "scanning"}), uploadRow(b)
	mustInsert(t, ctx, db.super, "uploads", ua)
	mustInsert(t, ctx, db.super, "uploads", ub)

	t.Run("hands a campaign's batch off and settles it (task 7.11)", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			if err := insert(ctx, tx, "handoffs", with(handoffRow(a, uuid.Nil), row{"message_id": drop, "batch_id": ba["id"], "queue": "VASPRO_OUTBOX_API"})); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE handoff_batches SET status = 'handed_off', handoff_attempts = 1 WHERE id = $1`, ba["id"]); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE handoff_batches SET status = 'settled', settled_at = now() WHERE id = $1`, ba["id"]); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE campaigns SET status = 'completed', finished_at = now(), delivered = 2 WHERE id = $1`, ca["id"])
			return err
		})
		wantCode(t, err, "")
	})
	t.Run("scans and counts an upload, sweeps another client's (task 7.11)", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			if n := count(ctx, tx, `SELECT count(*) FROM uploads WHERE tenant_id IN ($1, $2)`, a, b); n != 2 {
				t.Errorf("sees %d uploads, want 2", n)
			}
			if _, err := tx.Exec(ctx, `UPDATE uploads SET status = 'ready', finished_at = now(), rows_valid = 3, rows_invalid = 0, size_bytes = 40, sha256 = '\x01' WHERE id = $1`, ua["id"]); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE uploads SET deleted_at = now() WHERE id = $1`, ub["id"])
			return err
		})
		wantCode(t, err, "")
	})

	t.Run("schedules and delivers the sandbox simulator's reports (task 7.13)", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			r := sandboxReportRow(a)
			if err := insert(ctx, tx, "sandbox_reports", r); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE sandbox_reports SET delivered_at = now() WHERE id = $1`, r["id"])
			return err
		})
		wantCode(t, err, "")
	})

	t.Run("sees both clients' messages and campaigns", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			if n := count(ctx, tx, `SELECT count(*) FROM messages WHERE tenant_id IN ($1, $2)`, a, b); n != 2 {
				t.Errorf("sees %d messages, want 2", n)
			}
			if n := count(ctx, tx, `SELECT count(*) FROM campaigns WHERE tenant_id = $1`, a); n != 1 {
				t.Errorf("sees %d campaigns, want 1", n)
			}
			return nil
		})
		wantCode(t, err, "")
	})
	t.Run("takes a report and moves a message to delivered", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			if err := insert(ctx, tx, "delivery_reports", reportRow(a, ma["id"].(uuid.UUID))); err != nil {
				return err
			}
			if err := insert(ctx, tx, "unmatched_reports", unmatchedRow()); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE messages SET status = 'delivered', billable = true, sent_at = now(), final_at = now(), smsc_accepted_at = now() WHERE id = $1`, ma["id"])
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE messages SET hold_settled_at = now() WHERE id = $1`, ma["id"])
			return err
		})
		wantCode(t, err, "")
	})
	t.Run("hands a message off: logs it and counts the attempt (task 7.8)", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			if err := insert(ctx, tx, "handoffs", handoffRow(b, mb["id"].(uuid.UUID))); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE messages SET handoff_attempts = handoff_attempts + 1, status = 'sent', sent_at = now() WHERE id = $1`, mb["id"])
			return err
		})
		wantCode(t, err, "")
	})
	t.Run("puts a refused submission back to be handed off again (task 7.9)", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE messages SET status = 'accepted', next_handoff_at = now() + interval '1 minute' WHERE id = $1`, mb["id"])
			return err
		})
		wantCode(t, err, "")
	})
	t.Run("redacts a message", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE messages SET recipient = NULL, text = NULL, redacted_at = now() WHERE id = $1`, ma["id"])
			return err
		})
		wantCode(t, err, "")
	})
	denied := map[string]string{
		"creates a message":          `INSERT INTO messages (id, tenant_id, recipient_hash, sender_id, purpose, encoding, segments, tokens, status) VALUES (gen_random_uuid(), gen_random_uuid(), '\x01', 'VASPRO', 'transactional', 'gsm7', 1, 1, 'accepted')`,
		"changes a correlator":       `UPDATE messages SET correlator = correlator + 1000`,
		"reads limits":               `SELECT count(*) FROM limits`,
		"reads the hand-off log":     `SELECT count(*) FROM handoffs`,
		"rewrites the hand-off log":  `UPDATE handoffs SET outcome = 'nacked'`,
		"deletes the hand-off log":   `DELETE FROM handoffs`,
		"deletes a report":           `DELETE FROM delivery_reports`,
		"rewrites a report":          `UPDATE delivery_reports SET effect = 'none'`,
		"deletes an unmatched one":   `DELETE FROM unmatched_reports`,
		"rewrites an unmatched one":  `UPDATE unmatched_reports SET reason = 'legacy'`,
		"creates a campaign's batch": `INSERT INTO handoff_batches (id, tenant_id, campaign_id, messages, tokens, status) VALUES (gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1, 1, 'held')`,
		"changes a batch's tokens":   `UPDATE handoff_batches SET tokens = 9`,
		"creates an upload":          `INSERT INTO uploads (id, tenant_id, file_name, content_type, object_key, upload_expires_at, delete_after) VALUES (gen_random_uuid(), gen_random_uuid(), 'f', 'text/csv', 'k', now(), now())`,
		"changes an upload's key":    `UPDATE uploads SET object_key = 'other'`,
		"deletes an upload":          `DELETE FROM uploads`,
		"moves a campaign's cursor":  `UPDATE campaigns SET expand_cursor = 'x'`,
		"rewrites a sandbox report":  `UPDATE sandbox_reports SET dlrvalue = 'x'`,
		"deletes a sandbox report":   `DELETE FROM sandbox_reports`,
		"changes an environment":     `UPDATE messages SET environment = 'live'`,
	}
	for name, stmt := range denied {
		t.Run("can't: "+name, func(t *testing.T) {
			err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, stmt)
				return err
			})
			wantCode(t, err, rlsViolation)
		})
	}
	for name, stmt := range map[string]string{
		"rewrites a number": `UPDATE messages SET recipient = '+254700000099' WHERE id = $1`,
		"rewrites a text":   `UPDATE messages SET text = 'other' WHERE id = $1`,
	} {
		t.Run("can't: "+name+" (only redact it)", func(t *testing.T) {
			err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, stmt, mb["id"])
				return err
			})
			wantCode(t, err, "23514")
		})
	}
	t.Run("the service itself can't touch delivery reports", func(t *testing.T) {
		for _, stmt := range []string{
			`SELECT count(*) FROM delivery_reports`, `SELECT count(*) FROM unmatched_reports`,
			`INSERT INTO unmatched_reports (id, source, reason, raw) VALUES (gen_random_uuid(), 'kannel_v3', 'unparseable', 'x')`,
		} {
			_, err := db.app.Exec(ctx, stmt)
			wantCode(t, err, rlsViolation)
		}
	})
	t.Run("granted without inheritance", func(t *testing.T) {
		var inherit bool
		if err := db.super.QueryRow(ctx, `
			SELECT m.inherit_option FROM pg_auth_members m
			JOIN pg_roles r ON r.oid = m.roleid JOIN pg_roles g ON g.oid = m.member
			WHERE r.rolname = 'messaging_system' AND g.rolname = 'messaging_service'`).Scan(&inherit); err != nil {
			t.Fatal(err)
		}
		if inherit {
			t.Fatal("messaging_system is granted to messaging_service WITH INHERIT TRUE: it would apply outside WithRoleTx")
		}
	})
}

// TestGrants: what messaging_service may and may not change.
func TestGrants(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	tenant := newID()
	camp, msg, lim := campaignRow(tenant), messageRow(tenant), limitRow(tenant)
	batch := batchRow(tenant, camp["id"].(uuid.UUID))
	if err := db.app.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		for _, ins := range []struct {
			table string
			r     row
		}{
			{"campaigns", camp}, {"handoff_batches", batch}, {"messages", msg}, {"limits", lim},
			{"handoffs", handoffRow(tenant, msg["id"].(uuid.UUID))},
			{"limit_warnings", row{"tenant_id": tenant, "limit_id": lim["id"], "period_start": "2026-11-23"}},
			{"uploads", uploadRow(tenant)},
		} {
			if err := insert(ctx, tx, ins.table, ins.r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, stmt, code string
	}{
		{"a message's status", `UPDATE messages SET status = 'queued', send_after = now()`, ""},
		{"a message's hand-off count", `UPDATE messages SET handoff_attempts = 1`, ""},
		{"a message's correlator", `UPDATE messages SET correlator = correlator + 1`, rlsViolation},
		{"a message's number", `UPDATE messages SET recipient = '+254700000002'`, rlsViolation},
		{"a message's hash", `UPDATE messages SET recipient_hash = '\x09'`, rlsViolation},
		{"a message's text", `UPDATE messages SET text = 'other'`, rlsViolation},
		{"a message's sender", `UPDATE messages SET sender_id = 'OTHER'`, rlsViolation},
		{"a message's tokens", `UPDATE messages SET tokens = 0`, rlsViolation},
		{"a message's segments", `UPDATE messages SET segments = 2`, rlsViolation},
		{"a message's tenant", `UPDATE messages SET tenant_id = gen_random_uuid()`, rlsViolation},
		{"a message's redaction", `UPDATE messages SET redacted_at = now()`, rlsViolation},
		{"deleting a message", `DELETE FROM messages`, rlsViolation},
		{"a campaign's counts", `UPDATE campaigns SET accepted = accepted + 1, status = 'sending', started_at = now(), expanded_at = now()`, ""},
		{"a campaign's runner state", `UPDATE campaigns SET planned = 5, expand_cursor = 'c', next_batch_at = now(), reason_code = 'BAL-4002'`, ""},
		{"a campaign's engine ID", `UPDATE campaigns SET engine_id = 9000000123`, rlsViolation},
		{"a campaign's text after creation, its segments", `UPDATE campaigns SET segments = 2`, rlsViolation},
		{"a batch's attempts (the system's)", `UPDATE handoff_batches SET handoff_attempts = 1`, rlsViolation},
		{"an upload's confirmation", `UPDATE uploads SET status = 'scanning'`, ""},
		{"an upload's count (the system's)", `UPDATE uploads SET rows_valid = 1`, rlsViolation},
		{"an upload's key", `UPDATE uploads SET object_key = 'x'`, rlsViolation},
		{"deleting an upload", `DELETE FROM uploads`, rlsViolation},
		{"a message's environment", `UPDATE messages SET environment = 'sandbox'`, rlsViolation},
		{"the simulator's reports", `SELECT count(*) FROM sandbox_reports`, rlsViolation},
		{"a campaign's tenant", `UPDATE campaigns SET tenant_id = gen_random_uuid()`, rlsViolation},
		{"deleting a campaign", `DELETE FROM campaigns`, rlsViolation},
		{"a batch's status", `UPDATE handoff_batches SET status = 'handed_off'`, ""},
		{"a batch's tokens", `UPDATE handoff_batches SET tokens = 9`, rlsViolation},
		{"rewriting the hand-off log", `UPDATE handoffs SET outcome = 'nacked'`, rlsViolation},
		{"deleting the hand-off log", `DELETE FROM handoffs`, rlsViolation},
		{"a limit's value", `UPDATE limits SET value = 2000`, ""},
		{"a limit's scope", `UPDATE limits SET scope = 'sender_id', scope_ref = 'X'`, rlsViolation},
		{"deleting a warning", `DELETE FROM limit_warnings`, rlsViolation},
		{"the correlator sequence's next value", `SELECT setval('messaging.sms_correlator_seq', 200000000000000)`, rlsViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := db.app.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, tc.stmt)
				return err
			})
			wantCode(t, err, tc.code)
		})
	}
	t.Run("deleting a limit removes its warnings", func(t *testing.T) {
		err := db.app.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM limits WHERE id = $1`, lim["id"]); err != nil {
				return err
			}
			if n := count(ctx, tx, `SELECT count(*) FROM limit_warnings`); n != 0 {
				t.Errorf("%d warnings left", n)
			}
			return nil
		})
		wantCode(t, err, "")
	})
}

// TestCorrelator_FromTheSequence: the service's role gets correlators
// from the sequence, starting at 10^14 (ADR 0014), one per message.
func TestCorrelator_FromTheSequence(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	tenant := newID()
	var got []int64
	if err := db.app.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		for range 3 {
			r := messageRow(tenant)
			if err := insert(ctx, tx, "messages", r); err != nil {
				return err
			}
			var c int64
			if err := tx.QueryRow(ctx, `SELECT correlator FROM messages WHERE id = $1`, r["id"]).Scan(&c); err != nil {
				return err
			}
			got = append(got, c)
		}
		return nil
	}); err != nil {
		t.Fatalf("insert as messaging_app: %v", err)
	}
	want := []int64{firstCorrelator, firstCorrelator + 1, firstCorrelator + 2}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("correlators = %v, want %v", got, want)
		}
	}
}

// TestCorrelator_SequenceNeverWraps: after the last 16-digit value the
// sequence fails rather than cycling back onto used correlators.
func TestCorrelator_SequenceNeverWraps(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	if _, err := db.super.Exec(ctx, `SELECT setval('messaging.sms_correlator_seq', $1)`, lastCorrelator); err != nil {
		t.Fatal(err)
	}
	_, err := db.super.Exec(ctx, `SELECT nextval('messaging.sms_correlator_seq')`)
	wantCode(t, err, "2200H") // sequence_generator_limit_exceeded
}
