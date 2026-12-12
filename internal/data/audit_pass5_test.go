package data

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestTruncateValidUTF8BytesPreservesUTF8(t *testing.T) {
	longChinese := strings.Repeat("错", 500) // 1500 bytes
	out := truncateValidUTF8Bytes(longChinese, 1024)
	if len(out) > 1024 || !utf8.ValidString(out) {
		t.Fatalf("truncateValidUTF8Bytes produced len=%d valid=%v", len(out), utf8.ValidString(out))
	}
}

func TestRunEventBusCloseExitsWithoutLeakingConnection(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	bus := NewRunEventBus(client)
	// Wait briefly for subscribeLoop to establish PSubscribe while miniredis stays open.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bus.mu.Lock()
		active := bus.activePubSub != nil
		bus.mu.Unlock()
		if active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	bus.Close()
	bus.mu.Lock()
	activeAfter := bus.activePubSub
	bus.mu.Unlock()
	if activeAfter != nil {
		t.Fatal("activePubSub must be cleared on Close()")
	}
}

func TestHotMessageColdCacheAppendDoesNotRegressNewest(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	store, err := NewHotMessageStore(client, 20, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	userID, sessionID := uuid.New(), uuid.New()
	t1 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Second)
	m1 := biz.Message{ID: uuid.New(), SessionID: sessionID, UserID: userID, Role: biz.MessageUser, Content: "first", CreatedAt: t1}
	m2 := biz.Message{ID: uuid.New(), SessionID: sessionID, UserID: userID, Role: biz.MessageUser, Content: "second", CreatedAt: t2}

	// Out-of-order concurrent appends on a cold cache: m2 arrives first, then m1.
	if err := store.Append(context.Background(), userID, sessionID, m2); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(context.Background(), userID, sessionID, m1); err != nil {
		t.Fatal(err)
	}

	// A stale PG snapshot containing only [m1] must NOT be accepted into cache because newest is still m2.
	if err := store.Save(context.Background(), userID, sessionID, []biz.Message{m1}); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := store.Load(context.Background(), userID, sessionID); err != nil || hit {
		t.Fatalf("stale snapshot must not poison cold cache: hit=%v err=%v", hit, err)
	}
}
