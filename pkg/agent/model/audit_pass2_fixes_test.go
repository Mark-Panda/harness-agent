package model

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

// TestRouterNonStickyNoToolCandidateFailsOverCleanly 验证 candidate[0](Tools=false) 失败时不空转，
// 正确排除候选 0 并切换到 candidate[1](Tools=true)。
func TestRouterNonStickyNoToolCandidateFailsOverCleanly(t *testing.T) {
	var hits0, hits1 atomic.Int32
	srv0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits0.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
	}))
	defer srv0.Close()
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits1.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"content":"fallback ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	}))
	defer srv1.Close()

	router, err := NewRouter([]Candidate{
		{Priority: 1, Ref: ModelRef{ProviderID: "p0", ModelID: "m0", RemoteModelName: "r0", ContextWindowTokens: 1_000_000, Tools: false}, BaseURL: srv0.URL, APIKey: "k0"},
		{Priority: 2, Ref: ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "r1", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: srv1.URL, APIKey: "k1"},
	}, nil, RouterConfig{MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 6, MaxSwitchesPerRun: 2}, nil,
		WithSleep(func(context.Context, time.Duration) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	res, err := router.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "hello"}}, nil)
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if res.Content != "fallback ok" || hits0.Load() != 1 || hits1.Load() != 1 {
		t.Fatalf("content=%q hits0=%d hits1=%d", res.Content, hits0.Load(), hits1.Load())
	}
}

type recordingObserver struct {
	mu       sync.Mutex
	started  []int
	finished []int
}

func (o *recordingObserver) AttemptStarted(_ context.Context, rec AttemptRecord) error {
	o.mu.Lock()
	o.started = append(o.started, rec.AttemptNo)
	o.mu.Unlock()
	return nil
}

func (o *recordingObserver) AttemptFinished(_ context.Context, rec AttemptRecord) error {
	o.mu.Lock()
	o.finished = append(o.finished, rec.AttemptNo)
	o.mu.Unlock()
	return nil
}

func (o *recordingObserver) ModelSwitched(context.Context, SwitchRecord) error { return nil }

// TestCloneForSubagentPreservesObserverAndUniqueAttemptSeq 验证子代理复用 AttemptObserver 且与父 Router 共享单调递增不冲突的 attemptNo。
func TestCloneForSubagentPreservesObserverAndUniqueAttemptSeq(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	}))
	defer srv.Close()

	obs := &recordingObserver{}
	parent, err := NewRouter([]Candidate{
		{Priority: 1, Ref: ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "r1", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: srv.URL, APIKey: "k"},
	}, nil, RouterConfig{InitialAttemptNo: 2, MaxAttemptsPerRun: 4}, obs)
	if err != nil {
		t.Fatal(err)
	}
	child := parent.CloneForSubagent(3)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := child.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "sub"}}, nil); err != nil {
				t.Errorf("child Complete: %v", err)
			}
		}()
	}
	if _, err := parent.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "main"}}, nil); err != nil {
		t.Fatalf("parent Complete: %v", err)
	}
	wg.Wait()

	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.started) != 3 || len(obs.finished) != 3 {
		t.Fatalf("expected 3 audited attempts, got started=%v finished=%v", obs.started, obs.finished)
	}
	seen := map[int]bool{}
	for _, n := range obs.started {
		if n <= 2 || seen[n] {
			t.Fatalf("duplicate or non-monotonic attemptNo %d in %v", n, obs.started)
		}
		seen[n] = true
	}
}

type singleProbeHalfOpenHealth struct {
	mu       sync.Mutex
	consumed bool
}

func (h *singleProbeHalfOpenHealth) CanAllow(_ context.Context, _, modelID string) (bool, error) {
	if modelID != "m1" {
		return true, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.consumed, nil
}

func (h *singleProbeHalfOpenHealth) Allow(_ context.Context, _, modelID string) (bool, error) {
	if modelID != "m1" {
		return true, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.consumed {
		return false, nil
	}
	h.consumed = true
	return true, nil
}

func (h *singleProbeHalfOpenHealth) RecordSuccess(context.Context, string, string) error { return nil }
func (h *singleProbeHalfOpenHealth) RecordFailure(context.Context, string, string) error { return nil }

// TestHasSwitchableLargerCandidateUsesReadOnlyProbe 验证 ErrContextExceeded 切向半开大窗口候选时不会双重消耗探测令牌。
func TestHasSwitchableLargerCandidateUsesReadOnlyProbe(t *testing.T) {
	srv0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`)
	}))
	defer srv0.Close()
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"content":"large window ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`)
	}))
	defer srv1.Close()

	health := &singleProbeHalfOpenHealth{}
	router, err := NewRouter([]Candidate{
		{Priority: 1, Ref: ModelRef{ProviderID: "p0", ModelID: "m0", RemoteModelName: "r0", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: srv0.URL, APIKey: "k0"},
		{Priority: 2, Ref: ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "r1", ContextWindowTokens: 2_000_000, Tools: true}, BaseURL: srv1.URL, APIKey: "k1"},
	}, health, RouterConfig{MaxSwitchesPerRun: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := router.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "big prompt"}}, nil)
	if err != nil || res.Content != "large window ok" {
		t.Fatalf("Complete = (%q, %v), want large window ok", res.Content, err)
	}
}

func TestRetryAfterOverflowAndSSRFErrorClass(t *testing.T) {
	if got := RetryAfter("10000000000", 0); got != 300*time.Second {
		t.Fatalf("RetryAfter huge int = %v, want 300s (must not overflow int64)", got)
	}
	if got := RetryAfter("10000000000", 15*time.Second); got != 15*time.Second {
		t.Fatalf("RetryAfter huge int with fallback = %v, want 15s", got)
	}

	client, err := NewClient("http://169.254.169.254/v1", "test-key", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, chatErr := client.Chat(context.Background(), ChatRequest{
		Model:    ModelRef{RemoteModelName: "m"},
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(chatErr, ErrPermanent) || errors.Is(chatErr, ErrRetryable) {
		t.Fatalf("Chat SSRF err = %v, want ErrPermanent (not ErrRetryable)", chatErr)
	}
	_, modelsErr := client.Models(context.Background())
	if !errors.Is(modelsErr, ErrPermanent) || errors.Is(modelsErr, ErrRetryable) {
		t.Fatalf("Models SSRF err = %v, want ErrPermanent (not ErrRetryable)", modelsErr)
	}
}
