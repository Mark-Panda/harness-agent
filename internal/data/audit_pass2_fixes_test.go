package data_test

import (
	"context"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/internal/data"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// TestHotMessageSaveIfVersionRejectsStaleAfterInvalidateAndRecoversAfterSoftDelete 验证：
// 1) Invalidate 递增 version 后，持有旧版本的并发 PG 快照会被 SaveIfVersion 拒绝；
// 2) Invalidate 清空失效 newest 后，新快照立即写入成功，不再发生 24 小时缓存穿透。
func TestHotMessageSaveIfVersionRejectsStaleAfterInvalidateAndRecoversAfterSoftDelete(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store, err := data.NewHotMessageStore(client, 10, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	userID, sessionID := uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	m1 := biz.Message{ID: uuid.New(), UserID: userID, SessionID: sessionID, Role: biz.MessageUser, Content: "hi", CreatedAt: now}
	m2 := biz.Message{ID: uuid.New(), UserID: userID, SessionID: sessionID, Role: biz.MessageAssistant, Content: "ok", CreatedAt: now.Add(time.Second)}

	if err := store.Save(ctx, userID, sessionID, []biz.Message{m1, m2}); err != nil {
		t.Fatal(err)
	}
	staleVer, err := store.SnapshotVersion(ctx, userID, sessionID)
	if err != nil || staleVer <= 0 {
		t.Fatalf("SnapshotVersion = (%d, %v)", staleVer, err)
	}
	// 模拟并发飞书写入或 DeleteSession 触发 Invalidate。
	if err := store.Invalidate(ctx, userID, sessionID); err != nil {
		t.Fatal(err)
	}
	// 旧快照持有 staleVer，必须被拒绝，不能把已过时或已删会话写回缓存。
	if err := store.SaveIfVersion(ctx, userID, sessionID, staleVer, []biz.Message{m1, m2}); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := store.Load(ctx, userID, sessionID); err != nil || hit {
		t.Fatalf("stale SaveIfVersion resurrected invalidated cache: hit=%v err=%v", hit, err)
	}
	// 模拟 m2 被软删：新一轮读取拿到新 version 后，仅包含 [m1] 的 PG 快照必须能成功重建缓存（无 24h 穿透）。
	freshVer, err := store.SnapshotVersion(ctx, userID, sessionID)
	if err != nil || freshVer <= staleVer {
		t.Fatalf("freshVer=%d staleVer=%d err=%v", freshVer, staleVer, err)
	}
	if err := store.SaveIfVersion(ctx, userID, sessionID, freshVer, []biz.Message{m1}); err != nil {
		t.Fatal(err)
	}
	got, hit, err := store.Load(ctx, userID, sessionID)
	if err != nil || !hit || len(got) != 1 || got[0].ID != m1.ID {
		t.Fatalf("Load after soft-delete rebuild = (%+v, hit=%v, err=%v)", got, hit, err)
	}
}

// TestRouteHealthCanAllowDoesNotConsumeHalfOpenProbeToken 验证只读 CanAllow 不抢占半开探测令牌，
// 紧随其后的真实 Allow 仍可获得唯一探测名额。
func TestRouteHealthCanAllowDoesNotConsumeHalfOpenProbeToken(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store, err := data.NewRouteHealthStore(client, 2, 30*time.Second, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_ = store.RecordFailure(ctx, "p1", "m1")
	_ = store.RecordFailure(ctx, "p1", "m1")
	if can, err := store.CanAllow(ctx, "p1", "m1"); err != nil || can {
		t.Fatalf("while open CanAllow = (%v, %v), want false", can, err)
	}
	srv.FastForward(10 * time.Second)
	// 多次 CanAllow 都应返回 true 且不消费半开名额。
	for i := 0; i < 3; i++ {
		if can, err := store.CanAllow(ctx, "p1", "m1"); err != nil || !can {
			t.Fatalf("half-open CanAllow #%d = (%v, %v), want true", i, can, err)
		}
	}
	// 随后的真实 Allow 必须成功获取唯一半开名额，第二次 Allow 被拒。
	if first, err := store.Allow(ctx, "p1", "m1"); err != nil || !first {
		t.Fatalf("first Allow after CanAllow = (%v, %v), want true", first, err)
	}
	if second, err := store.Allow(ctx, "p1", "m1"); err != nil || second {
		t.Fatalf("second Allow = (%v, %v), want false", second, err)
	}
}

// TestRunEventBusCloseWaitsForLoopsBeforeClientClose 验证 Close 等待后台协程完全退出，
// 紧随其后关闭 Redis 客户端不会触发竞态或泄漏。
func TestRunEventBusCloseWaitsForLoopsBeforeClientClose(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	bus := data.NewRunEventBus(client)
	runID := uuid.New()
	_, unsub := bus.Subscribe(runID)
	defer unsub()
	for i := 0; i < 20; i++ {
		bus.Publish(context.Background(), runID)
	}
	bus.Close()
	if err := client.Close(); err != nil {
		t.Fatalf("redis Close after bus.Close: %v", err)
	}
}
