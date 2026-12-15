package adapters

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
)

// SimLimits counts a tenant's simulator sessions a day and steps a minute
// (task 11.8), so the sandbox can't flood a client's URL.
type SimLimits interface {
	// Session takes one of the tenant's sessions for day (the country's,
	// YYYY-MM-DD); false once limit were taken.
	Session(ctx context.Context, tenant uuid.UUID, day string, limit int) (bool, error)
	// Step takes one of the tenant's steps in now's minute; false once
	// limit were taken, with how long until the next minute.
	Step(ctx context.Context, tenant uuid.UUID, now time.Time, limit int) (bool, time.Duration, error)
}

// RedisSimLimits counts in VASPRO's Redis, one key per tenant and window,
// living a little longer than the window.
type RedisSimLimits struct{ c *cache.Cache }

var _ SimLimits = (*RedisSimLimits)(nil)

// NewRedisSimLimits counts in c.
func NewRedisSimLimits(c *cache.Cache) *RedisSimLimits { return &RedisSimLimits{c: c} }

// Session implements SimLimits.
func (r *RedisSimLimits) Session(ctx context.Context, tenant uuid.UUID, day string, limit int) (bool, error) {
	n, err := r.take(ctx, "ussd:sim:{"+tenant.String()+"}:day:"+day, 48*time.Hour)
	return n <= int64(limit), err
}

// Step implements SimLimits.
func (r *RedisSimLimits) Step(ctx context.Context, tenant uuid.UUID, now time.Time, limit int) (bool, time.Duration, error) {
	minute := now.Truncate(time.Minute)
	n, err := r.take(ctx, "ussd:sim:{"+tenant.String()+"}:min:"+strconv.FormatInt(minute.Unix(), 10), 2*time.Minute)
	return n <= int64(limit), minute.Add(time.Minute).Sub(now), err
}

func (r *RedisSimLimits) take(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	var incr *redis.IntCmd
	_, err := r.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		incr = p.Incr(ctx, key)
		p.Expire(ctx, key, ttl)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("ussd: counting the simulator's limits: %w", err)
	}
	return incr.Val(), nil
}
