//go:build integration

package adapters_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

func liveSession(gatewayID string) adapters.LiveSession {
	return adapters.LiveSession{
		ID: uuid.New(), Gateway: "vaspro", GatewaySessionID: gatewayID, TenantID: uuid.New(), Environment: "live",
		CodeID: uuid.New(), Code: "*309*12#", Network: "SAFARICOM", MSISDN: "254700000001",
		Engine:    domain.Session{State: domain.StateStarted, LastStepAt: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)},
		StartedAt: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC),
		Inputs:    map[string]string{},
	}
}

// TestSessions_Redis: live sessions in Redis (task 11.1, data model §14):
// keyed by the gateway and its session ID, created once, living for the
// network's timeout from their last save, saved only from the revision
// read (two steps racing on one session can't both land).
func TestSessions_Redis(t *testing.T) {
	ctx := context.Background()
	store := adapters.NewRedisSessions(testkit.StartRedis(t))
	timeout := 180 * time.Second
	due := time.Date(2026, 12, 12, 9, 3, 0, 0, time.UTC)

	t.Run("created once; a repeated start finds the first", func(t *testing.T) {
		s := liveSession(uuid.NewString())
		got, created, err := store.Create(ctx, s, timeout, due)
		if err != nil || !created || got.ID != s.ID || got.Rev != 1 {
			t.Fatalf("create: %+v, %v, %v", got, created, err)
		}
		again := s
		again.ID = uuid.New()
		got, created, err = store.Create(ctx, again, timeout, due)
		if err != nil || created || got.ID != s.ID {
			t.Fatalf("a second start: %v, created %v, %v; want the first session", got.ID, created, err)
		}
	})

	t.Run("read back whole", func(t *testing.T) {
		s := liveSession(uuid.NewString())
		s.Inputs["amount"] = "250"
		s.Node, s.HoldRef, s.Version = "home", "ussd_session:"+s.ID.String(), 3
		if _, _, err := store.Create(ctx, s, timeout, due); err != nil {
			t.Fatal(err)
		}
		got, err := store.Get(ctx, s.Gateway, s.GatewaySessionID)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != s.ID || got.TenantID != s.TenantID || got.MSISDN != s.MSISDN || got.Inputs["amount"] != "250" ||
			got.Node != "home" || got.Version != 3 || got.Engine.State != domain.StateStarted || !got.Engine.LastStepAt.Equal(s.Engine.LastStepAt) {
			t.Fatalf("read back %+v", got)
		}
	})

	t.Run("lives for the timeout from its last save", func(t *testing.T) {
		s := liveSession(uuid.NewString())
		if _, _, err := store.Create(ctx, s, timeout, due); err != nil {
			t.Fatal(err)
		}
		ttl, err := store.TTL(ctx, s.Gateway, s.GatewaySessionID)
		if err != nil || ttl <= timeout-5*time.Second || ttl > timeout {
			t.Fatalf("after create, the TTL is %v (%v); want about %v", ttl, err, timeout)
		}
		got, _ := store.Get(ctx, s.Gateway, s.GatewaySessionID)
		got.Engine.State = domain.StateEnded
		if err := store.Save(ctx, got, 30*time.Second, due); err != nil {
			t.Fatal(err)
		}
		if ttl, _ = store.TTL(ctx, s.Gateway, s.GatewaySessionID); ttl <= 25*time.Second || ttl > 30*time.Second {
			t.Fatalf("after a save with 30s, the TTL is %v", ttl)
		}
	})

	t.Run("saved only from the revision read", func(t *testing.T) {
		s := liveSession(uuid.NewString())
		if _, _, err := store.Create(ctx, s, timeout, due); err != nil {
			t.Fatal(err)
		}
		first, _ := store.Get(ctx, s.Gateway, s.GatewaySessionID)
		second := first
		first.Node = "first"
		if err := store.Save(ctx, first, timeout, due); err != nil {
			t.Fatal(err)
		}
		second.Node = "second"
		if err := store.Save(ctx, second, timeout, due); !errors.Is(err, adapters.ErrStale) {
			t.Fatalf("a save from an old revision: %v, want ErrStale", err)
		}
		got, _ := store.Get(ctx, s.Gateway, s.GatewaySessionID)
		if got.Node != "first" || got.Rev != 2 {
			t.Fatalf("after the race: node %q, rev %d; want first, 2", got.Node, got.Rev)
		}
	})

	t.Run("racing saves: one lands", func(t *testing.T) {
		s := liveSession(uuid.NewString())
		if _, _, err := store.Create(ctx, s, timeout, due); err != nil {
			t.Fatal(err)
		}
		read, _ := store.Get(ctx, s.Gateway, s.GatewaySessionID)
		var wg sync.WaitGroup
		var mu sync.Mutex
		landed := 0
		for i := range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				mine := read
				mine.Engine.Steps = i
				if err := store.Save(ctx, mine, timeout, due); err == nil {
					mu.Lock()
					landed++
					mu.Unlock()
				} else if !errors.Is(err, adapters.ErrStale) {
					t.Errorf("save: %v", err)
				}
			}()
		}
		wg.Wait()
		if landed != 1 {
			t.Fatalf("%d of 10 racing saves landed, want 1", landed)
		}
	})

	t.Run("a session that isn't there", func(t *testing.T) {
		if _, err := store.Get(ctx, "vaspro", uuid.NewString()); !errors.Is(err, adapters.ErrNoSession) {
			t.Fatalf("get: %v, want ErrNoSession", err)
		}
		ghost := liveSession(uuid.NewString())
		ghost.Rev = 1
		if err := store.Save(ctx, ghost, timeout, due); !errors.Is(err, adapters.ErrNoSession) {
			t.Fatalf("saving a session that expired: %v, want ErrNoSession", err)
		}
	})

	t.Run("gateways don't share session IDs", func(t *testing.T) {
		id := uuid.NewString()
		a := liveSession(id)
		b := liveSession(id)
		b.Gateway = "other"
		if _, created, _ := store.Create(ctx, a, timeout, due); !created {
			t.Fatal("a wasn't created")
		}
		if _, created, _ := store.Create(ctx, b, timeout, due); !created {
			t.Fatal("the same session ID from another gateway found a's session")
		}
	})

	t.Run("indexed by when each is due, per gateway", func(t *testing.T) {
		gw := "due" + uuid.NewString()[:8]
		at := func(min int) time.Time { return time.Date(2026, 12, 12, 9, min, 0, 0, time.UTC) }
		var ids []string
		for i, min := range []int{5, 1, 3} {
			s := liveSession(uuid.NewString())
			s.Gateway = gw
			ids = append(ids, s.GatewaySessionID)
			if _, _, err := store.Create(ctx, s, timeout, at(min)); err != nil {
				t.Fatalf("create %d: %v", i, err)
			}
		}
		got, err := store.Due(ctx, gw, at(3), 10)
		if err != nil || len(got) != 2 || got[0] != ids[1] || got[1] != ids[2] {
			t.Fatalf("due by 9:03: %v, %v; want %v then %v, the earliest first", got, err, ids[1], ids[2])
		}
		if got, _ := store.Due(ctx, gw, at(9), 1); len(got) != 1 || got[0] != ids[1] {
			t.Fatalf("a limit of one: %v", got)
		}
		// A save moves the session's due time.
		s, _ := store.Get(ctx, gw, ids[1])
		if err := store.Save(ctx, s, timeout, at(8)); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.Due(ctx, gw, at(3), 10); len(got) != 1 || got[0] != ids[2] {
			t.Fatalf("after moving the first to 9:08: %v", got)
		}
		// A stale save moves nothing.
		if err := store.Save(ctx, s, timeout, at(0)); !errors.Is(err, adapters.ErrStale) {
			t.Fatalf("stale save: %v", err)
		}
		if got, _ := store.Due(ctx, gw, at(3), 10); len(got) != 1 || got[0] != ids[2] {
			t.Fatalf("a stale save moved the index: %v", got)
		}
		if err := store.Done(ctx, gw, ids[2]); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.Due(ctx, gw, at(9), 10); len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
			t.Fatalf("after done: %v", got)
		}
		if got, _ := store.Due(ctx, "other"+gw, at(9), 10); len(got) != 0 {
			t.Fatalf("another gateway's index: %v", got)
		}
	})
}
