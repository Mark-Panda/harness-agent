package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

func TestRedactRawErrorRedactsBeforeTruncation(t *testing.T) {
	apiKey := "sk-secret-boundary-key-1234567890"
	client, err := NewClient("https://api.example.com/v1", apiKey, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 让密钥正好跨过 512 字节截断边界。
	raw := []byte(strings.Repeat("x", 505) + apiKey + " trailing")
	got := client.redactRawError(raw, nil)
	if strings.Contains(got, "sk-secret") {
		t.Fatalf("API key prefix leaked across truncation boundary: %q", got)
	}
}

func TestRetryAfterLargeSecondsAndHTTPDate(t *testing.T) {
	if got := RetryAfter("600", 0); got != 300*time.Second {
		t.Fatalf("RetryAfter(600, 0) = %v, want 300s", got)
	}
	future := time.Now().UTC().Add(45 * time.Second).Format(http.TimeFormat)
	if got := RetryAfter(future, 0); got < 30*time.Second || got > 50*time.Second {
		t.Fatalf("RetryAfter(HTTP-Date) = %v, want ~45s", got)
	}
	farFuture := time.Now().UTC().Add(2 * time.Hour).Format(http.TimeFormat)
	if got := RetryAfter(farFuture, 0); got != 300*time.Second {
		t.Fatalf("RetryAfter(far HTTP-Date, 0) = %v, want 300s", got)
	}
}

func TestRouterSwitchesImmediatelyOnLargeRetryAfter(t *testing.T) {
	rateLimited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rateLimited.Close()

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"content":"switched"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	}))
	defer healthy.Close()

	router, err := NewRouter([]Candidate{
		{Priority: 1, Ref: ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "a", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: rateLimited.URL, APIKey: "k1"},
		{Priority: 2, Ref: ModelRef{ProviderID: "p2", ModelID: "m2", RemoteModelName: "b", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: healthy.URL, APIKey: "k2"},
	}, nil, RouterConfig{MaxAttemptsPerModel: 3, MaxAttemptsPerRun: 5, MaxSwitchesPerRun: 2, MaxRetryAfter: 30 * time.Second, BackoffBase: time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := router.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "hi"}}, nil)
	if err != nil || res.Content != "switched" {
		t.Fatalf("Complete() = %+v, %v", res, err)
	}
}

func TestDecodeStreamZeroOutputErrorKeepsInputTokensZero(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"busy\"}}\n\n")
	}))
	defer server.Close()

	client, err := NewClient(server.URL, "k", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.ChatStream(context.Background(), ChatRequest{
		Model:    ModelRef{ProviderID: "p", ModelID: "m", RemoteModelName: "r"},
		Messages: []ChatMessage{{Role: "user", Content: "hello world"}},
	}, func(string) {})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if resp.InputTokens != 0 || resp.OutputTokens != 0 {
		t.Fatalf("zero-output stream error backfilled tokens: %+v", resp)
	}
}

func TestClassifyErrorContentFilteredAndBlockedModelAddresses(t *testing.T) {
	if got := ClassifyError(react.ErrContentFiltered); got != "content_filtered" {
		t.Fatalf("ClassifyError(ErrContentFiltered) = %q, want content_filtered", got)
	}
	for _, ip := range []string{"169.254.169.254", "100.100.100.200", "fd00:ec2::254", "0.0.0.0"} {
		if !blockedModelAddress(net.ParseIP(ip)) {
			t.Fatalf("expected %s to be blocked", ip)
		}
	}
	if !isBlockedModelHostname("metadata.google.internal") {
		t.Fatal("expected metadata.google.internal to be blocked")
	}
	// 整型 JSON error.code 不得导致解码失败。
	if got := classifyStatusErrorBody(http.StatusBadRequest, []byte(`{"error":{"code":400,"message":"maximum context length exceeded"}}`)); !errors.Is(got, ErrContextExceeded) {
		t.Fatalf("numeric error.code class = %v, want ErrContextExceeded", got)
	}
	// role=tool 空内容必须序列化出显式 content 字段并保留 name。
	encoded, err := json.Marshal(ChatMessage{Role: "tool", Name: "fs_read_file", ToolCallID: "call-1", Content: ""})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"content":""`) || !strings.Contains(string(encoded), `"name":"fs_read_file"`) {
		t.Fatalf("marshaled tool message = %s", encoded)
	}
}

func TestRouterCloneForSubagentIsolatesAttempts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	}))
	defer srv.Close()

	parent, err := NewRouter([]Candidate{
		{Priority: 1, Ref: ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "r1", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: srv.URL, APIKey: "k"},
	}, nil, RouterConfig{MaxAttemptsPerRun: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	child := parent.CloneForSubagent(5)
	for i := 0; i < 3; i++ {
		if _, err := child.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "q"}}, nil); err != nil {
			t.Fatalf("child call %d failed: %v", i, err)
		}
	}
	// 子代理消耗的尝试次数不得扣减父 Router 配额。
	if _, err := parent.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "p"}}, nil); err != nil {
		t.Fatalf("parent call should still have attempt budget: %v", err)
	}
}
