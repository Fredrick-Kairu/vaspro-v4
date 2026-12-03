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

// TopupLimiter counts live API top-ups per account in a rolling window
// (task 8.2c-2, OQ-38): per account, not per client, so several keys
// can't multiply it.
type TopupLimiter interface {
	// Take counts one top-up at now if fewer than limit were counted in
	// the window before it; otherwise it counts nothing and says when the
	// oldest leaves the window. The returned token gives it back.
	Take(ctx context.Context, tenant uuid.UUID, limit int, window time.Duration, now time.Time) (token string, retryAfter time.Duration, err error)
	// Give takes back a counted top-up that went no further.
	Give(ctx context.Context, tenant uuid.UUID, token string) error
}

// RedisTopupLimiter is TopupLimiter in Redis: a sorted set per account
// of the window's top-ups, by time, checked and added to in one script.
type RedisTopupLimiter struct{ c *cache.Cache }

// NewRedisTopupLimiter counts in c.
func NewRedisTopupLimiter(c *cache.Cache) *RedisTopupLimiter { return &RedisTopupLimiter{c: c} }

var _ TopupLimiter = (*RedisTopupLimiter)(nil)

// takeScript: KEYS[1] the account's set; ARGV now (ms), window (ms),
// limit, member. Drops what's left the window, then counts the member if
// there's room; else answers the oldest's time.
var takeScript = redis.NewScript(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', tonumber(ARGV[1]) - tonumber(ARGV[2]))
if redis.call('ZCARD', KEYS[1]) < tonumber(ARGV[3]) then
  redis.call('ZADD', KEYS[1], ARGV[1], ARGV[4])
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return -1
end
local oldest = redis.call('ZRANGE', KEYS[1], 0, 0, 'WITHSCORES')
return tonumber(oldest[2])
`)

func topupKey(tenant uuid.UUID) string { return "payments:api_topups:{" + tenant.String() + "}" }

// Take implements TopupLimiter.
func (l *RedisTopupLimiter) Take(ctx context.Context, tenant uuid.UUID, limit int, window time.Duration, now time.Time) (string, time.Duration, error) {
	token := uuid.NewString()
	ms := now.UnixMilli()
	res, err := takeScript.Run(ctx, l.c, []string{topupKey(tenant)}, ms, window.Milliseconds(), limit, token).Int64()
	if err != nil {
		return "", 0, fmt.Errorf("adapters: counting the API top-up: %w", err)
	}
	if res == -1 {
		return token, 0, nil
	}
	retry := time.Duration(res+window.Milliseconds()-ms) * time.Millisecond
	return "", max(retry, time.Second), nil
}

// Give implements TopupLimiter.
func (l *RedisTopupLimiter) Give(ctx context.Context, tenant uuid.UUID, token string) error {
	if token == "" {
		return nil
	}
	if err := l.c.ZRem(ctx, topupKey(tenant), token).Err(); err != nil {
		return fmt.Errorf("adapters: giving back the API top-up's count: %w", err)
	}
	return nil
}

// RetryAfterSeconds is a Retry-After header's value, rounded up.
func RetryAfterSeconds(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}
