package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

// RedisFollowClientInFlightKVStore 使用 Redis 短 TTL 存储跟随客户端协议链路的在途与待核对记录。
type RedisFollowClientInFlightKVStore struct {
	rdb *redis.Client
}

func NewRedisFollowClientInFlightKVStore(rdb *redis.Client) *RedisFollowClientInFlightKVStore {
	return &RedisFollowClientInFlightKVStore{rdb: rdb}
}

func (s *RedisFollowClientInFlightKVStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if s == nil || s.rdb == nil {
		return errors.New("redis client unavailable")
	}
	return s.rdb.Set(ctx, key, value, ttl).Err()
}

func (s *RedisFollowClientInFlightKVStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if s == nil || s.rdb == nil {
		return nil, false, errors.New("redis client unavailable")
	}
	data, err := s.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *RedisFollowClientInFlightKVStore) Delete(ctx context.Context, key string) error {
	if s == nil || s.rdb == nil {
		return errors.New("redis client unavailable")
	}
	return s.rdb.Del(ctx, key).Err()
}

func (s *RedisFollowClientInFlightKVStore) ListPrefix(ctx context.Context, prefix string) (map[string][]byte, error) {
	if s == nil || s.rdb == nil {
		return nil, errors.New("redis client unavailable")
	}
	out := make(map[string][]byte)
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, prefix+"*", 100).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			val, err := s.rdb.Get(ctx, k).Bytes()
			if errors.Is(err, redis.Nil) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out[k] = val
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

var _ service.FollowClientInFlightKVStore = (*RedisFollowClientInFlightKVStore)(nil)
