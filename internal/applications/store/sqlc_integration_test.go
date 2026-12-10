//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
)

// TestQueries_RoundTrip: the starter queries in a client's transaction,
// each "once" where the data model says it must be.
func TestQueries_RoundTrip(t *testing.T) {
	db := newAppsDB(t)
	ctx := context.Background()
	tn := uuid.New()
	inTenant := func(fn func(q *store.Queries) error) error {
		return asTenant(ctx, db.app, tn, func(tx pgx.Tx) error { return fn(store.New(tx)) })
	}
	asSystem := func(fn func(q *store.Queries) error) error {
		return asRole(ctx, db.app, systemRole, func(tx pgx.Tx) error { return fn(store.New(tx)) })
	}

	var app store.ApplicationsApplication
	var it store.ApplicationsApplicationItem
	t.Run("an application with an item", func(t *testing.T) {
		err := inTenant(func(q *store.Queries) error {
			var err error
			app, err = q.CreateApplication(ctx, store.CreateApplicationParams{ID: uuid.New(), TenantID: tn, Environment: "live",
				Kind: store.ApplicationsKindSenderID, CountryCode: "KE", Currency: "KES", Name: pgtype.Text{String: "ACME", Valid: true},
				Purpose: "Order alerts", DocumentIds: []uuid.UUID{uuid.New()}, CreatedBy: uuid.New(), CreatedAt: now})
			if err != nil {
				return err
			}
			it, err = q.CreateItem(ctx, store.CreateItemParams{ID: uuid.New(), TenantID: tn, ApplicationID: app.ID, Network: "SAFARICOM", StateChangedAt: now})
			return err
		})
		wantCode(t, err, "")
		if it.State != store.ApplicationsItemStateDraft {
			t.Fatalf("a new item is %s", it.State)
		}
	})

	t.Run("submitted once", func(t *testing.T) {
		wantCode(t, inTenant(func(q *store.Queries) error {
			_, err := q.MarkApplicationSubmitted(ctx, store.MarkApplicationSubmittedParams{At: now, ID: app.ID})
			return err
		}), "")
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.MarkApplicationSubmitted(ctx, store.MarkApplicationSubmittedParams{At: now, ID: app.ID})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("submitted again: %v, want ErrNoRows", err)
		}
	})

	t.Run("a move with its history, and only from the decided state", func(t *testing.T) {
		move := func(from, to store.ApplicationsItemState) error {
			return inTenant(func(q *store.Queries) error {
				if _, err := q.GetItemForUpdate(ctx, it.ID); err != nil {
					return err
				}
				if _, err := q.RecordStateChange(ctx, store.RecordStateChangeParams{ID: uuid.New(), TenantID: tn, ItemID: it.ID,
					FromState: from, ToState: to, Event: "submit", Actor: "client",
					ActorID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, At: now}); err != nil {
					return err
				}
				_, err := q.MoveItem(ctx, store.MoveItemParams{ToState: to, At: now, ID: it.ID, FromState: from})
				return err
			})
		}
		wantCode(t, move(store.ApplicationsItemStateDraft, store.ApplicationsItemStateSubmitted), "")
		if err := move(store.ApplicationsItemStateDraft, store.ApplicationsItemStateSubmitted); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("the same move again: %v, want ErrNoRows", err)
		}
		var history []store.ApplicationsStateChange
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			history, err = q.ListStateChanges(ctx, it.ID)
			return err
		}), "")
		if len(history) != 1 || history[0].ToState != store.ApplicationsItemStateSubmitted {
			t.Fatalf("history %+v", history)
		}
		n := 0
		wantCode(t, inTenant(func(q *store.Queries) error {
			_, err := q.CreateNotification(ctx, store.CreateNotificationParams{ID: uuid.New(), TenantID: tn, StateChangeID: history[0].ID, EmailStatus: "none", CreatedAt: now})
			if err != nil {
				return err
			}
			n++
			_, err = q.CreateNotification(ctx, store.CreateNotificationParams{ID: uuid.New(), TenantID: tn, StateChangeID: history[0].ID, EmailStatus: "none", CreatedAt: now})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			n++
			return err
		}), "")
		if n != 1 {
			t.Fatalf("%d notifications for one change", n)
		}
	})

	t.Run("one ticket, numbered", func(t *testing.T) {
		var first store.ApplicationsOpsTicket
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			first, err = q.OpenTicket(ctx, store.OpenTicketParams{ID: uuid.New(), TenantID: tn, ApplicationID: app.ID, OpenedAt: now})
			return err
		}), "")
		if first.Number < 1 {
			t.Fatalf("ticket number %d", first.Number)
		}
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.OpenTicket(ctx, store.OpenTicketParams{ID: uuid.New(), TenantID: tn, ApplicationID: app.ID, OpenedAt: now})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a second ticket: %v, want ErrNoRows", err)
		}
		var queue []store.ApplicationsOpsTicket
		wantCode(t, asSystem(func(q *store.Queries) error {
			var err error
			queue, err = q.ListOpenTickets(ctx, 10)
			return err
		}), "")
		if len(queue) != 1 || queue[0].ID != first.ID {
			t.Fatalf("staff's queue %+v", queue)
		}
	})

	t.Run("one option chosen", func(t *testing.T) {
		var a, b store.ApplicationsMnoOption
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			p := store.CreateOptionParams{TenantID: tn, ItemID: it.ID, Round: 1, Currency: "KES", SetupFeeMinor: 500000,
				RecurringFeeMinor: 100000, Interval: "month", PricesIncludeTax: true, OfferedBy: uuid.New(), CreatedAt: now}
			p.ID, p.Code = uuid.New(), "ACME"
			if a, err = q.CreateOption(ctx, p); err != nil {
				return err
			}
			p.ID, p.Code = uuid.New(), "ACMEKE"
			b, err = q.CreateOption(ctx, p)
			return err
		}), "")
		wantCode(t, inTenant(func(q *store.Queries) error {
			if _, err := q.ChooseOption(ctx, store.ChooseOptionParams{ID: a.ID, ItemID: it.ID}); err != nil {
				return err
			}
			_, err := q.SetChosenOption(ctx, store.SetChosenOptionParams{OptionID: a.ID, Label: a.Code, ID: it.ID})
			return err
		}), "")
		wantCode(t, inTenant(func(q *store.Queries) error {
			_, err := q.ChooseOption(ctx, store.ChooseOptionParams{ID: b.ID, ItemID: it.ID})
			return err
		}), uniqueViolation)
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.ChooseOption(ctx, store.ChooseOptionParams{ID: a.ID, ItemID: it.ID})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("chosen again: %v, want ErrNoRows", err)
		}
	})

	t.Run("one running timer a step, found when due", func(t *testing.T) {
		p := store.StartTimerParams{ID: uuid.New(), TenantID: tn, ItemID: it.ID, Phase: "sourcing", StartedAt: now,
			WarnAt: now.Add(time.Hour), BreachAt: now.Add(2 * time.Hour)}
		wantCode(t, inTenant(func(q *store.Queries) error { _, err := q.StartTimer(ctx, p); return err }), "")
		p.ID = uuid.New()
		if err := inTenant(func(q *store.Queries) error { _, err := q.StartTimer(ctx, p); return err }); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a second running timer: %v, want ErrNoRows", err)
		}
		due := func(at time.Time) int {
			var n int
			wantCode(t, asSystem(func(q *store.Queries) error {
				timers, err := q.ListDueTimers(ctx, store.ListDueTimersParams{Now: at, Max: 10})
				n = len(timers)
				return err
			}), "")
			return n
		}
		if n := due(now.Add(time.Hour - time.Second)); n != 0 {
			t.Fatalf("%d due a second before the warning", n)
		}
		if n := due(now.Add(time.Hour)); n != 1 {
			t.Fatalf("%d due at the warning", n)
		}
		wantCode(t, inTenant(func(q *store.Queries) error {
			_, err := q.StopTimers(ctx, store.StopTimersParams{At: now, ItemID: it.ID})
			return err
		}), "")
		if n := due(now.Add(3 * time.Hour)); n != 0 {
			t.Fatalf("%d due once stopped", n)
		}
	})

	t.Run("another client sees nothing", func(t *testing.T) {
		err := asTenant(ctx, db.app, uuid.New(), func(tx pgx.Tx) error {
			_, err := store.New(tx).GetApplication(ctx, app.ID)
			return err
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("another client reading it: %v, want ErrNoRows", err)
		}
	})

	t.Run("an item found by its invoice, across clients", func(t *testing.T) {
		invoice := uuid.New()
		if _, err := db.super.Exec(ctx, `UPDATE application_items SET invoice_id = $1 WHERE id = $2`, invoice, it.ID); err != nil {
			t.Fatal(err)
		}
		var found store.ApplicationsApplicationItem
		wantCode(t, asSystem(func(q *store.Queries) error {
			var err error
			found, err = q.FindItemByInvoice(ctx, pgtype.UUID{Bytes: invoice, Valid: true})
			return err
		}), "")
		if found.ID != it.ID || found.TenantID != tn {
			t.Fatalf("found %+v", found)
		}
	})
}
