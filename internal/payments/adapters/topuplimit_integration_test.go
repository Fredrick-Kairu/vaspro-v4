//go:build integration

package adapters_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

// TestRedisTopupLimiter: a rolling hour per account (task 8.2c-2).
func TestRedisTopupLimiter(t *testing.T) {
	l := adapters.NewRedisTopupLimiter(testkit.StartRedis(t))
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	for i := range 3 {
		if tok, _, err := l.Take(ctx, tenant, 3, time.Hour, start.Add(time.Duration(i)*time.Minute)); err != nil || tok == "" {
			t.Fatalf("take %d: %q %v", i, tok, err)
		}
	}
	tok, retry, err := l.Take(ctx, tenant, 3, time.Hour, start.Add(10*time.Minute))
	if err != nil || tok != "" || retry != 50*time.Minute {
		t.Fatalf("the 4th in the hour: %q, retry %s, %v; want refused, retry 50m (the first leaves at 10:00)", tok, retry, err)
	}
	if tok, _, _ := l.Take(ctx, other, 3, time.Hour, start.Add(10*time.Minute)); tok == "" {
		t.Fatal("another account's count was this one's")
	}
	if tok, _, _ := l.Take(ctx, tenant, 3, time.Hour, start.Add(time.Hour-time.Second)); tok != "" {
		t.Fatal("room a second before the first leaves the window")
	}
	if tok, _, _ := l.Take(ctx, tenant, 3, time.Hour, start.Add(time.Hour)); tok == "" {
		t.Fatal("no room once the first left the rolling hour")
	}

	t.Run("given back, it's room again", func(t *testing.T) {
		fresh := uuid.New()
		at := start
		a, _, _ := l.Take(ctx, fresh, 1, time.Hour, at)
		if b, _, _ := l.Take(ctx, fresh, 1, time.Hour, at); b != "" {
			t.Fatal("over the limit")
		}
		if err := l.Give(ctx, fresh, a); err != nil {
			t.Fatal(err)
		}
		if b, _, _ := l.Take(ctx, fresh, 1, time.Hour, at); b == "" {
			t.Fatal("a given-back count still held its place")
		}
	})
	t.Run("50 at once against a limit of 10: exactly 10", func(t *testing.T) {
		busy := uuid.New()
		var ok atomic.Int32
		var wg sync.WaitGroup
		for range 50 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if tok, _, err := l.Take(ctx, busy, 10, time.Hour, start); err == nil && tok != "" {
					ok.Add(1)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != 10 {
			t.Fatalf("%d counted", ok.Load())
		}
	})
}
