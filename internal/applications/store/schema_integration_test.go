//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx" database/sql driver, for goose's Down round trip only
	"github.com/pressly/goose/v3"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

const (
	rlsViolation    = "42501" // also insufficient_privilege
	checkViolation  = "23514"
	fkViolation     = "23503"
	uniqueViolation = "23505"
	notNull         = "23502"
)

// clientTables are the tables holding a client's rows, each with the
// standard tenant policy.
var clientTables = []string{
	"applications", "application_items", "mno_options", "ops_tickets",
	"ticket_notes", "sla_timers", "state_changes", "notifications", "ticket_checks", "operator_batch_items",
}

// TestMigration_DownThenUp: Down really undoes Up, schema and roles.
func TestMigration_DownThenUp(t *testing.T) {
	ctx := context.Background()
	db := newAppsDB(t)
	if _, err := db.super.Exec(ctx, `DROP ROLE applications_app`); err != nil {
		t.Fatalf("drop applications_app: %v", err)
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
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = 'applications'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_roles WHERE rolname IN ('applications_service', 'applications_system')`).Scan(&roles); err != nil {
		t.Fatal(err)
	}
	if schema != 0 || roles != 0 {
		t.Fatalf("after DownTo(0): %d applications schema(s), %d applications role(s) remain", schema, roles)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
}

// TestStates_EqualTheDomain: the database's states are the state
// machine's, in its order (data model §13).
func TestStates_EqualTheDomain(t *testing.T) {
	db := newAppsDB(t)
	rows, err := db.super.Query(context.Background(),
		`SELECT unnest(enum_range(NULL::applications.item_state))::text`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, s := range domain.States {
		want = append(want, string(s))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the database's states %v; the domain's %v", got, want)
	}
	rows, err = db.super.Query(context.Background(), `SELECT unnest(enum_range(NULL::applications.kind))::text`)
	if err != nil {
		t.Fatal(err)
	}
	kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var wantKinds []string
	for _, k := range domain.Kinds {
		wantKinds = append(wantKinds, string(k))
	}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("the database's kinds %v; the domain's %v", kinds, wantKinds)
	}
}

// TestRLS_ClientTables: every client table carries the standard tenant
// policy, checked the canonical way. Each case builds its parents in the
// same tenant transaction and counts only the rows it tags.
func TestRLS_ClientTables(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	// upTo inserts a fresh tree's rows up to and including table, the
	// last one changed by tag.
	upTo := func(table string, tag row) func(_ context.Context, tx pgx.Tx, tenant uuid.UUID) error {
		return func(_ context.Context, tx pgx.Tx, tenant uuid.UUID) error {
			for _, r := range newTree(tenant).rows() {
				if r.table == table {
					return insert(ctx, tx, r.table, with(r.row, tag))
				}
				if err := insert(ctx, tx, r.table, r.row); err != nil {
					return err
				}
			}
			t.Fatalf("no table %s in the tree", table)
			return nil
		}
	}
	cases := map[string]struct {
		tag   row
		count string
	}{
		"applications":         {row{"purpose": "rls"}, `SELECT count(*) FROM applications WHERE purpose = 'rls'`},
		"application_items":    {row{"network": "RLS"}, `SELECT count(*) FROM application_items WHERE network = 'RLS'`},
		"mno_options":          {row{"code": "rls"}, `SELECT count(*) FROM mno_options WHERE code = 'rls'`},
		"ops_tickets":          {row{"assignee_id": uuid.Nil}, `SELECT count(*) FROM ops_tickets WHERE assignee_id = '00000000-0000-0000-0000-000000000000'`},
		"ticket_notes":         {row{"body": "rls"}, `SELECT count(*) FROM ticket_notes WHERE body = 'rls'`},
		"sla_timers":           {row{"phase": "applying"}, `SELECT count(*) FROM sla_timers WHERE phase = 'applying'`},
		"state_changes":        {row{"reason": "rls"}, `SELECT count(*) FROM state_changes WHERE reason = 'rls'`},
		"notifications":        {row{"read_at": now}, `SELECT count(*) FROM notifications WHERE read_at IS NOT NULL`},
		"ticket_checks":        {row{"note": "rls"}, `SELECT count(*) FROM ticket_checks WHERE note = 'rls'`},
		"operator_batch_items": {row{}, `SELECT count(*) FROM operator_batch_items`},
	}
	if len(cases) != len(clientTables) {
		t.Fatalf("%d cases for %d client tables", len(cases), len(clientTables))
	}
	for _, table := range clientTables {
		c := cases[table]
		t.Run(table, func(t *testing.T) {
			testkit.AssertRowLevelSecurity(t, db.app, upTo(table, c.tag),
				func(ctx context.Context, tx pgx.Tx) (int, error) { return count(ctx, tx, c.count), nil })
		})
	}
	for _, table := range []string{"processed_events", "outbox_events", "idempotency_keys", "operator_batches"} {
		if n := count(ctx, db.super, `SELECT count(*) FROM pg_policies WHERE schemaname = 'applications' AND tablename = $1`, table); n != 0 {
			t.Errorf("%s has %d policies; it's global", table, n)
		}
	}
}

// TestKeys_ChildrenStayWithTheirTenant: a foreign key check ignores RLS,
// so children reference (id, tenant_id); a client that learned another
// client's IDs can't attach anything to them.
func TestKeys_ChildrenStayWithTheirTenant(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	theirs := newTree(b)
	seedTree(t, db, theirs)
	// Their second application (no ticket yet) and second state change
	// (no notification yet), so each case's only fault is the tenant.
	theirApp := seed(t, db, "applications", senderIDApplication(b))
	theirChange := seed(t, db, "state_changes", stateChange(id(theirs.item), b))
	for name, r := range map[string]tableRow{
		"an item on their application":   {"application_items", with(item(id(theirs.app), a), row{"network": "AIRTEL_KE"})},
		"an option on their item":        {"mno_options", with(option(id(theirs.item), a), row{"code": "OTHER"})},
		"a ticket on their application":  {"ops_tickets", ticket(theirApp, a)},
		"a note on their ticket":         {"ticket_notes", note(id(theirs.ticket), a)},
		"a timer on their item":          {"sla_timers", with(timer(id(theirs.item), a), row{"phase": "applying"})},
		"a state change on their item":   {"state_changes", stateChange(id(theirs.item), a)},
		"a notification of their change": {"notifications", notification(theirChange, a)},
		"a check on their ticket":        {"ticket_checks", with(check(id(theirs.ticket), a), row{"document_type": "authorisation_letter"})},
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, asTenant(ctx, db.app, a, func(tx pgx.Tx) error { return insert(ctx, tx, r.table, r.row) }), fkViolation)
		})
	}
	t.Run("their item in a batch, as mine", func(t *testing.T) {
		// Their item isn't in a batch yet: theirs.batchItem was seeded
		// with it, so a second one, the tenant aside, is the unique key.
		other := seed(t, db, "application_items", with(item(id(theirs.app), b), row{"network": "AIRTEL_KE"}))
		bt := batch()
		mustInsert(t, db.super, "operator_batches", bt)
		err := asTenant(ctx, db.app, a, func(tx pgx.Tx) error {
			return insert(ctx, tx, "operator_batch_items", batchItem(id(bt), other, a))
		})
		wantCode(t, err, fkViolation)
	})
	t.Run("a note about their item on my ticket", func(t *testing.T) {
		mine := newTree(a)
		err := asTenant(ctx, db.app, a, func(tx pgx.Tx) error {
			for _, r := range mine.rows()[:4] {
				if err := insert(ctx, tx, r.table, r.row); err != nil {
					return err
				}
			}
			return insert(ctx, tx, "ticket_notes", with(note(id(mine.ticket), a), row{"item_id": id(theirs.item)}))
		})
		wantCode(t, err, fkViolation)
	})
}

// TestKeys_TheChosenOptionIsTheItemsOwn: an item can only choose one of
// its own options, never another network's.
func TestKeys_TheChosenOptionIsTheItemsOwn(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	tn := uuid.New()
	tr := newTree(tn)
	seedTree(t, db, tr)
	other := with(item(id(tr.app), tn), row{"network": "AIRTEL_KE"})
	mustInsert(t, db.super, "application_items", other)
	theirs := option(id(other), tn)
	mustInsert(t, db.super, "mno_options", theirs)

	_, err := db.super.Exec(ctx, `UPDATE application_items SET chosen_option_id = $1 WHERE id = $2`, id(theirs), id(tr.item))
	wantCode(t, err, fkViolation)
	_, err = db.super.Exec(ctx, `UPDATE application_items SET chosen_option_id = $1 WHERE id = $2`, id(tr.option), id(tr.item))
	wantCode(t, err, "")
}

// TestSystemRole: applications_system reads every client's rows (staff's
// queue, the sweeps and billing's events find their work) and writes
// nothing: the work happens in the client's own transaction. It applies
// only inside WithRoleTx.
func TestSystemRole(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	for _, tn := range []uuid.UUID{uuid.New(), uuid.New()} {
		seedTree(t, db, newTree(tn))
	}
	for _, table := range clientTables {
		if n := roleCount(t, db, systemRole, "SELECT count(*) FROM "+table); n != 2 {
			t.Errorf("applications_system sees %d of %s's 2 rows", n, table)
		}
		if n := count(ctx, db.app, "SELECT count(*) FROM "+table); n != 0 {
			t.Errorf("outside WithRoleTx and a tenant, %s shows %d rows", table, n)
		}
	}
	for name, stmt := range map[string]string{
		"insert an application":   `INSERT INTO applications (id, tenant_id, environment, kind, country_code, currency, name, purpose, created_by, created_at, updated_at) VALUES (gen_random_uuid(), gen_random_uuid(), 'live', 'sender_id', 'KE', 'KES', 'X', 'x', gen_random_uuid(), now(), now())`,
		"assign a ticket":         `UPDATE ops_tickets SET assignee_id = gen_random_uuid()`,
		"stop a timer":            `UPDATE sla_timers SET stopped_at = now()`,
		"read a notification":     `UPDATE notifications SET read_at = now()`,
		"release an option":       `UPDATE mno_options SET status = 'released'`,
		"record an MNO reference": `UPDATE application_items SET mno_reference = 'x'`,
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, asRole(ctx, db.app, systemRole, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, stmt)
				return err
			}), rlsViolation)
		})
	}
	var inherit bool
	if err := db.super.QueryRow(ctx, `
		SELECT m.inherit_option FROM pg_auth_members m
		JOIN pg_roles r ON r.oid = m.roleid JOIN pg_roles g ON g.oid = m.member
		WHERE r.rolname = 'applications_system' AND g.rolname = 'applications_service'`).Scan(&inherit); err != nil {
		t.Fatal(err)
	}
	if inherit {
		t.Error("applications_system is granted to applications_service with inheritance")
	}
}

// TestGuards_StateChangesAreRecorded: a new item starts in draft, and an
// item's state moves only with its history row in the same transaction,
// from and to matching (data model §13). Checked at commit.
func TestGuards_StateChangesAreRecorded(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	tn := uuid.New()
	app := senderIDApplication(tn)
	mustInsert(t, db.super, "applications", app)
	fresh := func(t *testing.T) uuid.UUID {
		t.Helper()
		it := with(item(id(app), tn), row{"network": newNetwork()})
		mustInsert(t, db.super, "application_items", it)
		return id(it)
	}
	move := func(itemID uuid.UUID, from, to string, record bool) func(tx pgx.Tx) error {
		return func(tx pgx.Tx) error {
			if record {
				if err := insert(ctx, tx, "state_changes", with(stateChange(itemID, tn), row{"from_state": from, "to_state": to})); err != nil {
					return err
				}
			}
			_, err := tx.Exec(ctx, `UPDATE application_items SET state = $1, state_changed_at = now() WHERE id = $2`, to, itemID)
			return err
		}
	}

	t.Run("a new item not in draft", func(t *testing.T) {
		err := insert(ctx, db.super, "application_items", with(item(id(app), tn), row{"network": "NEWBORN", "state": "submitted"}))
		wantCode(t, err, checkViolation)
	})
	t.Run("a move with its history", func(t *testing.T) {
		wantCode(t, asTenant(ctx, db.app, tn, move(fresh(t), "draft", "submitted", true)), "")
	})
	t.Run("a move without history", func(t *testing.T) {
		wantCode(t, asTenant(ctx, db.app, tn, move(fresh(t), "draft", "submitted", false)), checkViolation)
	})
	t.Run("a move whose history says otherwise", func(t *testing.T) {
		it := fresh(t)
		err := asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			if err := insert(ctx, tx, "state_changes", with(stateChange(it, tn), row{"from_state": "draft", "to_state": "withdrawn", "event": "withdraw"})); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE application_items SET state = 'submitted' WHERE id = $1`, it)
			return err
		})
		wantCode(t, err, checkViolation)
	})
	t.Run("history from an earlier transaction", func(t *testing.T) {
		it := fresh(t)
		mustInsert(t, db.super, "state_changes", with(stateChange(it, tn), row{"from_state": "draft", "to_state": "submitted"}))
		wantCode(t, asTenant(ctx, db.app, tn, move(it, "draft", "submitted", false)), checkViolation)
	})
	t.Run("two moves in one transaction, each recorded", func(t *testing.T) {
		it := fresh(t)
		err := asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			if err := move(it, "draft", "submitted", true)(tx); err != nil {
				return err
			}
			return move(it, "submitted", "withdrawn", true)(tx)
		})
		wantCode(t, err, "")
	})
	t.Run("two moves in one transaction, one recorded", func(t *testing.T) {
		it := fresh(t)
		err := asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			if err := move(it, "draft", "submitted", true)(tx); err != nil {
				return err
			}
			return move(it, "submitted", "withdrawn", false)(tx)
		})
		wantCode(t, err, checkViolation)
	})
	t.Run("the owner too", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE application_items SET state = 'submitted' WHERE id = $1`, fresh(t))
		wantCode(t, err, checkViolation)
	})
	t.Run("other columns move freely", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE application_items SET mno_reference = 'SAF-1' WHERE id = $1`, fresh(t))
		wantCode(t, err, "")
	})
}

// newNetwork gives each item its own network, so items don't collide on
// (application, network).
func newNetwork() string {
	return "NET_" + strings.ToUpper(uuid.NewString()[:8])
}
