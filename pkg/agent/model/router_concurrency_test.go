package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

type concurrentTestObserver struct {
	mu       sync.Mutex
	started  map[int]bool
	finished map[int]bool
}

func (o *concurrentTestObserver) AttemptStarted(_ context.Context, record AttemptRecord) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.started[record.AttemptNo] {
		return ErrAttemptLimit
	}
	o.started[record.AttemptNo] = true
	return nil
}

func (o *concurrentTestObserver) AttemptFinished(_ context.Context, record AttemptRecord) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.finished[record.AttemptNo] = true
	return nil
}

func (o *concurrentTestObserver) ModelSwitched(context.Context, SwitchRecord) error { return nil }

// TestRouterConcurrentCompleteAndMaxOutputTokens 验证并发子代理共用同一 Router 时无数据竞争、AttemptNo 严格唯一，
// 且 WithMaxOutputTokens 可按请求收紧单次 max_tokens（如上下文压缩调用）。
func TestRouterConcurrentCompleteAndMaxOutputTokens(t *testing.T) {
	var bodyMu sync.Mutex
	var seenMaxTokens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		bodyMu.Lock()
		seenMaxTokens = append(seenMaxTokens, req.MaxTokens)
		bodyMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp-conc",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
		})
	}))
	defer srv.Close()

	obs := &concurrentTestObserver{started: map[int]bool{}, finished: map[int]bool{}}
	router, err := NewRouter([]Candidate{{
		Priority: 1,
		Ref: ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 16384, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "sk-test",
	}}, nil, RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 20, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, obs)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			if idx%2 == 0 {
				ctx = WithMaxOutputTokens(ctx, 2048)
			}
			_, callErr := router.Complete(ctx, []react.Message{{Role: react.RoleUser, Content: "ping"}}, nil)
			if callErr != nil {
				errs <- callErr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		t.Fatalf("concurrent Complete failed: %v", callErr)
	}
	if len(obs.started) != workers || len(obs.finished) != workers {
		t.Fatalf("started=%d finished=%d, want %d unique attempts", len(obs.started), len(obs.finished), workers)
	}
	capped := 0
	for _, mt := range seenMaxTokens {
		if mt == 2048 {
			capped++
		}
	}
	if capped != workers/2 {
		t.Fatalf("expected %d requests capped to max_tokens=2048, got %d (%v)", workers/2, capped, seenMaxTokens)
	}
}
