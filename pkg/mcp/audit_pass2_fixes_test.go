package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// TestCallToolWithMetaSessionResetRaceRetriesOn404 验证并发重置会话时不会发出空 Mcp-Session-Id，
// 收到 404 后自动映射为 ErrSessionExpired 并重新握手重试成功。
func TestCallToolWithMetaSessionResetRaceRetriesOn404(t *testing.T) {
	var (
		initCount atomic.Int32
		callCount atomic.Int32
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			if n == 1 {
				w.Header().Set("Mcp-Session-Id", "sess-1")
			} else {
				w.Header().Set("Mcp-Session-Id", "sess-2")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": defaultMCPProtocolVersion}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			callCount.Add(1)
			sess := r.Header.Get("Mcp-Session-Id")
			if sess == "" {
				t.Errorf("tools/call sent empty Mcp-Session-Id")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if sess == "sess-1" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "recovered"}}},
			})
		}
	}))
	defer srv.Close()

	client, err := NewClientWithHeaders(srv.URL, nil, 5*time.Second, WithAllowPrivateEndpoints(true))
	if err != nil {
		t.Fatal(err)
	}
	client.http = srv.Client()

	if err := client.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 并发调用同时触发 sess-1 404 与 resetSessionIfMatch，所有协程都必须稳定重连并成功。
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, callErr := client.CallToolWithMeta(context.Background(), "demo", json.RawMessage(`{}`), nil)
			if callErr != nil || len(res.Content) == 0 || res.Content[0].Text != "recovered" {
				t.Errorf("CallToolWithMeta = (%+v, %v)", res, callErr)
			}
		}()
	}
	wg.Wait()
	if initCount.Load() < 2 || callCount.Load() < 4 {
		t.Fatalf("initCount=%d callCount=%d", initCount.Load(), callCount.Load())
	}
}

type panicRoundTripper struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (p *panicRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	if p.calls.Add(1) == 1 {
		close(p.started)
		<-p.release
		panic("transport boom")
	}
	return nil, context.Canceled
}

// TestInitializePanicReleasesWaiters 验证 Initialize 内部发生 panic 时 initCh 会通过 defer 关闭，不死锁等待协程。
func TestInitializePanicReleasesWaiters(t *testing.T) {
	rt := &panicRoundTripper{started: make(chan struct{}), release: make(chan struct{})}
	client := &Client{
		endpoint: "https://mcp.example.com",
		http:     &http.Client{Transport: rt},
	}

	panicDone := make(chan bool, 1)
	go func() {
		defer func() {
			panicDone <- recover() != nil
		}()
		_ = client.Initialize(context.Background())
	}()
	<-rt.started

	waiterCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	waiterDone := make(chan error, 1)
	go func() {
		// 等待方先进入 <-waitCh，随后唤醒后二次调用收到 context.Canceled 立即返回（绝不死锁）。
		waiterDone <- client.Initialize(waiterCtx)
	}()
	time.Sleep(20 * time.Millisecond)
	close(rt.release)

	if recovered := <-panicDone; !recovered {
		t.Fatal("expected panic in first Initialize")
	}
	select {
	case <-waiterDone:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter deadlocked after Initialize panic")
	}
}

func TestTruncatePreservesValidUTF8(t *testing.T) {
	got := truncate("你好世界", 5)
	if !utf8.ValidString(got) || got != "你" {
		t.Fatalf("truncate = %q (valid=%v), want 你", got, utf8.ValidString(got))
	}
}
