//go:build integration

package adapters

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

func counter(tenant uuid.UUID, name string, add, max int64) domain.Counter {
	return domain.Counter{Key: "lim:{" + tenant.String() + "}:" + name, Add: add, Max: max, Warn: max * 8 / 10, TTL: time.Hour, LimitID: uuid.New()}
}

// TestLimitStore: all or nothing, expiry, warnings once, release.
func TestLimitStore(t *testing.T) {
	ctx := context.Background()
	rdb := testkit.StartRedis(t)
	s := NewLimitStore(rdb)
	tenant := uuid.New()
	day, month := counter(tenant, "day", 3, 10), counter(tenant, "month", 3, 100)

	a, err := s.Apply(ctx, []domain.Counter{day, month})
	if err != nil || a.Refused != nil || len(a.Crossed) != 0 {
		t.Fatalf("Apply = %+v, %v", a, err)
	}
	if ttl := rdb.PTTL(ctx, day.Key).Val(); ttl <= 0 || ttl > time.Hour {
		t.Fatalf("day's TTL %s", ttl)
	}
	// 6 → 9 crosses day's warning at 8.
	a, _ = s.Apply(ctx, []domain.Counter{day, month})
	if a.Refused != nil || len(a.Crossed) != 0 {
		t.Fatalf("6 of 10: %+v", a)
	}
	a, _ = s.Apply(ctx, []domain.Counter{day, month})
	if a.Refused != nil || len(a.Crossed) != 1 || a.Crossed[0].Key != day.Key || a.Crossed[0].Level != domain.LevelWarning {
		t.Fatalf("9 of 10 should warn once: %+v", a)
	}
	// 9 + 3 > 10: refused, and month isn't counted either.
	a, _ = s.Apply(ctx, []domain.Counter{month, day})
	if a.Refused == nil || a.Refused.Key != day.Key {
		t.Fatalf("over the day's limit: %+v", a)
	}
	if got := rdb.Get(ctx, month.Key).Val(); got != "9" {
		t.Fatalf("month is %s after a refused send, want 9 (all or nothing)", got)
	}
	// A send that fits exactly.
	exact := day
	exact.Add = 1
	if a, _ = s.Apply(ctx, []domain.Counter{exact}); a.Refused != nil {
		t.Fatalf("exactly at the limit: %+v", a)
	}
	if err := s.Release(ctx, []domain.Counter{day, month}); err != nil {
		t.Fatal(err)
	}
	if d, m := rdb.Get(ctx, day.Key).Val(), rdb.Get(ctx, month.Key).Val(); d != "7" || m != "6" {
		t.Fatalf("after release day %s month %s, want 7 and 6", d, m)
	}
	over := day
	over.Add = 50
	if err := s.Release(ctx, []domain.Counter{over}); err != nil {
		t.Fatal(err)
	}
	if d := rdb.Get(ctx, day.Key).Val(); d != "0" {
		t.Fatalf("releasing more than counted left %s, want 0", d)
	}

	t.Run("a soft limit counts past its value and reports it once", func(t *testing.T) {
		soft := domain.Counter{Key: "lim:{" + tenant.String() + "}:soft", Add: 6, Max: -1, Warn: 8, SoftAt: 10, TTL: time.Hour}
		var levels []domain.Level
		for range 3 {
			a, err := s.Apply(ctx, []domain.Counter{soft})
			if err != nil || a.Refused != nil {
				t.Fatalf("a soft limit refused: %+v, %v", a, err)
			}
			for _, c := range a.Crossed {
				levels = append(levels, c.Level)
			}
		}
		if len(levels) != 2 || levels[0] != domain.LevelWarning || levels[1] != domain.LevelExceeded {
			t.Fatalf("crossings %v, want warning then exceeded, once each", levels)
		}
	})
}

// TestLimitStore_Concurrent: 200 sends of 1 at once against a hard limit
// of 100: exactly 100 are counted, never 101.
func TestLimitStore_Concurrent(t *testing.T) {
	ctx := context.Background()
	s := NewLimitStore(testkit.StartRedis(t))
	tenant := uuid.New()
	c := counter(tenant, "day", 1, 100)
	month := counter(tenant, "month", 1, 1_000_000)
	var counted, refused atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			a, err := s.Apply(ctx, []domain.Counter{c, month})
			switch {
			case err != nil:
				t.Error(err)
			case a.Refused != nil:
				refused.Add(1)
			default:
				counted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if counted.Load() != 100 || refused.Load() != 100 {
		t.Fatalf("%d counted, %d refused; want 100 and 100", counted.Load(), refused.Load())
	}
	if got := s.rdb.Get(ctx, month.Key).Val(); got != "100" {
		t.Fatalf("month %s, want 100: refused sends counted nothing", got)
	}
}
