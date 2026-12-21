package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/einoext"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const defaultLoopGuardTTL = 24 * time.Hour

// RedisLoopGuardFactory 按 (user_id, session_id, run_id) 构造基于 Redis 的工具调用去重存储。
type RedisLoopGuardFactory struct {
	client *redis.Client
	ttl    time.Duration
}

// NewRedisLoopGuardFactory 创建 Redis 工具循环守卫工厂；client 为空时退化为单进程内存模式。
func NewRedisLoopGuardFactory(client *redis.Client, ttl time.Duration) *RedisLoopGuardFactory {
	if client == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = defaultLoopGuardTTL
	}
	return &RedisLoopGuardFactory{client: client, ttl: ttl}
}

// ForRun 返回绑定到指定用户、会话与 Run 的循环守卫存储；Key 严格包含 user_id 与 session_id 维度。
func (f *RedisLoopGuardFactory) ForRun(userID, sessionID, runID uuid.UUID) einoext.LoopGuardStore {
	if f == nil || f.client == nil || userID == uuid.Nil || sessionID == uuid.Nil || runID == uuid.Nil {
		return nil
	}
	return &redisLoopGuardStore{
		client: f.client,
		key:    fmt.Sprintf("session:%s:%s:loop_guard:%s", userID.String(), sessionID.String(), runID.String()),
		ttl:    f.ttl,
	}
}

// ForRunStall 返回绑定到同一用户、会话与 Run 的停滞守卫存储；
// 复用 loop_guard:* 键前缀，在会话删除与账号注销时与循环守卫一起自动清理。
func (f *RedisLoopGuardFactory) ForRunStall(userID, sessionID, runID uuid.UUID) einoext.StallGuardStore {
	if f == nil || f.client == nil || userID == uuid.Nil || sessionID == uuid.Nil || runID == uuid.Nil {
		return nil
	}
	return &redisStallGuardStore{
		client: f.client,
		key:    fmt.Sprintf("session:%s:%s:loop_guard:%s:stall", userID.String(), sessionID.String(), runID.String()),
		ttl:    f.ttl,
	}
}

// DeleteSession 清理指定用户与会话下的全部 loop_guard Redis 键（使用 SCAN 避免阻塞 Redis）。
func (f *RedisLoopGuardFactory) DeleteSession(ctx context.Context, userID, sessionID uuid.UUID) error {
	if f == nil || f.client == nil || userID == uuid.Nil || sessionID == uuid.Nil {
		return nil
	}
	return f.deleteByPattern(ctx, fmt.Sprintf("session:%s:%s:loop_guard:*", userID.String(), sessionID.String()))
}

// DeleteUser 清理指定用户在所有会话下的全部 loop_guard Redis 键（账号注销时调用）。
func (f *RedisLoopGuardFactory) DeleteUser(ctx context.Context, userID uuid.UUID) error {
	if f == nil || f.client == nil || userID == uuid.Nil {
		return nil
	}
	return f.deleteByPattern(ctx, fmt.Sprintf("session:%s:*:loop_guard:*", userID.String()))
}

func (f *RedisLoopGuardFactory) deleteByPattern(ctx context.Context, pattern string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var cursor uint64
	for {
		keys, next, err := f.client.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := f.client.Unlink(ctx, keys...).Err(); err != nil {
				return err
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}

type redisLoopGuardStore struct {
	client *redis.Client
	key    string
	ttl    time.Duration
}

func (s *redisLoopGuardStore) Load(ctx context.Context) (einoext.LoopGuardSnapshot, bool, error) {
	if s == nil || s.client == nil {
		return einoext.LoopGuardSnapshot{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := s.client.Get(ctx, s.key).Bytes()
	if errors.Is(err, redis.Nil) {
		return einoext.LoopGuardSnapshot{}, false, nil
	}
	if err != nil {
		return einoext.LoopGuardSnapshot{}, false, err
	}
	var snapshot einoext.LoopGuardSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return einoext.LoopGuardSnapshot{}, false, err
	}
	return snapshot, true, nil
}

func (s *redisLoopGuardStore) Save(ctx context.Context, snapshot einoext.LoopGuardSnapshot) error {
	if s == nil || s.client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	return s.client.Set(ctx, s.key, encoded, s.ttl).Err()
}

type redisStallGuardStore struct {
	client *redis.Client
	key    string
	ttl    time.Duration
}

func (s *redisStallGuardStore) Load(ctx context.Context) (einoext.StallGuardSnapshot, bool, error) {
	if s == nil || s.client == nil {
		return einoext.StallGuardSnapshot{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := s.client.Get(ctx, s.key).Bytes()
	if errors.Is(err, redis.Nil) {
		return einoext.StallGuardSnapshot{}, false, nil
	}
	if err != nil {
		return einoext.StallGuardSnapshot{}, false, err
	}
	var snapshot einoext.StallGuardSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return einoext.StallGuardSnapshot{}, false, err
	}
	return snapshot, true, nil
}

func (s *redisStallGuardStore) Save(ctx context.Context, snapshot einoext.StallGuardSnapshot) error {
	if s == nil || s.client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	return s.client.Set(ctx, s.key, encoded, s.ttl).Err()
}
