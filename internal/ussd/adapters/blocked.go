package adapters

import (
	"context"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
)

// BlockedCodes are the codes whose running sessions end at their next
// step (task 11.6): suspended, or released.
type BlockedCodes interface {
	Block(ctx context.Context, code uuid.UUID) error
	Unblock(ctx context.Context, code uuid.UUID) error
	Blocked(ctx context.Context, code uuid.UUID) (bool, error)
	// Replace sets the whole set, from the database (the reconcile).
	Replace(ctx context.Context, codes []uuid.UUID) error
}

// RedisBlockedCodes is BlockedCodes in VASPRO's own Redis.
type RedisBlockedCodes struct{ c *cache.Cache }

var _ BlockedCodes = (*RedisBlockedCodes)(nil)

// NewRedisBlockedCodes builds a RedisBlockedCodes.
func NewRedisBlockedCodes(c *cache.Cache) *RedisBlockedCodes { return &RedisBlockedCodes{c: c} }

// The set and the reconcile's scratch copy share a hash tag.
const (
	blockedKey     = "ussd:{blocked}"
	blockedNextKey = "ussd:{blocked}:next"
)

func (r *RedisBlockedCodes) Block(ctx context.Context, code uuid.UUID) error {
	return r.c.SAdd(ctx, blockedKey, code.String()).Err()
}

func (r *RedisBlockedCodes) Unblock(ctx context.Context, code uuid.UUID) error {
	return r.c.SRem(ctx, blockedKey, code.String()).Err()
}

func (r *RedisBlockedCodes) Blocked(ctx context.Context, code uuid.UUID) (bool, error) {
	return r.c.SIsMember(ctx, blockedKey, code.String()).Result()
}

// Replace builds the new set aside and renames it over the old one in a
// transaction, so a step never sees it half built; none clears it.
func (r *RedisBlockedCodes) Replace(ctx context.Context, codes []uuid.UUID) error {
	if len(codes) == 0 {
		return r.c.Del(ctx, blockedKey).Err()
	}
	members := make([]any, len(codes))
	for i, c := range codes {
		members[i] = c.String()
	}
	_, err := r.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, blockedNextKey)
		p.SAdd(ctx, blockedNextKey, members...)
		p.Rename(ctx, blockedNextKey, blockedKey)
		return nil
	})
	return err
}
