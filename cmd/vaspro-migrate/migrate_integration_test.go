//go:build integration

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

// TestMigrate_AllSchemasAndTheirLoginRoles (task 8.7): every service's
// migrations in one database, each with its own goose table, and twice
// changes nothing; ClickHouse's too. Each service then has its own login
// role that can work in its schema and no other, and owns nothing.
func TestMigrate_AllSchemasAndTheirLoginRoles(t *testing.T) {
	ctx := context.Background()
	pg := testkit.StartPostgres(t)
	cfg := Config{
		DatabaseURL: pg.DSN(), ClickHouseURL: testkit.StartClickHouse(t), Dir: "../../migrations",
		Passwords: map[string]string{},
	}
	for _, s := range services {
		cfg.Passwords[s.schema] = "pw-" + s.schema
	}
	for range 2 {
		if err := Run(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range services {
		conn, err := pgx.Connect(ctx, pg.RoleDSN("vaspro_"+s.schema, "pw-"+s.schema)+"&search_path="+s.schema+",public")
		if err != nil {
			t.Fatalf("%s can't sign in: %v", s.schema, err)
		}
		var owned int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tableowner = current_user`).Scan(&owned); err != nil || owned != 0 {
			t.Fatalf("%s owns %d tables (%v)", s.schema, owned, err)
		}
		if _, err := conn.Exec(ctx, `SELECT count(*) FROM `+s.schema+`.outbox_events`); err != nil {
			t.Fatalf("%s can't read its own outbox: %v", s.schema, err)
		}
		other := "ledger"
		if s.schema == "ledger" {
			other = "identity"
		}
		if _, err := conn.Exec(ctx, `SELECT count(*) FROM `+other+`.outbox_events`); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("%s reads %s's schema: %v", s.schema, other, err)
		}
		_ = conn.Close(ctx)
	}
	t.Run("narrow roles only without inheritance", func(t *testing.T) {
		// A narrow role's policies read across accounts; inherited, they
		// would apply to every query, not just inside WithRoleTx.
		for _, s := range services {
			var inherited []string
			rows, err := pg.Pool.Query(ctx, `SELECT r.rolname FROM pg_auth_members m
				JOIN pg_roles r ON r.oid = m.roleid JOIN pg_roles g ON g.oid = m.member
				WHERE g.rolname = $1 AND m.inherit_option ORDER BY 1`, "vaspro_"+s.schema)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var r string
				_ = rows.Scan(&r)
				inherited = append(inherited, r)
			}
			rows.Close()
			want := ""
			if s.grant != "" {
				want = s.grant
			}
			if strings.Join(inherited, ",") != want {
				t.Errorf("vaspro_%s inherits %v, want only %q", s.schema, inherited, want)
			}
		}
	})
	t.Run("a missing password stops it", func(t *testing.T) {
		bad := cfg
		bad.Passwords = map[string]string{"identity": "x"}
		if err := Run(ctx, bad); err == nil || !strings.Contains(err.Error(), "accounts") {
			t.Fatalf("%v", err)
		}
	})
}
