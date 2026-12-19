package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestStreamDoesNotAbortActiveLongStreamPastTotalTimeout 验证持续吐 token 的流式响应超过单次 timeout 总时长不会被硬截断。
func TestStreamDoesNotAbortActiveLongStreamPastTotalTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		chunks := []string{"你", "好", "世", "界"}
		for _, ch := range chunks {
			time.Sleep(45 * time.Millisecond)
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", ch)
			flusher.Flush()
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer srv.Close()

	// 总流时长约 180ms > 100ms，但每帧间隔 45ms < 100ms，不应超时。
	client, err := NewClient(srv.URL, "sk-test", 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	resp, err := client.ChatStream(context.Background(), ChatRequest{
		Model:    ModelRef{RemoteModelName: "test-model"},
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, func(delta string) {
		got.WriteString(delta)
	})
	if err != nil {
		t.Fatalf("active long stream must not timeout, got err=%v", err)
	}
	if resp.Content != "你好世界" || got.String() != "你好世界" {
		t.Fatalf("content=%q deltas=%q", resp.Content, got.String())
	}
}

// TestStreamAbortsOnIdleTimeout 验证流式响应中途卡住超过空闲超时后返回 ErrRetryable。
func TestStreamAbortsOnIdleTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n")
		flusher.Flush()
		<-block
	}))
	defer srv.Close()
	defer close(block)

	client, err := NewClient(srv.URL, "sk-test", 80*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ChatStream(context.Background(), ChatRequest{
		Model:    ModelRef{RemoteModelName: "test-model"},
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if !errors.Is(err, ErrRetryable) {
		t.Fatalf("expected ErrRetryable on idle timeout, got %v", err)
	}
}
