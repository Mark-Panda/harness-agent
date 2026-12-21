package einoext

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/cloudwego/eino/schema"
)

type pass2StubTool struct {
	spec   react.ToolSpec
	invoke func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

func (t pass2StubTool) Spec() react.ToolSpec { return t.spec }
func (t pass2StubTool) RiskLevel() string    { return "low" }
func (t pass2StubTool) Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return t.invoke(ctx, args)
}

type pass2StubRegistry struct {
	tools map[string]react.Tool
}

func (r pass2StubRegistry) Lookup(name string) (react.Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

func (r pass2StubRegistry) List() []react.ToolSpec {
	out := make([]react.ToolSpec, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t.Spec())
	}
	return out
}

// TestReactAgentCompactionUsesMessageModifierWithoutDoubleSlicingOrAnchorDuplication
// 验证 MessageModifier 不会覆写 Eino state.Messages：
// 1) L2 压缩后新增的工具结果在后续轮次不会被二次切片丢弃；
// 2) <task_checklist> 与 <compacted_progress> 锚点每轮只出现一次，绝不随步数线性膨胀。
func TestReactAgentCompactionUsesMessageModifierWithoutDoubleSlicingOrAnchorDuplication(t *testing.T) {
	var (
		mu       sync.Mutex
		requests [][]map[string]any
		turn     atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		requests = append(requests, req.Messages)
		mu.Unlock()

		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"content":"","tool_calls":[{"id":"tc-1","type":"function","function":{"name":"echo","arguments":"{\"v\":\"step1\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		case 2:
			_, _ = io.WriteString(w, `{"id":"2","choices":[{"message":{"content":"","tool_calls":[{"id":"tc-2","type":"function","function":{"name":"echo","arguments":"{\"v\":\"step2\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		case 3:
			_, _ = io.WriteString(w, `{"id":"3","choices":[{"message":{"content":"","tool_calls":[{"id":"tc-3","type":"function","function":{"name":"echo","arguments":"{\"v\":\"step3\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"4","choices":[{"message":{"content":"all done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		}
	}))
	defer srv.Close()

	router, err := model.NewRouter([]model.Candidate{
		{Priority: 1, Ref: model.ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "r1", ContextWindowTokens: 1_000_000, Tools: true}, BaseURL: srv.URL, APIKey: "k"},
	}, nil, model.RouterConfig{MaxAttemptsPerRun: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}

	reg := pass2StubRegistry{
		tools: map[string]react.Tool{
			"echo": pass2StubTool{
				spec: react.ToolSpec{Name: "echo", Description: "echo"},
				invoke: func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
					return json.RawMessage(`{"ok":true,"payload":"` + strings.Repeat("x", 900) + `","arg":` + string(args) + `}`), nil
				},
			},
		},
	}

	compactCalls := 0
	compactor := NewInRunCompactor(CompactionConfig{
		Enabled:            true,
		ContextBudget:      400,
		ThresholdRatio:     0.6,
		KeepRecentMessages: 2,
		MaxCompactions:     5,
		Compact: func(_ context.Context, _ string, _ []react.Message) (string, error) {
			compactCalls++
			return "concise summary", nil
		},
		AnchorMessages: func() []react.Message {
			return []react.Message{{Role: react.RoleSystem, Content: "<task_checklist>\n1. item\n</task_checklist>"}}
		},
	})

	agent, err := NewReactAgent(context.Background(), ReactConfig{
		Router:    router,
		Registry:  reg,
		MaxSteps:  8,
		Compactor: compactor,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := agent.Run(context.Background(), []react.Message{
		{Role: react.RoleSystem, Content: "base system prompt"},
		{Role: react.RoleUser, Content: "run multi-step task"},
	})
	if err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}
	if strings.TrimSpace(res.Content) != "all done" {
		t.Fatalf("unexpected content: %q", res.Content)
	}
	if compactCalls == 0 {
		t.Fatal("expected L2 compaction to trigger at least once")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 4 {
		t.Fatalf("expected 4 model turns, got %d", len(requests))
	}
	// 检查每一轮请求：锚点绝不能重复出现，且最后一轮必须包含最新工具 tc-3 的结果。
	for idx, msgs := range requests {
		checklistCount := 0
		summaryCount := 0
		for _, m := range msgs {
			content, _ := m["content"].(string)
			if strings.Contains(content, "<task_checklist>") {
				checklistCount++
			}
			if strings.Contains(content, "<compacted_progress>") {
				summaryCount++
			}
		}
		if checklistCount != 1 {
			t.Fatalf("turn %d: checklistCount = %d, want 1", idx+1, checklistCount)
		}
		if summaryCount > 1 {
			t.Fatalf("turn %d: summaryCount = %d, want <= 1", idx+1, summaryCount)
		}
	}
	lastMsgs := requests[len(requests)-1]
	foundStep3 := false
	for _, m := range lastMsgs {
		content, _ := m["content"].(string)
		if m["role"] == "tool" && strings.Contains(content, `"step3"`) {
			foundStep3 = true
		}
	}
	if !foundStep3 {
		t.Fatalf("final turn missing latest tool result step3 (double-slicing regression): %+v", lastMsgs)
	}
}

func TestInRunCompactorFailureCooldownPreventsPerStepRetryStorm(t *testing.T) {
	calls := 0
	compactor := NewInRunCompactor(CompactionConfig{
		Enabled:            true,
		ContextBudget:      200,
		ThresholdRatio:     0.5,
		KeepRecentMessages: 2,
		Compact: func(_ context.Context, _ string, _ []react.Message) (string, error) {
			calls++
			return "", errors.New("temporary llm error")
		},
	})
	msgs := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage(strings.Repeat("a", 400)),
		schema.AssistantMessage(strings.Repeat("b", 400), nil),
		schema.UserMessage("follow up 1"),
		schema.AssistantMessage("ack 1", nil),
	}
	_ = compactor.Rewrite(context.Background(), msgs)
	if calls != 1 {
		t.Fatalf("calls after first attempt = %d, want 1", calls)
	}
	// 相同或仅新增 1 条消息时命中失败冷却，不得重复调用 Compact。
	_ = compactor.Rewrite(context.Background(), msgs)
	_ = compactor.Rewrite(context.Background(), append(msgs, schema.UserMessage("one more")))
	if calls != 1 {
		t.Fatalf("calls during cooldown = %d, want 1", calls)
	}
	// 新增 >= 2 条消息后冷却结束，允许再次尝试。
	_ = compactor.Rewrite(context.Background(), append(msgs, schema.UserMessage("m1"), schema.AssistantMessage("m2", nil)))
	if calls != 2 {
		t.Fatalf("calls after cooldown = %d, want 2", calls)
	}
}

func TestStallGuardDetectsOversizedFailedJSONBeforeTruncation(t *testing.T) {
	// 构造 > 64 KiB 且 exit_code=1 的工具输出；截断后将不再是合法 JSON，但 StallGuard 必须仍能识别失败。
	bigFailedJSON := `{"status":"failed","exit_code":1,"output":"` + strings.Repeat("e", 70*1024) + `"}`
	if len(bigFailedJSON) <= maximumToolOutputBytes {
		t.Fatal("test fixture must exceed maximumToolOutputBytes")
	}
	tool := &Tool{
		inner: pass2StubTool{
			spec: react.ToolSpec{Name: "shell_exec"},
			invoke: func(_ context.Context, _ json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(bigFailedJSON), nil
			},
		},
	}
	sg := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 2, StopSteps: 1})
	ctx := WithStallGuard(context.Background(), sg)

	for i := 0; i < 2; i++ {
		_, _, _ = sg.OnBeforeModelCallContext(ctx)
		out, err := tool.InvokableRun(ctx, `{"command":"false"}`)
		if err != nil {
			t.Fatalf("run %d failed: %v", i, err)
		}
		if json.Valid([]byte(out)) {
			t.Fatal("expected truncated model output to be non-JSON")
		}
	}
	warn, shouldStop, stalled := sg.OnBeforeModelCallContext(ctx)
	if warn == "" || shouldStop || stalled != 2 {
		t.Fatalf("OnBeforeModelCallContext = (%q, %v, %d), want warning with stalled=2", warn, shouldStop, stalled)
	}
}
