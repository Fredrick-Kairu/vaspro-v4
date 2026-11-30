package adapters

import (
	"context"
	"fmt"
	"strconv"

	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
)

// LimitStore counts sends against limits in Redis (task 7.5, data model
// §11). A send's counters share the tenant's hash tag, so one script sees
// them all on one node.
type LimitStore struct {
	rdb *cache.Cache
}

// NewLimitStore uses Redis through platform/cache.
func NewLimitStore(rdb *cache.Cache) *LimitStore { return &LimitStore{rdb: rdb} }

// applyScript checks every counter first and refuses the whole send if
// any would pass its Max; only then adds to them all, setting each new
// counter's expiry. Per counter, ARGV holds add, max and ttl (ms). It
// returns {0, after…} or {refused index, current value}.
var applyScript = redis.NewScript(`
for i = 1, #KEYS do
  local v = tonumber(redis.call('GET', KEYS[i]) or '0')
  local add = tonumber(ARGV[(i-1)*3+1])
  local max = tonumber(ARGV[(i-1)*3+2])
  if max >= 0 and v + add > max then return {i, v} end
end
local out = {0}
for i = 1, #KEYS do
  local after = redis.call('INCRBY', KEYS[i], ARGV[(i-1)*3+1])
  if redis.call('PTTL', KEYS[i]) < 0 then redis.call('PEXPIRE', KEYS[i], ARGV[(i-1)*3+3]) end
  out[#out+1] = after
end
return out
`)

// releaseScript takes a send back off its counters, never below zero.
var releaseScript = redis.NewScript(`
for i = 1, #KEYS do
  local v = tonumber(redis.call('GET', KEYS[i]) or '0')
  local back = tonumber(ARGV[i])
  if v > 0 then
    if back > v then back = v end
    redis.call('DECRBY', KEYS[i], back)
  end
end
return 0
`)

// Applied is the outcome of counting a send: Refused is the counter that
// stopped it (nil when counted), and Crossed the thresholds it crossed.
type Applied struct {
	Refused *domain.Counter
	Crossed []domain.Crossing
}

// Apply counts a send against all its counters, all or nothing.
func (s *LimitStore) Apply(ctx context.Context, counters []domain.Counter) (Applied, error) {
	if len(counters) == 0 {
		return Applied{}, nil
	}
	keys := make([]string, len(counters))
	args := make([]any, 0, 3*len(counters))
	for i, c := range counters {
		keys[i] = c.Key
		args = append(args, c.Add, c.Max, c.TTL.Milliseconds())
	}
	res, err := applyScript.Run(ctx, s.rdb.Client, keys, args...).Int64Slice()
	if err != nil {
		return Applied{}, fmt.Errorf("adapters: counting against limits: %w", err)
	}
	if res[0] != 0 {
		refused := counters[res[0]-1]
		return Applied{Refused: &refused}, nil
	}
	var out Applied
	for i, c := range counters {
		after := res[i+1]
		out.Crossed = append(out.Crossed, domain.Crossings(c, after-c.Add, after)...)
	}
	return out, nil
}

// Release takes a counted send back, when what followed the count (the
// hold, the outbox) failed.
func (s *LimitStore) Release(ctx context.Context, counters []domain.Counter) error {
	if len(counters) == 0 {
		return nil
	}
	keys := make([]string, len(counters))
	args := make([]any, len(counters))
	for i, c := range counters {
		keys[i], args[i] = c.Key, c.Add
	}
	if err := releaseScript.Run(ctx, s.rdb.Client, keys, args...).Err(); err != nil {
		return fmt.Errorf("adapters: releasing counted limits: %w", err)
	}
	return nil
}

// Current reads the counters' values now (0 for one not started), for
// the headroom a campaign has before it starts (task 7.11).
func (s *LimitStore) Current(ctx context.Context, counters []domain.Counter) ([]int64, error) {
	out := make([]int64, len(counters))
	if len(counters) == 0 {
		return out, nil
	}
	keys := make([]string, len(counters))
	for i, c := range counters {
		keys[i] = c.Key
	}
	vals, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("adapters: reading limit counters: %w", err)
	}
	for i, v := range vals {
		str, ok := v.(string)
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("adapters: counter %s holds %q", keys[i], str)
		}
		out[i] = n
	}
	return out, nil
}
