// Command vaspro-migrate migrates every service's schema and sets up its
// login role (task 8.7, ADR 0016): the staging migrations Job and the
// compose staging profile run it before the services.
//
// It runs as the database's owner (MIGRATE_DATABASE_URL). Each schema's
// migrations keep their own goose table in public, so they share one
// database. Then each service gets a login role, vaspro_<schema>, with
// the password MIGRATE_<SCHEMA>_PASSWORD gives it, granted what the
// service needs and owning nothing: its service role where the schema has
// one, or its tables and narrow roles (identity and accounts, built before
// that pattern). ClickHouse's migrations run when MIGRATE_CLICKHOUSE_URL
// is set.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib" // the postgres driver
	"github.com/pressly/goose/v3"

	_ "github.com/ClickHouse/clickhouse-go/v2" // the clickhouse driver
)

// service is a schema and what its login role is granted.
type service struct {
	schema string
	// grant is the role with the service's privileges; empty for a schema
	// whose tables are granted directly.
	grant string
	// narrow are roles reached only through WithRoleTx, granted without
	// inheritance.
	narrow []string
}

// services are the schemas a login role is made for, in migration order.
var services = []service{
	{schema: "identity", narrow: []string{"identity_token_exchange", "identity_sso_domain_lookup"}},
	{schema: "accounts", narrow: []string{"accounts_membership_lookup", "accounts_kyc_webhook", "accounts_registration_lookup", "accounts_staff_review"}},
	{schema: "ledger", grant: "ledger_service"},
	{schema: "payments", grant: "payments_service"},
	{schema: "webhooks", grant: "webhooks_service"},
	{schema: "contacts", grant: "contacts_service"},
	{schema: "messaging", grant: "messaging_service"},
	{schema: "billing", grant: "billing_service"},
	{schema: "applications", grant: "applications_service"},
}

// Config is what Run needs.
type Config struct {
	DatabaseURL   string            // the owner's
	ClickHouseURL string            // empty skips ClickHouse
	Dir           string            // migrations/<schema>/
	Passwords     map[string]string // each schema's login role's
}

func main() {
	cfg := Config{
		DatabaseURL: os.Getenv("MIGRATE_DATABASE_URL"), ClickHouseURL: os.Getenv("MIGRATE_CLICKHOUSE_URL"),
		Dir: envOr("MIGRATE_DIR", "migrations"), Passwords: map[string]string{},
	}
	for _, s := range services {
		cfg.Passwords[s.schema] = os.Getenv("MIGRATE_" + strings.ToUpper(s.schema) + "_PASSWORD")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := Run(ctx, cfg); err != nil {
		slog.Error("vaspro-migrate failed", "error", err)
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Run migrates every schema, then makes each service's login role. Safe
// to run again: applied migrations are skipped and roles are updated.
func Run(ctx context.Context, cfg Config) error {
	if cfg.DatabaseURL == "" {
		return errors.New("MIGRATE_DATABASE_URL is required")
	}
	var missing []string
	for _, s := range services {
		if cfg.Passwords[s.schema] == "" {
			missing = append(missing, "MIGRATE_"+strings.ToUpper(s.schema)+"_PASSWORD")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("login roles need passwords: %s (for %s)", strings.Join(missing, ", "), schemasOf(missing))
	}
	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	for _, s := range services {
		if err := up(ctx, goose.DialectPostgres, db, filepath.Join(cfg.Dir, s.schema), "goose_"+s.schema); err != nil {
			return fmt.Errorf("migrating %s: %w", s.schema, err)
		}
		slog.Info("vaspro-migrate: migrated", "schema", s.schema)
	}
	for _, s := range services {
		if err := loginRole(ctx, db, s, cfg.Passwords[s.schema]); err != nil {
			return fmt.Errorf("the %s login role: %w", s.schema, err)
		}
	}
	if cfg.ClickHouseURL == "" {
		slog.Info("vaspro-migrate: no MIGRATE_CLICKHOUSE_URL, skipping ClickHouse")
		return nil
	}
	ch, err := sql.Open("clickhouse", cfg.ClickHouseURL)
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }()
	if err := up(ctx, goose.DialectClickHouse, ch, filepath.Join(cfg.Dir, "clickhouse"), "goose_db_version"); err != nil {
		return fmt.Errorf("migrating clickhouse: %w", err)
	}
	slog.Info("vaspro-migrate: migrated", "schema", "clickhouse")
	return nil
}

func schemasOf(vars []string) string {
	out := make([]string, len(vars))
	for i, v := range vars {
		out[i] = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(v, "MIGRATE_"), "_PASSWORD"))
	}
	return strings.Join(out, ", ")
}

func up(ctx context.Context, dialect goose.Dialect, db *sql.DB, dir, table string) error {
	p, err := goose.NewProvider(dialect, db, os.DirFS(dir), goose.WithTableName(table))
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}

// loginRole creates or updates vaspro_<schema> with its password and
// grants. The statements are built by the database itself (format with
// %I and %L), so no name or password is ever spliced into SQL here.
func loginRole(ctx context.Context, db *sql.DB, s service, password string) error {
	role := "vaspro_" + s.schema
	steps := []struct {
		format string
		args   []any
	}{
		{`SELECT CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)
			THEN format('ALTER ROLE %I LOGIN PASSWORD %L', $1::text, $2::text)
			ELSE format('CREATE ROLE %I LOGIN PASSWORD %L', $1::text, $2::text) END`, []any{role, password}},
		{`SELECT format('GRANT CONNECT ON DATABASE %I TO %I', current_database(), $1::text)`, []any{role}},
		{`SELECT format('GRANT USAGE ON SCHEMA public TO %I', $1::text)`, []any{role}},
	}
	if s.grant != "" {
		steps = append(steps, struct {
			format string
			args   []any
		}{`SELECT format('GRANT %I TO %I', $1::text, $2::text)`, []any{s.grant, role}})
	} else {
		for _, f := range []string{
			`SELECT format('GRANT USAGE ON SCHEMA %I TO %I', $1::text, $2::text)`,
			`SELECT format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO %I', $1::text, $2::text)`,
			`SELECT format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO %I', $1::text, $2::text)`,
		} {
			steps = append(steps, struct {
				format string
				args   []any
			}{f, []any{s.schema, role}})
		}
	}
	for _, n := range s.narrow {
		steps = append(steps, struct {
			format string
			args   []any
		}{`SELECT format('GRANT %I TO %I WITH INHERIT FALSE', $1::text, $2::text)`, []any{n, role}})
	}
	for _, st := range steps {
		var stmt string
		if err := db.QueryRowContext(ctx, st.format, st.args...).Scan(&stmt); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
