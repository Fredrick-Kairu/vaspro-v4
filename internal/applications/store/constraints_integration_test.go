//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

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

func runConstraintCases(t *testing.T, db appsDB, cases []constraintCase) {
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

func TestConstraints_Applications(t *testing.T) {
	db := newAppsDB(t)
	tn := uuid.New()
	s := func(r row) tableRow { return tableRow{"applications", with(senderIDApplication(tn), r)} }
	c := func(r row) tableRow { return tableRow{"applications", with(codeApplication(tn), r)} }
	runConstraintCases(t, db, []constraintCase{
		{name: "a sender ID", row: s(row{})},
		{name: "a shortcode", row: c(row{})},
		{name: "a USSD code with no preference", row: c(row{"kind": "ussd_code", "preference": drop})},
		{name: "a sandbox application", row: s(row{"environment": "sandbox"})},
		{name: "an unknown environment", row: s(row{"environment": "staging"}), code: checkViolation},
		{name: "an unknown kind", row: s(row{"kind": "keyword"}), code: "22P02"},
		{name: "a sender ID with no name", row: s(row{"name": drop}), code: checkViolation},
		{name: "a name of 12", row: s(row{"name": "ABCDEFGHIJKL"}), code: checkViolation},
		{name: "a name of 11", row: s(row{"name": "ABCDEFGHIJK"})},
		{name: "an empty name", row: s(row{"name": ""}), code: checkViolation},
		{name: "a code with a name", row: c(row{"name": "ACME"}), code: checkViolation},
		{name: "a sender ID with a preference", row: s(row{"preference": "x"}), code: checkViolation},
		{name: "a preference over 200", row: c(row{"preference": longText(201)}), code: checkViolation},
		{name: "no purpose", row: s(row{"purpose": ""}), code: checkViolation},
		{name: "a purpose over 1000", row: s(row{"purpose": longText(1001)}), code: checkViolation},
		{name: "no creator", row: s(row{"created_by": drop}), code: notNull},
	})
}

func TestConstraints_Items(t *testing.T) {
	db := newAppsDB(t)
	tn := uuid.New()
	app := senderIDApplication(tn)
	parents := []tableRow{{"applications", app}}
	i := func(r row) tableRow { return tableRow{"application_items", with(item(id(app), tn), r)} }
	runConstraintCases(t, db, []constraintCase{
		{name: "an item", parents: parents, row: i(row{})},
		{name: "a lower-case network", parents: parents, row: i(row{"network": "safaricom"}), code: checkViolation},
		{name: "a network with a dash", parents: parents, row: i(row{"network": "AIRTEL-KE"}), code: checkViolation},
		{name: "one network twice", parents: append(parents, i(row{})), row: i(row{}), code: uniqueViolation},
		{name: "another network", parents: append(parents, i(row{})), row: i(row{"network": "AIRTEL_KE"})},
		{name: "an unknown application", row: i(row{}), code: fkViolation},
		{name: "a payment due with no invoice", parents: parents, row: i(row{"payment_due_at": now}), code: checkViolation},
		{name: "an invoice with no due date yet", parents: parents, row: i(row{"invoice_id": uuid.New()})},
		{name: "activated while draft", parents: parents, row: i(row{"activated_at": now}), code: checkViolation},
		{name: "a reason over 500", parents: parents, row: i(row{"reason": longText(501)}), code: checkViolation},
		{name: "an empty label", parents: parents, row: i(row{"label": ""}), code: checkViolation},
	})
	// The CHECKs tying a state to its columns, on an item moved there by
	// the owner with its history (the guards' rule).
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		state string
		set   string
		code  string
	}{
		{"applying with no option", "applying", "", checkViolation},
		{"active with no activation", "active", "chosen_option_id = $2, label = 'ACME'", checkViolation},
		{"active with its option and activation", "active", "chosen_option_id = $2, label = 'ACME', activated_at = now()", ""},
		{"suspended keeps its activation", "suspended", "chosen_option_id = $2, label = 'ACME', activated_at = now()", ""},
		{"lapsed with an activation", "lapsed", "chosen_option_id = $2, label = 'ACME', activated_at = now()", checkViolation},
		{"applying with its option and no label", "applying", "chosen_option_id = $2", checkViolation},
		{"rejected with nothing", "rejected", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := pgx.BeginFunc(ctx, db.super, func(tx pgx.Tx) error {
				a := senderIDApplication(tn)
				it := item(id(a), tn)
				op := option(id(it), tn)
				for _, r := range []tableRow{{"applications", a}, {"application_items", it}, {"mno_options", op}} {
					if err := insert(ctx, tx, r.table, r.row); err != nil {
						t.Fatalf("parent %s: %v", r.table, err)
					}
				}
				if err := insert(ctx, tx, "state_changes", with(stateChange(id(it), tn), row{"to_state": c.state, "event": "test"})); err != nil {
					t.Fatalf("history: %v", err)
				}
				set := "state = '" + c.state + "'"
				if c.set != "" {
					set += ", " + c.set
				}
				args := []any{id(it)}
				if c.set != "" {
					args = append(args, id(op))
				}
				if _, err := tx.Exec(ctx, "UPDATE application_items SET "+set+" WHERE id = $1", args...); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE")
				return err
			})
			wantCode(t, err, c.code)
		})
	}
}

func TestConstraints_OptionsTicketsAndTimers(t *testing.T) {
	db := newAppsDB(t)
	tn := uuid.New()
	tr := newTree(tn)
	parents := []tableRow{{"applications", tr.app}, {"application_items", tr.item}}
	o := func(r row) tableRow { return tableRow{"mno_options", with(option(id(tr.item), tn), r)} }
	chosen := o(row{"status": "chosen"})
	tk := func(r row) tableRow { return tableRow{"ops_tickets", with(ticket(id(tr.app), tn), r)} }
	tkt := tk(row{})
	n := func(r row) tableRow { return tableRow{"ticket_notes", with(note(id(tkt.row), tn), r)} }
	tm := func(r row) tableRow { return tableRow{"sla_timers", with(timer(id(tr.item), tn), r)} }
	running := tm(row{})
	runConstraintCases(t, db, []constraintCase{
		{name: "an option", parents: parents, row: o(row{})},
		{name: "round 0", parents: parents, row: o(row{"round": 0}), code: checkViolation},
		{name: "an empty code", parents: parents, row: o(row{"code": ""}), code: checkViolation},
		{name: "a negative setup fee", parents: parents, row: o(row{"setup_fee_minor": -1}), code: checkViolation},
		{name: "a negative recurring fee", parents: parents, row: o(row{"recurring_fee_minor": -1}), code: checkViolation},
		{name: "a free option", parents: parents, row: o(row{"setup_fee_minor": 0, "recurring_fee_minor": 0})},
		{name: "a weekly fee", parents: parents, row: o(row{"interval": "week"}), code: checkViolation},
		{name: "a yearly fee", parents: parents, row: o(row{"interval": "year"})},
		{name: "an unknown status", parents: parents, row: o(row{"status": "held"}), code: checkViolation},
		{name: "one code twice in a round", parents: append(parents, o(row{})), row: o(row{}), code: uniqueViolation},
		{name: "one code in the next round", parents: append(parents, o(row{})), row: o(row{"round": 2})},
		{name: "two chosen", parents: append(parents, chosen), row: o(row{"code": "OTHER", "status": "chosen"}), code: uniqueViolation},
		{name: "one chosen, one superseded", parents: append(parents, chosen), row: o(row{"code": "OTHER", "status": "superseded"})},

		{name: "a ticket", parents: parents, row: tkt},
		{name: "two tickets for one application", parents: append(parents, tkt), row: tk(row{}), code: uniqueViolation},
		{name: "closed before it opened", parents: parents, row: tk(row{"closed_at": now.Add(-time.Minute)}), code: checkViolation},
		{name: "ticket number 0", parents: parents, row: tk(row{"number": 0}), code: checkViolation},

		{name: "a note", parents: append(parents, tkt), row: n(row{})},
		{name: "a note about an item", parents: append(parents, tkt), row: n(row{"item_id": id(tr.item)})},
		{name: "an empty note", parents: append(parents, tkt), row: n(row{"body": ""}), code: checkViolation},
		{name: "a note over 4000", parents: append(parents, tkt), row: n(row{"body": longText(4001)}), code: checkViolation},

		{name: "a timer", parents: parents, row: running},
		{name: "an unknown phase", parents: parents, row: tm(row{"phase": "paying"}), code: checkViolation},
		{name: "a warning at the breach", parents: parents, row: tm(row{"warn_at": now.Add(72 * time.Hour)}), code: checkViolation},
		{name: "a warning at the start", parents: parents, row: tm(row{"warn_at": now}), code: checkViolation},
		{name: "warned early", parents: parents, row: tm(row{"warned_at": now}), code: checkViolation},
		{name: "warned on time", parents: parents, row: tm(row{"warned_at": now.Add(48 * time.Hour)})},
		{name: "breached unwarned", parents: parents, row: tm(row{"breached_at": now.Add(72 * time.Hour)}), code: checkViolation},
		{name: "breached early", parents: parents, row: tm(row{"warned_at": now.Add(48 * time.Hour), "breached_at": now.Add(48 * time.Hour)}), code: checkViolation},
		{name: "warned and breached", parents: parents, row: tm(row{"warned_at": now.Add(48 * time.Hour), "breached_at": now.Add(73 * time.Hour)})},
		{name: "stopped before it started", parents: parents, row: tm(row{"stopped_at": now.Add(-time.Second)}), code: checkViolation},
		{name: "two running in one phase", parents: append(parents, running), row: tm(row{}), code: uniqueViolation},
		{name: "one running in each phase", parents: append(parents, running), row: tm(row{"phase": "applying"})},
		{name: "a stopped one and a running one", parents: append(parents, tm(row{"stopped_at": now})), row: tm(row{})},
	})
}

func TestConstraints_HistoryAndNotifications(t *testing.T) {
	db := newAppsDB(t)
	tn := uuid.New()
	tr := newTree(tn)
	parents := []tableRow{{"applications", tr.app}, {"application_items", tr.item}}
	sc := func(r row) tableRow { return tableRow{"state_changes", with(stateChange(id(tr.item), tn), r)} }
	change := sc(row{})
	nt := func(r row) tableRow { return tableRow{"notifications", with(notification(id(change.row), tn), r)} }
	ticketRow := tableRow{"ops_tickets", ticket(id(tr.app), tn)}
	chk := func(r row) tableRow { return tableRow{"ticket_checks", with(check(id(ticketRow.row), tn), r)} }
	batchRow, other := tableRow{"operator_batches", batch()}, batch()
	runConstraintCases(t, db, []constraintCase{
		{name: "a state change", parents: parents, row: change},
		{name: "a change to the same state", parents: parents, row: sc(row{"to_state": "draft"}), code: checkViolation},
		{name: "an unknown state", parents: parents, row: sc(row{"to_state": "pending"}), code: "22P02"},
		{name: "an unknown actor", parents: parents, row: sc(row{"actor": "mno"}), code: checkViolation},
		{name: "the system named", parents: parents, row: sc(row{"actor": "system"}), code: checkViolation},
		{name: "the system unnamed", parents: parents, row: sc(row{"actor": "system", "actor_id": drop})},
		{name: "a client unnamed", parents: parents, row: sc(row{"actor_id": drop}), code: checkViolation},
		{name: "an event in capitals", parents: parents, row: sc(row{"event": "Submit"}), code: checkViolation},
		{name: "a reason over 500", parents: parents, row: sc(row{"reason": longText(501)}), code: checkViolation},

		{name: "a notification", parents: append(parents, change), row: nt(row{})},
		{name: "two for one change", parents: append(parents, change, nt(row{})), row: nt(row{}), code: uniqueViolation},
		{name: "for an unknown change", parents: parents, row: nt(row{}), code: fkViolation},
		{name: "an email to send", parents: append(parents, change), row: nt(row{"email_status": "pending", "email_next_at": now})},
		{name: "an email to send with no time", parents: append(parents, change), row: nt(row{"email_status": "pending"}), code: checkViolation},
		{name: "a time with no email to send", parents: append(parents, change), row: nt(row{"email_next_at": now}), code: checkViolation},
		{name: "an email sent", parents: append(parents, change), row: nt(row{"email_status": "sent", "email_attempts": 1, "emailed_at": now})},
		{name: "an email sent with no time", parents: append(parents, change), row: nt(row{"email_status": "sent", "email_attempts": 1}), code: checkViolation},
		{name: "a time with no email sent", parents: append(parents, change), row: nt(row{"email_status": "failed", "email_attempts": 3, "emailed_at": now}), code: checkViolation},
		{name: "an email skipped", parents: append(parents, change), row: nt(row{"email_status": "skipped", "email_attempts": 1})},
		{name: "an email failed", parents: append(parents, change), row: nt(row{"email_status": "failed", "email_attempts": 9})},
		{name: "no email but attempts", parents: append(parents, change), row: nt(row{"email_attempts": 1}), code: checkViolation},
		{name: "attempts below 0", parents: append(parents, change), row: nt(row{"email_status": "failed", "email_attempts": -1}), code: checkViolation},
		{name: "an unknown email status", parents: append(parents, change), row: nt(row{"email_status": "bounced"}), code: checkViolation},
		{name: "a checklist line", parents: append(parents, ticketRow), row: chk(row{})},
		{name: "not verified, with why", parents: append(parents, ticketRow), row: chk(row{"verified": false, "note": "The certificate is a photocopy."})},
		{name: "not verified, with no why", parents: append(parents, ticketRow), row: chk(row{"verified": false}), code: checkViolation},
		{name: "a document type in capitals", parents: append(parents, ticketRow), row: chk(row{"document_type": "Cert"}), code: checkViolation},
		{name: "a note over 500", parents: append(parents, ticketRow), row: chk(row{"note": longText(501)}), code: checkViolation},
		{name: "one type twice", parents: append(parents, ticketRow, chk(row{})), row: chk(row{}), code: uniqueViolation},
		{name: "a batch", row: tableRow{"operator_batches", batch()}},
		{name: "a batch for a lower-case network", row: tableRow{"operator_batches", with(batch(), row{"network": "safaricom"})}, code: checkViolation},
		{name: "an item in a batch", parents: append(parents, batchRow), row: tableRow{"operator_batch_items", batchItem(id(batchRow.row), id(tr.item), tn)}},
		{name: "an item in two batches", parents: append(parents, batchRow, tableRow{"operator_batches", other},
			tableRow{"operator_batch_items", batchItem(id(other), id(tr.item), tn)}), row: tableRow{"operator_batch_items", batchItem(id(batchRow.row), id(tr.item), tn)}, code: uniqueViolation},
		{name: "an item in an unknown batch", parents: parents, row: tableRow{"operator_batch_items", batchItem(uuid.New(), id(tr.item), tn)}, code: fkViolation},
	})
}

func longText(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}

// TestGrants: applications_service changes only what applications moves.
// An application's kind, tenant and environment, an item's network, an
// option's price, history and notes never change, and nothing but an
// idempotency key is ever deleted.
func TestGrants(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	tn := uuid.New()
	tr := newTree(tn)
	seedTree(t, db, tr)

	allowed := map[string]string{
		"a draft's purpose":       `UPDATE applications SET purpose = 'Two-factor codes', updated_at = now()`,
		"a draft's documents":     `UPDATE applications SET document_ids = ARRAY[gen_random_uuid()]`,
		"a submission's time":     `UPDATE applications SET submitted_at = now()`,
		"an item's MNO reference": `UPDATE application_items SET mno_reference = 'SAF-123'`,
		"an item's invoice":       `UPDATE application_items SET invoice_id = gen_random_uuid(), payment_due_at = now()`,
		"an item's expiry":        `UPDATE application_items SET operator_expires_on = current_date + 365, renewal_notified_at = now()`,
		"an option's status":      `UPDATE mno_options SET status = 'superseded'`,
		"a ticket assigned":       `UPDATE ops_tickets SET assignee_id = gen_random_uuid()`,
		"a ticket closed":         `UPDATE ops_tickets SET closed_at = now()`,
		"a timer warned":          `UPDATE sla_timers SET warned_at = warn_at`,
		"a timer stopped":         `UPDATE sla_timers SET stopped_at = now()`,
		"a notification read":     `UPDATE notifications SET read_at = now()`,
		"a notification's email":  `UPDATE notifications SET email_status = 'skipped', email_attempts = 1`,
		"a check changed":         `UPDATE ticket_checks SET verified = false, note = 'Blurred'`,
		"a batch's results":       `UPDATE operator_batches SET results_applied_at = now()`,
		"an idempotency key gone": `DELETE FROM idempotency_keys`,
	}
	refused := map[string]string{
		"an application's kind":        `UPDATE applications SET kind = 'shortcode', name = NULL`,
		"an application's tenant":      `UPDATE applications SET tenant_id = gen_random_uuid()`,
		"an application's environment": `UPDATE applications SET environment = 'sandbox'`,
		"an application's country":     `UPDATE applications SET country_code = 'TZ'`,
		"an application deleted":       `DELETE FROM applications`,
		"an item's network":            `UPDATE application_items SET network = 'AIRTEL_KE'`,
		"an item's application":        `UPDATE application_items SET application_id = gen_random_uuid()`,
		"an item deleted":              `DELETE FROM application_items`,
		"an option's fee":              `UPDATE mno_options SET setup_fee_minor = 1`,
		"an option's code":             `UPDATE mno_options SET code = 'OTHER'`,
		"an option deleted":            `DELETE FROM mno_options`,
		"a ticket's number":            `UPDATE ops_tickets SET number = number + 1000`,
		"a ticket deleted":             `DELETE FROM ops_tickets`,
		"a note rewritten":             `UPDATE ticket_notes SET body = 'something else'`,
		"a note shown to the client":   `UPDATE ticket_notes SET visible_to_client = true`,
		"a note deleted":               `DELETE FROM ticket_notes`,
		"a timer's breach moved":       `UPDATE sla_timers SET breach_at = breach_at + interval '1 day'`,
		"a timer deleted":              `DELETE FROM sla_timers`,
		"history rewritten":            `UPDATE state_changes SET reason = 'x'`,
		"history deleted":              `DELETE FROM state_changes`,
		"a notification's change":      `UPDATE notifications SET state_change_id = gen_random_uuid()`,
		"a notification deleted":       `DELETE FROM notifications`,
		"a notification's time":        `UPDATE notifications SET created_at = now()`,
		"a check's ticket":             `UPDATE ticket_checks SET ticket_id = gen_random_uuid()`,
		"a check deleted":              `DELETE FROM ticket_checks`,
		"a batch's network":            `UPDATE operator_batches SET network = 'AIRTEL_KE'`,
		"a batch deleted":              `DELETE FROM operator_batches`,
		"an item taken out of a batch": `DELETE FROM operator_batch_items`,
	}
	run := func(stmt string) error {
		return asTenant(ctx, db.app, tn, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
	}
	for name, stmt := range allowed {
		t.Run("may change "+name, func(t *testing.T) { wantCode(t, run(stmt), "") })
	}
	for name, stmt := range refused {
		t.Run("may not change "+name, func(t *testing.T) { wantCode(t, run(stmt), rlsViolation) })
	}
	t.Run("may move an item with its history", func(t *testing.T) {
		wantCode(t, run(`WITH h AS (INSERT INTO state_changes (id, tenant_id, item_id, from_state, to_state, event, actor, actor_id, at)
			VALUES (gen_random_uuid(), '`+tn.String()+`', '`+id(tr.item).String()+`', 'draft', 'submitted', 'submit', 'client', gen_random_uuid(), now()) RETURNING 1)
			UPDATE application_items SET state = 'submitted', state_changed_at = now() WHERE id = '`+id(tr.item).String()+`'`), "")
	})
	for name, c := range map[string]struct{ stmt, code string }{
		"an event processed":        {`INSERT INTO processed_events (event_id) VALUES (gen_random_uuid())`, ""},
		"a processed event deleted": {`DELETE FROM processed_events`, rlsViolation},
		"a ticket number taken":     {`SELECT nextval('applications.ticket_number_seq')`, ""},
		"the ticket numbers reset":  {`SELECT setval('applications.ticket_number_seq', 1)`, rlsViolation},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := db.app.Exec(ctx, c.stmt)
			wantCode(t, err, c.code)
		})
	}
}
