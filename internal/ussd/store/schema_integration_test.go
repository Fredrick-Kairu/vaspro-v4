//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx" database/sql driver, for goose's Down round trip only
	"github.com/pressly/goose/v3"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

const (
	rlsViolation       = "42501" // also insufficient_privilege
	checkViolation     = "23514"
	fkViolation        = "23503"
	uniqueViolation    = "23505"
	exclusionViolation = "23P01"
	notNull            = "23502"
)

// clientTables are the tables holding a client's rows, each with the
// standard tenant policy.
var clientTables = []string{"apps", "menu_versions", "codes", "daily_sessions", "low_balance_levels"}

// TestMigration_DownThenUp: Down really undoes Up, schema and roles.
func TestMigration_DownThenUp(t *testing.T) {
	ctx := context.Background()
	db := newUSSDDB(t)
	if _, err := db.super.Exec(ctx, `DROP ROLE ussd_app`); err != nil {
		t.Fatalf("drop ussd_app: %v", err)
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
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = 'ussd'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_roles WHERE rolname IN ('ussd_service', 'ussd_system')`).Scan(&roles); err != nil {
		t.Fatal(err)
	}
	if schema != 0 || roles != 0 {
		t.Fatalf("after DownTo(0): %d ussd schema(s), %d ussd role(s) remain", schema, roles)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
}

// TestEnums_EqualTheDomain: the database's kinds, statuses and modes
// are the domain's, in its order (data model §14).
func TestEnums_EqualTheDomain(t *testing.T) {
	db := newUSSDDB(t)
	labels := func(enum string) []string {
		rows, err := db.super.Query(context.Background(), `SELECT unnest(enum_range(NULL::ussd.`+enum+`))::text`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	var kinds, statuses, modes []string
	for _, k := range domain.Kinds {
		kinds = append(kinds, string(k))
	}
	for _, s := range domain.CodeStatuses {
		statuses = append(statuses, string(s))
	}
	for _, m := range domain.Modes {
		modes = append(modes, string(m))
	}
	for enum, want := range map[string][]string{"code_kind": kinds, "code_status": statuses, "app_mode": modes} {
		if got := labels(enum); len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("ussd.%s is %v; the domain's %v", enum, got, want)
		}
	}
}

// TestRLS_ClientTables: every client table carries the standard tenant
// policy, checked the canonical way.
func TestRLS_ClientTables(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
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
		"apps":               {row{"name": "rls"}, `SELECT count(*) FROM apps WHERE name = 'rls'`},
		"menu_versions":      {row{"number": 7}, `SELECT count(*) FROM menu_versions WHERE number = 7`},
		"codes":              {row{"reason": "rls"}, `SELECT count(*) FROM codes WHERE reason = 'rls'`},
		"daily_sessions":     {row{"network": "RLS"}, `SELECT count(*) FROM daily_sessions WHERE network = 'RLS'`},
		"low_balance_levels": {row{"level_tokens": "99"}, `SELECT count(*) FROM low_balance_levels WHERE level_tokens = 99`},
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
	// Enabled and forced: the owner (migrations, ops) is held to it too.
	for _, table := range clientTables {
		var enabled, forced bool
		if err := db.super.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class
			WHERE oid = ('ussd.' || $1)::regclass`, table).Scan(&enabled, &forced); err != nil {
			t.Fatal(err)
		}
		if !enabled || !forced {
			t.Errorf("%s: RLS enabled %v, forced %v", table, enabled, forced)
		}
	}
	for _, table := range []string{"processed_events", "outbox_events", "idempotency_keys"} {
		if n := count(ctx, db.super, `SELECT count(*) FROM pg_policies WHERE schemaname = 'ussd' AND tablename = $1`, table); n != 0 {
			t.Errorf("%s has %d policies; it's global", table, n)
		}
	}
}

// TestKeys_ChildrenStayWithTheirTenant: a foreign key check ignores RLS,
// so children reference (id, tenant_id); a client that learned another
// client's IDs can't attach anything to them.
func TestKeys_ChildrenStayWithTheirTenant(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	theirs := newTree(b)
	seedTree(t, db, theirs)
	for name, r := range map[string]tableRow{
		"a version of their app": {"menu_versions", version(id(theirs.app), a, 2)},
		"a channel on their app": {"codes", with(channel(a, nextExtension()), row{"app_id": id(theirs.app)})},
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, asTenant(ctx, db.app, a, func(tx pgx.Tx) error { return insert(ctx, tx, r.table, r.row) }), fkViolation)
		})
	}
	// The current-version guard refuses this before the key is checked
	// (a version of another app); the key would too.
	t.Run("their version as my app's current", func(t *testing.T) {
		mine := menuApp(a)
		err := asTenant(ctx, db.app, a, func(tx pgx.Tx) error {
			if err := insert(ctx, tx, "apps", mine); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE apps SET current_version_id = $1 WHERE id = $2`, id(theirs.version), id(mine))
			return err
		})
		wantCode(t, err, checkViolation)
	})
}

// TestSystemRole: ussd_system reads every client's rows (a session's
// start finds the dialled code's tenant and app; the pool and the sweeps
// read across clients) and writes nothing. It applies only inside
// WithRoleTx.
func TestSystemRole(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
	for _, tn := range []uuid.UUID{uuid.New(), uuid.New()} {
		seedTree(t, db, newTree(tn))
	}
	for _, table := range clientTables {
		if n := roleCount(t, db, systemRole, "SELECT count(*) FROM "+table); n != 2 {
			t.Errorf("ussd_system sees %d of %s's 2 rows", n, table)
		}
		if n := count(ctx, db.app, "SELECT count(*) FROM "+table); n != 0 {
			t.Errorf("outside WithRoleTx and a tenant, %s shows %d rows", table, n)
		}
	}
	for name, stmt := range map[string]string{
		"insert an app":   `INSERT INTO apps (id, tenant_id, environment, name, mode, default_message, created_at, updated_at) VALUES (gen_random_uuid(), gen_random_uuid(), 'live', 'x', 'menu', 'x', now(), now())`,
		"release a code":  `UPDATE codes SET status = 'released', released_at = now()`,
		"count a session": `UPDATE daily_sessions SET sessions = sessions + 1`,
		"rename an app":   `UPDATE apps SET name = 'x'`,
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
		WHERE r.rolname = 'ussd_system' AND g.rolname = 'ussd_service'`).Scan(&inherit); err != nil {
		t.Fatal(err)
	}
	if inherit {
		t.Error("ussd_system is granted to ussd_service with inheritance")
	}
}

// TestGuards_PublishedVersions: a published menu version is never
// changed, by any role, the owner included; a draft is published by
// setting its status and time together; an app's current version is one
// of its own published versions (data model §14).
func TestGuards_PublishedVersions(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
	tn := uuid.New()
	tr := newTree(tn)
	seedTree(t, db, tr)

	for name, stmt := range map[string]string{
		"its nodes":        `UPDATE menu_versions SET nodes = '{"start": "other"}' WHERE id = $1`,
		"back to draft":    `UPDATE menu_versions SET status = 'draft', published_at = NULL WHERE id = $1`,
		"its publish time": `UPDATE menu_versions SET published_at = published_at + interval '1 second' WHERE id = $1`,
	} {
		t.Run("a published version's "+name, func(t *testing.T) {
			_, err := db.super.Exec(ctx, stmt, id(tr.version))
			wantCode(t, err, checkViolation)
		})
	}

	draft := version(id(tr.app), tn, 2)
	mustInsert(t, db.super, "menu_versions", draft)
	t.Run("a draft is edited", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE menu_versions SET nodes = '{"start": "menu"}' WHERE id = $1`, id(draft))
		wantCode(t, err, "")
	})
	t.Run("a second draft", func(t *testing.T) {
		wantCode(t, insert(ctx, db.super, "menu_versions", version(id(tr.app), tn, 3)), uniqueViolation)
	})
	t.Run("a draft as the current version", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE apps SET current_version_id = $1 WHERE id = $2`, id(draft), id(tr.app))
		wantCode(t, err, checkViolation)
	})
	other := menuApp(tn)
	mustInsert(t, db.super, "apps", other)
	t.Run("another app's version as current", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE apps SET current_version_id = $1 WHERE id = $2`, id(tr.version), id(other))
		wantCode(t, err, checkViolation)
	})
	t.Run("the draft published, then current", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE menu_versions SET status = 'published', published_at = now() WHERE id = $1`, id(draft))
		wantCode(t, err, "")
		_, err = db.super.Exec(ctx, `UPDATE apps SET current_version_id = $1 WHERE id = $2`, id(draft), id(tr.app))
		wantCode(t, err, "")
	})
	t.Run("rolled back to the first", func(t *testing.T) {
		_, err := db.super.Exec(ctx, `UPDATE apps SET current_version_id = $1 WHERE id = $2`, id(tr.version), id(tr.app))
		wantCode(t, err, "")
	})
}

// TestCodes_OneLiveAllocationPerExtension: no two live channels or
// ranges overlap on a parent, whoever holds them; a released one frees
// its extensions; a dedicated code is live once per network.
func TestCodes_OneLiveAllocationPerExtension(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	ext := nextExtension() + 1000
	rng := func(tenant uuid.UUID, from, to int) row {
		return with(channel(tenant, from), row{"kind": "ussd_extension_range", "extension_to": to})
	}
	mustInsert(t, db.super, "codes", rng(a, ext, ext+9))
	for name, r := range map[string]row{
		"the same channel, another client":    channel(b, ext),
		"a channel inside the range":          channel(b, ext+5),
		"a range overlapping its end":         rng(b, ext+9, ext+18),
		"a range around it":                   rng(b, ext-1, ext+10),
		"a reserved channel inside the range": with(channel(b, ext+3), row{"status": "reserved", "source": "v3", "source_ref": "v3:1"}),
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, insert(ctx, db.super, "codes", r), exclusionViolation)
		})
	}
	t.Run("the next extension along", func(t *testing.T) {
		wantCode(t, insert(ctx, db.super, "codes", channel(b, ext+10)), "")
	})
	t.Run("the same parent and extension in the sandbox", func(t *testing.T) {
		wantCode(t, insert(ctx, db.super, "codes", with(channel(b, ext), row{"environment": "sandbox"})), "")
	})
	t.Run("the same extension on the sandbox's parent", func(t *testing.T) {
		wantCode(t, insert(ctx, db.super, "codes", with(channel(b, ext), row{"environment": "sandbox", "parent": "999"})), "")
	})
	t.Run("released, then taken again", func(t *testing.T) {
		c := channel(a, ext+50)
		mustInsert(t, db.super, "codes", c)
		_, err := db.super.Exec(ctx, `UPDATE codes SET status = 'released', released_at = now() WHERE id = $1`, id(c))
		wantCode(t, err, "")
		wantCode(t, insert(ctx, db.super, "codes", channel(b, ext+50)), "")
	})
	t.Run("a dedicated code twice on one network", func(t *testing.T) {
		d := dedicated(a)
		mustInsert(t, db.super, "codes", d)
		wantCode(t, insert(ctx, db.super, "codes", with(dedicated(b), row{"code": d["code"]})), uniqueViolation)
		wantCode(t, insert(ctx, db.super, "codes", with(dedicated(b), row{"code": d["code"], "network": "AIRTEL_KE"})), "")
	})
	t.Run("one application item, two codes", func(t *testing.T) {
		d := dedicated(a)
		mustInsert(t, db.super, "codes", d)
		wantCode(t, insert(ctx, db.super, "codes", with(dedicated(a), row{"source_ref": d["source_ref"]})), uniqueViolation)
	})
}
