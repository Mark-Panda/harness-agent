package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestClientCacheInvalidateAllAndFailureGuard 验证 InvalidateAll 清理条目且并发失败不误删新条目。
func TestClientCacheInvalidateAllAndFailureGuard(t *testing.T) {
	cache := NewClientCache(time.Minute)
	started := make(chan struct{})
	release := make(chan struct{})

	errCh := make(chan error, 1)
	go func() {
		_, _, err := cache.Get(context.Background(), "k1", func(context.Context) (*Client, error) {
			close(started)
			<-release
			return nil, errors.New("stale build failed")
		})
		errCh <- err
	}()

	<-started
	// 失效所有缓存后写入同 key 的新条目（模拟并发重建）。
	cache.InvalidateAll()
	fresh := &clientCacheEntry{client: &Client{}, tools: []Tool{{Name: "ok"}}, expires: time.Now().Add(time.Minute)}
	cache.mu.Lock()
	cache.entries["k1"] = fresh
	cache.mu.Unlock()

	close(release)
	if err := <-errCh; err == nil {
		t.Fatalf("expected stale build error")
	}

	cache.mu.Lock()
	got := cache.entries["k1"]
	cache.mu.Unlock()
	if got != fresh {
		t.Fatalf("stale goroutine deleted fresh cache entry")
	}

	cache.InvalidateAll()
	cache.mu.Lock()
	remaining := len(cache.entries)
	cache.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("InvalidateAll left %d entries", remaining)
	}
}

// TestRegistryCapsToolsPerServer 验证单个 MCP 服务暴露过多工具时会被限制在上限以内。
func TestRegistryCapsToolsPerServer(t *testing.T) {
	tools := make([]Tool, 150)
	for i := range tools {
		tools[i] = Tool{
			Name:        fmt.Sprintf("tool_%03d", i),
			Description: "desc",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}
	}
	reg := NewRegistry([]Server{{
		Name:       "huge",
		Client:     &Client{endpoint: "https://example.com/mcp"},
		Tools:      tools,
		ToolsKnown: true,
	}})
	if err := reg.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	if len(reg.List()) != 128 {
		t.Fatalf("tools len = %d, want 128 cap", len(reg.List()))
	}
}
