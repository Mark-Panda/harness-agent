package einoext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/cloudwego/eino/schema"
)

type pass4ErrTool struct {
	name string
	err  error
}

func (t pass4ErrTool) Spec() react.ToolSpec {
	return react.ToolSpec{Name: t.name, Description: t.name}
}

func (t pass4ErrTool) RiskLevel() string { return "low" }

func (t pass4ErrTool) Invoke(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, t.err
}

type pass4EventCollector struct {
	mu     sync.Mutex
	events []string
}

func (c *pass4EventCollector) Emit(eventType string, _ map[string]any) {
	c.mu.Lock()
	c.events = append(c.events, eventType)
	c.mu.Unlock()
}

func (c *pass4EventCollector) NextMessageIndex() int { return 0 }

func (c *pass4EventCollector) NextStep() int { return 1 }

func (c *pass4EventCollector) has(eventType string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ev := range c.events {
		if ev == eventType {
			return true
		}
	}
	return false
}

func TestParallelToolErrorsPreservePersistenceErrorOverApproval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-approval\",\"function\":{\"name\":\"tool_approval\",\"arguments\":\"{}\"}},{\"index\":1,\"id\":\"call_persist\",\"function\":{\"name\":\"tool_persist\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: server.URL, APIKey: "sk-test",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 4,
		MaxSwitchesPerRun: 1, RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	persistenceSentinel := errors.New("tool_result_persistence_unknown")
	registry := testRegistry{tools: map[string]react.Tool{
		"tool_approval": pass4ErrTool{name: "tool_approval", err: react.ErrApprovalRequired},
		"tool_persist":  pass4ErrTool{name: "tool_persist", err: errors.Join(react.ErrToolInfrastructure, persistenceSentinel)},
	}}
	agent, err := NewReactAgent(context.Background(), ReactConfig{
		Router: router, Registry: registry, Emitter: &testEmitter{}, MaxSteps: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, runErr := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "run both"}})
	if !errors.Is(runErr, persistenceSentinel) {
		t.Fatalf("parallel tool Run() error = %v, must preserve persistence error alongside approval", runErr)
	}
	if !errors.Is(runErr, react.ErrApprovalRequired) {
		t.Fatalf("parallel tool Run() error = %v, should also retain approval error", runErr)
	}
}

func TestSummarizeEmitsStepFailedOnValidationError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"req-sum","choices":[{"message":{"role":"assistant","content":"truncated"},"finish_reason":"length"}]}`))
	}))
	defer server.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096,
		},
		BaseURL: server.URL, APIKey: "sk-test",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 2,
		MaxSwitchesPerRun: 1, RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	collector := &pass4EventCollector{}
	cm := NewChatModel(router, collector, 1, 0, 0)
	cm.SeedUsage(1, 0, 0, 0) // already at step limit -> triggers summarize()

	_, err = cm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if !errors.Is(err, react.ErrStepLimit) {
		t.Fatalf("summarize length finish error = %v, want ErrStepLimit", err)
	}
	if !collector.has("step.failed") || collector.has("step.completed") {
		t.Fatalf("events = %v, want step.failed and no step.completed", collector.events)
	}
}
