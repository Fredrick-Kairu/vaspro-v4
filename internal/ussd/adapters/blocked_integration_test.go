//go:build integration

package adapters_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
)

// TestBlockedCodes_Redis: the codes whose running sessions end at their
// next step (task 11.6): blocked and unblocked one by one, and replaced
// whole by the reconcile, an empty replacement clearing it.
func TestBlockedCodes_Redis(t *testing.T) {
	ctx := context.Background()
	b := adapters.NewRedisBlockedCodes(testkit.StartRedis(t))
	a, c, d := uuid.New(), uuid.New(), uuid.New()
	is := func(id uuid.UUID, want bool) {
		t.Helper()
		if got, err := b.Blocked(ctx, id); err != nil || got != want {
			t.Fatalf("%v blocked: %v, %v; want %v", id, got, err, want)
		}
	}
	is(a, false)
	if err := b.Block(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := b.Block(ctx, a); err != nil { // twice: still one
		t.Fatal(err)
	}
	is(a, true)
	if err := b.Unblock(ctx, a); err != nil {
		t.Fatal(err)
	}
	is(a, false)
	if err := b.Unblock(ctx, a); err != nil { // not there: no error
		t.Fatal(err)
	}

	if err := b.Block(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := b.Replace(ctx, []uuid.UUID{c, d}); err != nil {
		t.Fatal(err)
	}
	is(a, false) // a block the database doesn't hold is dropped
	is(c, true)
	is(d, true)
	if err := b.Replace(ctx, nil); err != nil {
		t.Fatal(err)
	}
	is(c, false)
	is(d, false)
}
