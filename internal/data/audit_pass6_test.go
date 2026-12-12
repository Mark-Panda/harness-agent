package data

import (
	"context"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestHotMessageWarmCacheOutOfOrderAppendDoesNotRegressNewest(t *testing.T) {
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
	t3 := t1.Add(2 * time.Second)
	m1 := biz.Message{ID: uuid.New(), SessionID: sessionID, UserID: userID, Role: biz.MessageUser, Content: "m1", CreatedAt: t1}
	mOld := biz.Message{ID: uuid.New(), SessionID: sessionID, UserID: userID, Role: biz.MessageUser, Content: "m_old", CreatedAt: t2}
	m2 := biz.Message{ID: uuid.New(), SessionID: sessionID, UserID: userID, Role: biz.MessageUser, Content: "m2", CreatedAt: t3}

	// Warm cache contains [m1(t=1), m2(t=3)].
	if err := store.Save(context.Background(), userID, sessionID, []biz.Message{m1, m2}); err != nil {
		t.Fatal(err)
	}
	// Delayed out-of-order mOld(t=2) arrives on warm cache.
	if err := store.Append(context.Background(), userID, sessionID, mOld); err != nil {
		t.Fatal(err)
	}
	// A stale PG snapshot [m1, mOld] (missing m2) MUST be rejected because metadata.newest is still m2.
	if err := store.Save(context.Background(), userID, sessionID, []biz.Message{m1, mOld}); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := store.Load(context.Background(), userID, sessionID); err != nil || hit {
		t.Fatalf("warm cache must not accept stale snapshot omitting m2: hit=%v err=%v", hit, err)
	}
}
