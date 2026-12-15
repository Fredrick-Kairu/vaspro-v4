//go:build integration

package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var errRollback = errors.New("rollback")

// constraintCase inserts its rows as the owner (bypassing RLS but not
// CHECKs, keys or triggers) in a transaction that's always rolled back.
type constraintCase struct {
	name string
	// parents are inserted first; each must succeed.
	parents []tableRow
	row     tableRow
	code    string // "" means accepted
}

func runConstraintCases(t *testing.T, db ussdDB, cases []constraintCase) {
	t.Helper()
	ctx := context.Background()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got error
			err := pgx.BeginFunc(ctx, db.super, func(tx pgx.Tx) error {
				for _, p := range c.parents {
					if err := insert(ctx, tx, p.table, p.row); err != nil {
						t.Fatalf("parent %s: %v", p.table, err)
					}
				}
				got = insert(ctx, tx, c.row.table, c.row.row)
				return errRollback
			})
			if !errors.Is(err, errRollback) {
				t.Fatalf("transaction: %v", err)
			}
			wantCode(t, got, c.code)
		})
	}
}

func TestConstraints_Apps(t *testing.T) {
	db := newUSSDDB(t)
	tn := uuid.New()
	m := menuApp(tn)
	x := externalApp(tn)
	cb := with(x, row{"mode": "callback", "signing_secret_sealed": []byte("sealed")})
	a := func(r row) tableRow { return tableRow{"apps", r} }
	runConstraintCases(t, db, []constraintCase{
		{name: "a menu app", row: a(m)},
		{name: "an external app with a failover", row: a(with(x, row{"failover_url": "https://backup.example.com/ussd"}))},
		{name: "a callback app with its secret", row: a(cb)},
		{name: "a sandbox app", row: a(with(m, row{"environment": "sandbox"}))},
		{name: "an unknown environment", row: a(with(m, row{"environment": "staging"})), code: checkViolation},
		{name: "no name", row: a(with(m, row{"name": ""})), code: checkViolation},
		{name: "an unknown mode", row: a(with(m, row{"mode": "ivr"})), code: "22P02"},
		{name: "a menu app with a URL", row: a(with(m, row{"url": "https://client.example.com"})), code: checkViolation},
		{name: "an external app with no URL", row: a(with(x, row{"url": drop})), code: checkViolation},
		{name: "a failover with no URL", row: a(with(m, row{"failover_url": "https://backup.example.com"})), code: checkViolation},
		{name: "a callback app with no secret", row: a(with(cb, row{"signing_secret_sealed": drop})), code: checkViolation},
		{name: "a menu app with no secret (its api_calls are signed)", row: a(with(m, row{"signing_secret_sealed": drop})), code: checkViolation},
		{name: "an external app with a secret", row: a(with(x, row{"signing_secret_sealed": []byte("sealed")})), code: checkViolation},
		{name: "no default message", row: a(with(m, row{"default_message": drop})), code: notNull},
		{name: "an empty default message", row: a(with(m, row{"default_message": ""})), code: checkViolation},
		{name: "an empty unavailable message", row: a(with(m, row{"unavailable_message": ""})), code: checkViolation},
		{name: "a long default message", row: a(with(m, row{"default_message": strings.Repeat("x", 201)})), code: checkViolation},
	})
}

func TestConstraints_Versions(t *testing.T) {
	db := newUSSDDB(t)
	tn := uuid.New()
	app := menuApp(tn)
	parent := []tableRow{{"apps", app}}
	v := version(id(app), tn, 1)
	mv := func(r row) tableRow { return tableRow{"menu_versions", r} }
	runConstraintCases(t, db, []constraintCase{
		{name: "a draft", parents: parent, row: mv(v)},
		{name: "a published version", parents: parent, row: mv(with(v, row{"status": "published", "published_at": now}))},
		{name: "number 0", parents: parent, row: mv(with(v, row{"number": 0})), code: checkViolation},
		{name: "an unknown status", parents: parent, row: mv(with(v, row{"status": "retired"})), code: checkViolation},
		{name: "published with no time", parents: parent, row: mv(with(v, row{"status": "published"})), code: checkViolation},
		{name: "a draft with a time", parents: parent, row: mv(with(v, row{"published_at": now})), code: checkViolation},
		{name: "nodes not an object", parents: parent, row: mv(with(v, row{"nodes": `[]`})), code: checkViolation},
		{name: "no such app", row: mv(v), code: fkViolation},
		{name: "a number twice", parents: append(parent, mv(with(v, row{"id": uuid.New(), "status": "published", "published_at": now}))), row: mv(v), code: uniqueViolation},
	})
}

func TestConstraints_Codes(t *testing.T) {
	db := newUSSDDB(t)
	tn := uuid.New()
	ch := channel(tn, nextExtension())
	rg := with(channel(tn, nextExtension()+500), row{"kind": "ussd_extension_range"})
	rg["extension_to"] = rg["extension_from"].(int) + 9
	d := dedicated(tn)
	c := func(r row) tableRow { return tableRow{"codes", r} }
	liveApp := menuApp(tn)
	sandboxApp := with(menuApp(tn), row{"id": uuid.New(), "environment": "sandbox"})
	runConstraintCases(t, db, []constraintCase{
		{name: "a channel", row: c(ch)},
		{name: "a range", row: c(rg)},
		{name: "a dedicated code", row: c(d)},
		{name: "a reserved channel from v3", row: c(with(ch, row{"status": "reserved", "source": "v3", "source_ref": "v3:384*12"}))},
		{name: "a dedicated code from v3", row: c(with(d, row{"source": "v3", "source_ref": "v3:7"}))},
		{name: "a released channel", row: c(with(ch, row{"status": "released", "released_at": now, "reason": "Released by the client"}))},
		{name: "released with no time", row: c(with(ch, row{"status": "released"})), code: checkViolation},
		{name: "a time but not released", row: c(with(ch, row{"released_at": now})), code: checkViolation},
		{name: "an unknown status", row: c(with(ch, row{"status": "pending"})), code: "22P02"},
		{name: "a channel with a code", row: c(with(ch, row{"code": "*309*1#"})), code: checkViolation},
		{name: "a channel with a network", row: c(with(ch, row{"network": "SAFARICOM"})), code: checkViolation},
		{name: "a channel with no parent", row: c(with(ch, row{"parent": drop, "extension_from": drop, "extension_to": drop})), code: checkViolation},
		{name: "a channel spanning two", row: c(with(ch, row{"extension_to": ch["extension_from"].(int) + 1})), code: checkViolation},
		{name: "a range of one", row: c(with(rg, row{"extension_to": rg["extension_from"]})), code: checkViolation},
		{name: "a range backwards", row: c(with(rg, row{"extension_to": rg["extension_from"].(int) - 1})), code: checkViolation},
		{name: "a parent with a star", row: c(with(ch, row{"parent": "*309"})), code: checkViolation},
		{name: "extension 0", row: c(with(ch, row{"extension_from": 0, "extension_to": 0})), code: checkViolation},
		{name: "a parent with no extensions", row: c(with(ch, row{"extension_from": drop, "extension_to": drop})), code: checkViolation},
		{name: "a dedicated code with no network", row: c(with(d, row{"network": drop})), code: checkViolation},
		{name: "a dedicated code with a parent", row: c(with(d, row{"parent": "309", "extension_from": 1, "extension_to": 1})), code: checkViolation},
		{name: "a code not as dialled", row: c(with(d, row{"code": "483"})), code: checkViolation},
		{name: "a lower-case network", row: c(with(d, row{"network": "safaricom"})), code: checkViolation},
		{name: "a self-service dedicated code", row: c(with(d, row{"source": "self_service", "source_ref": drop})), code: checkViolation},
		{name: "a channel from an application", row: c(with(ch, row{"source": "application_item", "source_ref": uuid.NewString()})), code: checkViolation},
		{name: "self-service with a reference", row: c(with(ch, row{"source_ref": "x"})), code: checkViolation},
		{name: "an application's code with no reference", row: c(with(d, row{"source_ref": drop})), code: checkViolation},
		{name: "an unknown source", row: c(with(ch, row{"source": "staff"})), code: checkViolation},
		{name: "no such app", row: c(with(ch, row{"app_id": uuid.New()})), code: fkViolation},
		// An app of the code's own environment only (task 11.6): never
		// another environment's URLs, held by the schema too.
		{name: "a live channel's live app", parents: []tableRow{{"apps", liveApp}}, row: c(with(ch, row{"app_id": liveApp["id"]}))},
		{name: "a live channel's sandbox app", parents: []tableRow{{"apps", sandboxApp}}, row: c(with(ch, row{"app_id": sandboxApp["id"]})), code: fkViolation},
		{name: "a sandbox channel's live app", parents: []tableRow{{"apps", liveApp}},
			row: c(with(ch, row{"environment": "sandbox", "parent": "999", "app_id": liveApp["id"]})), code: fkViolation},
	})
}

func TestConstraints_SessionsAndNotices(t *testing.T) {
	db := newUSSDDB(t)
	tn := uuid.New()
	ds := dailySessions(tn)
	lb := lowBalance(tn)
	runConstraintCases(t, db, []constraintCase{
		{name: "a day's sessions", row: tableRow{"daily_sessions", ds}},
		{name: "negative sessions", row: tableRow{"daily_sessions", with(ds, row{"sessions": -1})}, code: checkViolation},
		{name: "negative tokens", row: tableRow{"daily_sessions", with(ds, row{"tokens": "-0.5"})}, code: checkViolation},
		{name: "a lower-case network", row: tableRow{"daily_sessions", with(ds, row{"network": "safaricom"})}, code: checkViolation},
		{name: "the same day twice", parents: []tableRow{{"daily_sessions", ds}}, row: tableRow{"daily_sessions", ds}, code: uniqueViolation},
		{name: "a level", row: tableRow{"low_balance_levels", lb}},
		{name: "a level cleared", row: tableRow{"low_balance_levels", with(lb, row{"level_tokens": "0"})}},
		{name: "a negative level", row: tableRow{"low_balance_levels", with(lb, row{"level_tokens": "-1"})}, code: checkViolation},
		{name: "a level twice a day", parents: []tableRow{{"low_balance_levels", lb}}, row: tableRow{"low_balance_levels", lb}, code: uniqueViolation},
	})
}

// TestGrants: ussd_service changes only what the service changes, by
// column; nothing but an idempotency key is ever deleted.
func TestGrants(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
	tn := uuid.New()
	tr := newTree(tn)
	seedTree(t, db, tr)
	draft := version(id(tr.app), tn, 2)
	mustInsert(t, db.super, "menu_versions", draft)

	allowed := map[string]string{
		"an app's name and messages": `UPDATE apps SET name = 'Balances', default_message = 'Try later', unavailable_message = 'Closed', updated_at = now()`,
		"an app's mode and URLs":     `UPDATE apps SET mode = 'external', url = 'https://client.example.com/ussd', failover_url = 'https://backup.example.com/ussd', current_version_id = NULL, signing_secret_sealed = NULL`,
		"a draft's nodes":            `UPDATE menu_versions SET nodes = '{"start": "x"}' WHERE status = 'draft'`,
		"a draft published":          `UPDATE menu_versions SET status = 'published', published_at = now() WHERE status = 'draft'`,
		"a code's app":               `UPDATE codes SET app_id = NULL`,
		"a code suspended":           `UPDATE codes SET status = 'suspended', reason = 'Unpaid invoice'`,
		"a code released":            `UPDATE codes SET status = 'released', released_at = now()`,
		"a day's sessions counted":   `UPDATE daily_sessions SET sessions = sessions + 1, tokens = tokens + 1`,
		"an idempotency key gone":    `DELETE FROM idempotency_keys`,
	}
	refused := map[string]string{
		"an app's tenant":      `UPDATE apps SET tenant_id = gen_random_uuid()`,
		"an app's environment": `UPDATE apps SET environment = 'sandbox'`,
		"an app deleted":       `DELETE FROM apps`,
		"a version's app":      `UPDATE menu_versions SET app_id = gen_random_uuid()`,
		"a version's number":   `UPDATE menu_versions SET number = number + 10`,
		"a version deleted":    `DELETE FROM menu_versions`,
		"a code's kind":        `UPDATE codes SET kind = 'ussd_extension_range'`,
		"a code's extensions":  `UPDATE codes SET extension_from = extension_from + 1, extension_to = extension_to + 1`,
		"a code's parent":      `UPDATE codes SET parent = '310'`,
		"a code's tenant":      `UPDATE codes SET tenant_id = gen_random_uuid()`,
		"a code's source":      `UPDATE codes SET source = 'v3', source_ref = 'x'`,
		"a code deleted":       `DELETE FROM codes`,
		"a day's network":      `UPDATE daily_sessions SET network = 'AIRTEL_KE'`,
		"a day deleted":        `DELETE FROM daily_sessions`,
		"a level rewritten":    `UPDATE low_balance_levels SET level_tokens = level_tokens + 1`,
		"a level deleted":      `DELETE FROM low_balance_levels`,
	}
	// Each statement runs in its own transaction, rolled back, so no
	// case sees another's change.
	run := func(stmt string) error {
		var got error
		err := asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			_, got = tx.Exec(ctx, stmt)
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			return err
		}
		return got
	}
	for name, stmt := range allowed {
		t.Run("may change "+name, func(t *testing.T) { wantCode(t, run(stmt), "") })
	}
	for name, stmt := range refused {
		t.Run("may not change "+name, func(t *testing.T) { wantCode(t, run(stmt), rlsViolation) })
	}
}
