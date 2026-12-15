//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func num(n int64) pgtype.Numeric { return pgtype.Numeric{Int: big.NewInt(n), Valid: true} }

// TestQueries_RoundTrip: the starter queries in a client's transaction
// (or ussd_system's where they say so), each "once" where the data model
// says it must be.
func TestQueries_RoundTrip(t *testing.T) {
	db := newUSSDDB(t)
	ctx := context.Background()
	tn := uuid.New()
	inTenant := func(fn func(q *store.Queries) error) error {
		return asTenant(ctx, db.app, tn, func(tx pgx.Tx) error { return fn(store.New(tx)) })
	}
	asSystem := func(fn func(q *store.Queries) error) error {
		return asRole(ctx, db.app, systemRole, func(tx pgx.Tx) error { return fn(store.New(tx)) })
	}

	var app store.UssdApp
	var v1, v2 store.UssdMenuVersion
	t.Run("an app with two versions, numbered", func(t *testing.T) {
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			if app, err = q.CreateApp(ctx, store.CreateAppParams{ID: uuid.New(), TenantID: tn, Environment: "live", Name: "Balances",
				Mode: store.UssdAppModeMenu, DefaultMessage: "Try again later", SigningSecretSealed: []byte("sealed"), At: now}); err != nil {
				return err
			}
			if v1, err = q.CreateVersion(ctx, store.CreateVersionParams{ID: uuid.New(), TenantID: tn, AppID: app.ID, Nodes: []byte(`{"start": "a"}`), At: now}); err != nil {
				return err
			}
			if _, err = q.PublishVersion(ctx, store.PublishVersionParams{At: now, ID: v1.ID}); err != nil {
				return err
			}
			v2, err = q.CreateVersion(ctx, store.CreateVersionParams{ID: uuid.New(), TenantID: tn, AppID: app.ID, Nodes: []byte(`{"start": "b"}`), At: now})
			return err
		}), "")
		if v1.Number != 1 || v2.Number != 2 || v2.Status != "draft" {
			t.Fatalf("versions %d and %d (%s); want 1 and 2, a draft", v1.Number, v2.Number, v2.Status)
		}
	})

	t.Run("published once; a published version isn't a draft to edit", func(t *testing.T) {
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.PublishVersion(ctx, store.PublishVersionParams{At: now, ID: v1.ID})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("published again: %v, want ErrNoRows", err)
		}
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.UpdateDraft(ctx, store.UpdateDraftParams{Nodes: []byte(`{}`), ID: v1.ID})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a published version edited as a draft: %v, want ErrNoRows", err)
		}
	})

	t.Run("publish the second, then roll back to the first", func(t *testing.T) {
		var prev store.UssdMenuVersion
		wantCode(t, inTenant(func(q *store.Queries) error {
			if _, err := q.PublishVersion(ctx, store.PublishVersionParams{At: now, ID: v2.ID}); err != nil {
				return err
			}
			if _, err := q.SetCurrentVersion(ctx, store.SetCurrentVersionParams{VersionID: pgtype.UUID{Bytes: v2.ID, Valid: true}, At: now, ID: app.ID}); err != nil {
				return err
			}
			var err error
			if prev, err = q.PreviousPublished(ctx, store.PreviousPublishedParams{AppID: app.ID, BeforeNumber: v2.Number}); err != nil {
				return err
			}
			_, err = q.SetCurrentVersion(ctx, store.SetCurrentVersionParams{VersionID: pgtype.UUID{Bytes: prev.ID, Valid: true}, At: now, ID: app.ID})
			return err
		}), "")
		if prev.ID != v1.ID {
			t.Fatalf("rollback's target is version %d, want 1", prev.Number)
		}
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.PreviousPublished(ctx, store.PreviousPublishedParams{AppID: app.ID, BeforeNumber: v1.Number})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a rollback from the first version: %v, want ErrNoRows", err)
		}
	})

	t.Run("a version by its number; the app's settings and secret changed (task 11.4)", func(t *testing.T) {
		var got store.UssdMenuVersion
		var changed, rotated store.UssdApp
		later := now.Add(time.Hour)
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			if got, err = q.GetVersionByNumber(ctx, store.GetVersionByNumberParams{AppID: app.ID, Number: 2}); err != nil {
				return err
			}
			if changed, err = q.UpdateApp(ctx, store.UpdateAppParams{Name: "Balances 2", DefaultMessage: "Later",
				UnavailableMessage: pgtype.Text{String: "Closed", Valid: true}, At: later, ID: app.ID}); err != nil {
				return err
			}
			rotated, err = q.SetAppSecret(ctx, store.SetAppSecretParams{SigningSecretSealed: []byte("sealed-2"), At: later, ID: app.ID})
			return err
		}), "")
		if got.ID != v2.ID {
			t.Fatalf("version 2 is %v, want %v", got.ID, v2.ID)
		}
		if changed.Name != "Balances 2" || changed.DefaultMessage != "Later" || changed.UnavailableMessage.String != "Closed" ||
			changed.Mode != store.UssdAppModeMenu || !changed.UpdatedAt.Equal(later) {
			t.Fatalf("changed: %+v", changed)
		}
		if string(rotated.SigningSecretSealed) != "sealed-2" {
			t.Fatalf("secret: %q", rotated.SigningSecretSealed)
		}
		if err := inTenant(func(q *store.Queries) error {
			_, err := q.GetVersionByNumber(ctx, store.GetVersionByNumberParams{AppID: app.ID, Number: 3})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("version 3: %v, want ErrNoRows", err)
		}
	})

	ext := int32(nextExtension())
	var ch store.UssdCode
	t.Run("a channel, found by its extension across clients", func(t *testing.T) {
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			ch, err = q.CreateCode(ctx, store.CreateCodeParams{ID: uuid.New(), TenantID: tn, Environment: "live",
				Kind: store.UssdCodeKindUssdExtensionRange, Status: store.UssdCodeStatusActive, Parent: text("309"),
				ExtensionFrom: pgtype.Int4{Int32: ext, Valid: true}, ExtensionTo: pgtype.Int4{Int32: ext + 9, Valid: true},
				Source: "self_service", AppID: pgtype.UUID{Bytes: app.ID, Valid: true}, At: now})
			return err
		}), "")
		var found store.UssdCode
		var taken []store.TakenExtensionsRow
		wantCode(t, asSystem(func(q *store.Queries) error {
			var err error
			if found, err = q.FindSharedCode(ctx, store.FindSharedCodeParams{Environment: "live", Parent: text("309"), Extension: ext + 4}); err != nil {
				return err
			}
			taken, err = q.TakenExtensions(ctx, store.TakenExtensionsParams{Environment: "live", Parent: text("309")})
			return err
		}), "")
		if found.ID != ch.ID || found.TenantID != tn || len(taken) != 1 || taken[0].ExtensionFrom.Int32 != ext {
			t.Fatalf("found %v (tenant %v), taken %+v", found.ID, found.TenantID, taken)
		}
		if err := asSystem(func(q *store.Queries) error {
			_, err := q.FindSharedCode(ctx, store.FindSharedCodeParams{Environment: "live", Parent: text("309"), Extension: ext + 10})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("the extension past the range: %v, want ErrNoRows", err)
		}
	})

	t.Run("a status changes from the one seen, once", func(t *testing.T) {
		suspend := store.SetCodeStatusParams{ToStatus: store.UssdCodeStatusSuspended, Reason: text("Unpaid invoice"), At: now,
			ID: ch.ID, FromStatus: store.UssdCodeStatusActive}
		wantCode(t, inTenant(func(q *store.Queries) error { _, err := q.SetCodeStatus(ctx, suspend); return err }), "")
		if err := inTenant(func(q *store.Queries) error { _, err := q.SetCodeStatus(ctx, suspend); return err }); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("suspended again: %v, want ErrNoRows", err)
		}
		var released store.UssdCode
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			released, err = q.SetCodeStatus(ctx, store.SetCodeStatusParams{ToStatus: store.UssdCodeStatusReleased, At: now,
				ID: ch.ID, FromStatus: store.UssdCodeStatusSuspended})
			return err
		}), "")
		if !released.ReleasedAt.Valid {
			t.Fatal("released with no time")
		}
		if err := asSystem(func(q *store.Queries) error {
			_, err := q.FindSharedCode(ctx, store.FindSharedCodeParams{Environment: "live", Parent: text("309"), Extension: ext})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a released range still found: %v", err)
		}
	})

	t.Run("the released range cools off, blocked; the codes counted and found by source (task 11.6)", func(t *testing.T) {
		var cooling []store.CoolingOffRow
		var blocked []uuid.UUID
		var coolingID uuid.UUID
		var system store.UssdCode
		wantCode(t, asSystem(func(q *store.Queries) error {
			var err error
			if cooling, err = q.CoolingOff(ctx, store.CoolingOffParams{Environment: "live", Parent: text("309"), Since: now.Add(-time.Hour)}); err != nil {
				return err
			}
			if blocked, err = q.BlockedCodes(ctx, now.Add(-time.Hour)); err != nil {
				return err
			}
			if coolingID, err = q.FindCoolingOffCode(ctx, store.FindCoolingOffCodeParams{Environment: "live", Parent: text("309"),
				Since: now.Add(-time.Hour), Extension: ext + 9}); err != nil {
				return err
			}
			system, err = q.GetCodeAsSystem(ctx, ch.ID)
			return err
		}), "")
		if len(cooling) != 1 || cooling[0].ID != ch.ID || cooling[0].TenantID != tn || cooling[0].ExtensionFrom.Int32 != ext ||
			!slices.Contains(blocked, ch.ID) || coolingID != ch.ID || system.ID != ch.ID {
			t.Fatalf("cooling %+v, blocked %v, found %v, by ID %v", cooling, blocked, coolingID, system.ID)
		}
		if err := asSystem(func(q *store.Queries) error {
			if got, err := q.CoolingOff(ctx, store.CoolingOffParams{Environment: "live", Parent: text("309"), Since: now}); err != nil || len(got) != 0 {
				return fmt.Errorf("released before since: %v, %v", got, err)
			}
			if got, err := q.BlockedCodes(ctx, now); err != nil || slices.Contains(got, ch.ID) {
				return fmt.Errorf("blocked after since: %v, %v", got, err)
			}
			_, err := q.FindCoolingOffCode(ctx, store.FindCoolingOffCodeParams{Environment: "live", Parent: text("309"), Since: now.Add(-time.Hour), Extension: ext + 10})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("past the range: %v, want ErrNoRows", err)
		}
		var n int32
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			n, err = q.CountSharedCodes(ctx, "live")
			return err
		}), "")
		if n != 0 {
			t.Fatalf("a released range counted: %d", n)
		}
	})

	t.Run("a dedicated code found on its network only", func(t *testing.T) {
		code, ref := "*483*77#", uuid.NewString()
		var made, bySource store.UssdCode
		wantCode(t, inTenant(func(q *store.Queries) error {
			var err error
			made, err = q.CreateCode(ctx, store.CreateCodeParams{ID: uuid.New(), TenantID: tn, Environment: "live",
				Kind: store.UssdCodeKindUssdCode, Status: store.UssdCodeStatusActive, Code: text(code), Network: text("SAFARICOM"),
				Source: "application_item", SourceRef: text(ref), At: now})
			return err
		}), "")
		wantCode(t, asSystem(func(q *store.Queries) error {
			var err error
			bySource, err = q.FindCodeBySource(ctx, store.FindCodeBySourceParams{Source: "application_item", SourceRef: text(ref)})
			return err
		}), "")
		if bySource.ID != made.ID {
			t.Fatalf("by its application item: %v, want %v", bySource.ID, made.ID)
		}
		wantCode(t, asSystem(func(q *store.Queries) error {
			_, err := q.FindDedicatedCode(ctx, store.FindDedicatedCodeParams{Environment: "live", Code: text(code), Network: text("SAFARICOM")})
			return err
		}), "")
		if err := asSystem(func(q *store.Queries) error {
			_, err := q.FindDedicatedCode(ctx, store.FindDedicatedCodeParams{Environment: "live", Code: text(code), Network: text("AIRTEL_KE")})
			return err
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("found on another network: %v", err)
		}
	})

	t.Run("sessions counted per day; a level once a day", func(t *testing.T) {
		day := pgtype.Date{Time: now, Valid: true}
		tomorrow := pgtype.Date{Time: now.AddDate(0, 0, 1), Valid: true}
		var since, before store.SessionsBetweenRow
		var second int64
		var set bool
		wantCode(t, inTenant(func(q *store.Queries) error {
			for range 2 {
				if err := q.CountSession(ctx, store.CountSessionParams{TenantID: tn, Environment: "live", Day: day, Network: "SAFARICOM", Tokens: num(1)}); err != nil {
					return err
				}
			}
			if err := q.CountSession(ctx, store.CountSessionParams{TenantID: tn, Environment: "sandbox", Day: day, Network: "SAFARICOM", Tokens: num(0)}); err != nil {
				return err
			}
			var err error
			if since, err = q.SessionsBetween(ctx, store.SessionsBetweenParams{Since: day, Until: tomorrow}); err != nil {
				return err
			}
			if before, err = q.SessionsBetween(ctx, store.SessionsBetweenParams{Since: day, Until: day}); err != nil {
				return err
			}
			level := store.RecordLowBalanceLevelParams{TenantID: tn, Day: day, LevelTokens: num(6), At: now}
			if _, err = q.RecordLowBalanceLevel(ctx, level); err != nil {
				return err
			}
			if second, err = q.RecordLowBalanceLevel(ctx, level); err != nil {
				return err
			}
			set, err = q.LowBalanceLevelSet(ctx, store.LowBalanceLevelSetParams{TenantID: tn, Day: day})
			return err
		}), "")
		tokens, err := since.Tokens.Int64Value()
		if err != nil {
			t.Fatal(err)
		}
		if since.Sessions != 2 || tokens.Int64 != 2 {
			t.Fatalf("live since today: %d sessions, %d tokens; want 2 and 2 (the sandbox's aren't counted)", since.Sessions, tokens.Int64)
		}
		if second != 0 || !set {
			t.Fatalf("a second level the same day wrote %d rows; set %v", second, set)
		}
		if before.Sessions != 0 {
			t.Fatalf("until is exclusive: %d sessions on [today, today)", before.Sessions)
		}
	})

	t.Run("the tenants whose level to set: live use in the window, or a level still above 0", func(t *testing.T) {
		quiet, cleared, sandbox := uuid.New(), uuid.New(), uuid.New()
		day := pgtype.Date{Time: now, Valid: true}
		lastWeek := pgtype.Date{Time: now.AddDate(0, 0, -8), Valid: true}
		for tenant, fn := range map[uuid.UUID]func(q *store.Queries) error{
			quiet: func(q *store.Queries) error { // no use now; its level last set above 0
				_, err := q.RecordLowBalanceLevel(ctx, store.RecordLowBalanceLevelParams{TenantID: quiet, Day: lastWeek, LevelTokens: num(3), At: now})
				return err
			},
			cleared: func(q *store.Queries) error { // its level already cleared
				_, err := q.RecordLowBalanceLevel(ctx, store.RecordLowBalanceLevelParams{TenantID: cleared, Day: lastWeek, LevelTokens: num(0), At: now})
				return err
			},
			sandbox: func(q *store.Queries) error {
				return q.CountSession(ctx, store.CountSessionParams{TenantID: sandbox, Environment: "sandbox", Day: day, Network: "SAFARICOM", Tokens: num(0)})
			},
		} {
			if err := asTenant(ctx, db.app, tenant, func(tx pgx.Tx) error { return fn(store.New(tx)) }); err != nil {
				t.Fatal(err)
			}
		}
		var got []uuid.UUID
		if err := asSystem(func(q *store.Queries) error {
			var err error
			got, err = q.LowBalanceTenants(ctx, store.LowBalanceTenantsParams{Since: day, Until: pgtype.Date{Time: now.AddDate(0, 0, 1), Valid: true}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		want := map[uuid.UUID]bool{tn: true, quiet: true}
		if len(got) != len(want) || !want[got[0]] || !want[got[1]] {
			t.Fatalf("tenants %v; want the active one and the quiet one", got)
		}
	})
}
