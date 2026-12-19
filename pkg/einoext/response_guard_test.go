package einoext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

// newGuardTestAgent 构造指向固定响应服务器的 ReAct Agent。
func newGuardTestAgent(t *testing.T, handler http.HandlerFunc, registry react.Registry) *ReactAgent {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	router, err := model.NewRouter([]model.Candidate{{
		Ref: model.ModelRef{
			ProviderID: "provider", ModelID: "model", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: server.URL, APIKey: "test-key",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 8,
		MaxSwitchesPerRun: 1, RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewReactAgent(context.Background(), ReactConfig{
		Router: router, Registry: registry, Emitter: &testEmitter{}, MaxSteps: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	return agent
}

// TestReactAgentRejectsEmptyResponse 验证空正文且无工具调用时不会被当作成功。
func TestReactAgentRejectsEmptyResponse(t *testing.T) {
	agent := newGuardTestAgent(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`)
	}, testRegistry{})
	_, err := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "test"}})
	if !errors.Is(err, react.ErrEmptyResponse) {
		t.Fatalf("empty response error = %v", err)
	}
}

// TestReactAgentRejectsReasoningOnlyResponse 验证只返回推理内容时不会被当作成功。
func TestReactAgentRejectsReasoningOnlyResponse(t *testing.T) {
	agent := newGuardTestAgent(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"","reasoning_content":"hidden"},"finish_reason":"stop"}]}`)
	}, testRegistry{})
	_, err := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "test"}})
	if !errors.Is(err, react.ErrReasoningOnly) {
		t.Fatalf("reasoning-only response error = %v", err)
	}
}

// TestCompletionResponseErrorClassification 覆盖异常结束原因与空回答的分类。
func TestCompletionResponseErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		completion react.Completion
		want       error
	}{
		{name: "answer", completion: react.Completion{Content: "ok"}},
		{name: "tool call without content", completion: react.Completion{ToolCalls: []react.ToolCall{{ID: "call-1"}}}},
		{name: "empty", completion: react.Completion{}, want: react.ErrEmptyResponse},
		{name: "reasoning only", completion: react.Completion{ReasoningContent: "thinking"}, want: react.ErrReasoningOnly},
		{name: "content filtered", completion: react.Completion{FinishReason: "content_filter"}, want: react.ErrContentFiltered},
		{
			name:       "truncated tool call",
			completion: react.Completion{FinishReason: "length", ToolCalls: []react.ToolCall{{ID: "call-1"}}},
			want:       react.ErrIncompleteToolCall,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := completionResponseError(tc.completion)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestTruncateToolOutputKeepsHeadAndTail 验证超限结果保留首尾且总长不超上限。
func TestTruncateToolOutputKeepsHeadAndTail(t *testing.T) {
	head := strings.Repeat("H", 40*1024)
	middle := strings.Repeat("M", 40*1024)
	tail := strings.Repeat("T", 40*1024)
	output := head + middle + tail
	truncated := truncateToolOutput(output)
	if len(truncated) > maximumToolOutputBytes {
		t.Fatalf("truncated length = %d, exceeds %d", len(truncated), maximumToolOutputBytes)
	}
	if !strings.HasPrefix(truncated, strings.Repeat("H", 1024)) {
		t.Fatal("head content was not preserved")
	}
	if !strings.HasSuffix(truncated, strings.Repeat("T", 1024)) {
		t.Fatal("tail content was not preserved")
	}
	if !strings.Contains(truncated, "tool result truncated") || !strings.Contains(truncated, "original") {
		t.Fatalf("truncation note missing: %s", truncated[:200])
	}
	if got := truncateUTF8FromEnd("中文尾部", 4); got == "" || !strings.HasSuffix("中文尾部", got) {
		t.Fatalf("utf8 tail = %q", got)
	}
}

// TestLoopGuardCrossTurnAndAlternatingLoop 验证滑动窗口可拦截跨轮重复与 A/B 交替死循环，
// 同时允许经过有效进展滑出窗口后的合法再次调用。
func TestLoopGuardCrossTurnAndAlternatingLoop(t *testing.T) {
	guard := NewLoopGuard(3)
	// 轮次 1、2：同一工具调用（JSON 空白与键序不同）累计 2 次，均放行。
	guard.AdvanceRound()
	if content, err := guard.checkToolCall(context.Background(), "lookup", `{"a":1, "b":2}`); err != nil || content != "" {
		t.Fatalf("round 1 call = %q, %v", content, err)
	}
	guard.AdvanceRound()
	if content, err := guard.checkToolCall(context.Background(), "lookup", `{"b":2,"a":1}`); err != nil || content != "" {
		t.Fatalf("round 2 call = %q, %v", content, err)
	}
	// 轮次 3：达到阈值 3，返回可纠偏提示；同轮并行多条重复也先返回纠偏，给模型修正机会。
	guard.AdvanceRound()
	if content, err := guard.checkToolCall(context.Background(), "lookup", `{"a":1,"b":2}`); err != nil || !strings.Contains(content, "repeated_tool_call") {
		t.Fatalf("round 3 call should warn: %q, %v", content, err)
	}
	if content, err := guard.checkToolCall(context.Background(), "lookup", `{"a":1,"b":2}`); err != nil || !strings.Contains(content, "repeated_tool_call") {
		t.Fatalf("same-round parallel duplicate should still warn: %q, %v", content, err)
	}
	// 轮次 4：模型忽略纠偏提示继续调用同一工具，触发 ErrToolLoop 终止。
	guard.AdvanceRound()
	if _, err := guard.checkToolCall(context.Background(), "lookup", `{"a":1,"b":2}`); !errors.Is(err, react.ErrToolLoop) {
		t.Fatalf("round 4 repeated call err = %v, want ErrToolLoop", err)
	}

	// 验证 A/B 交替跨轮循环可被识别。
	ab := NewLoopGuard(2)
	ab.AdvanceRound()
	if content, err := ab.checkToolCall(context.Background(), "tool_a", `{}`); err != nil || content != "" {
		t.Fatalf("A1 = %q, %v", content, err)
	}
	ab.AdvanceRound()
	if content, err := ab.checkToolCall(context.Background(), "tool_b", `{}`); err != nil || content != "" {
		t.Fatalf("B1 = %q, %v", content, err)
	}
	ab.AdvanceRound()
	if content, err := ab.checkToolCall(context.Background(), "tool_a", `{}`); err != nil || !strings.Contains(content, "repeated_tool_call") {
		t.Fatalf("A2 should warn: %q, %v", content, err)
	}
	ab.AdvanceRound()
	if _, err := ab.checkToolCall(context.Background(), "tool_a", `{}`); !errors.Is(err, react.ErrToolLoop) {
		t.Fatalf("A3 err = %v, want ErrToolLoop", err)
	}

	// 验证经过足够多不同调用滑出窗口后，合法再次查询不再被拦截。
	prog := NewLoopGuard(2)
	prog.AdvanceRound()
	if content, err := prog.checkToolCall(context.Background(), "status", `{}`); err != nil || content != "" {
		t.Fatalf("initial status = %q, %v", content, err)
	}
	for i := 0; i < 12; i++ {
		prog.AdvanceRound()
		if content, err := prog.checkToolCall(context.Background(), "step", fmt.Sprintf(`{"i":%d}`, i)); err != nil || content != "" {
			t.Fatalf("progress step %d = %q, %v", i, content, err)
		}
	}
	prog.AdvanceRound()
	if content, err := prog.checkToolCall(context.Background(), "status", `{}`); err != nil || content != "" {
		t.Fatalf("status after window eviction = %q, %v", content, err)
	}
}

// TestReactAgentFinalAnswerPreservedWhenBudgetExceeded 验证最终纯文本回答即使超出单 Run 预算，
// 已推送给用户的答案仍会被落库并返回成功；而恢复前已超预算的新调用会在发请求前被拦截。
func TestReactAgentFinalAnswerPreservedWhenBudgetExceeded(t *testing.T) {
	var serverCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serverCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"完整最终答案\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "provider", ModelID: "model", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: server.URL, APIKey: "test-key",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 4,
		MaxSwitchesPerRun: 1, RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	emitter := &testEmitter{}
	agent, err := NewReactAgent(context.Background(), ReactConfig{
		Router: router, Registry: testRegistry{}, Emitter: emitter,
		MaxSteps: 4, MaxTotalTokens: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "hello"}})
	if err != nil {
		t.Fatalf("final answer must not fail after streaming: %v", err)
	}
	if result.Content != "完整最终答案" || len(emitter.messages) != 1 {
		t.Fatalf("result = %#v, messages = %#v", result, emitter.messages)
	}

	// 恢复前历史累计 Token 已超预算时，禁止再发起新模型调用。
	serverCalls.Store(0)
	resumed, err := NewReactAgent(context.Background(), ReactConfig{
		Router: router, Registry: testRegistry{}, Emitter: &testEmitter{},
		MaxSteps: 4, MaxTotalTokens: 100, InitialInputTokens: 80, InitialOutputTokens: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "resume"}}); !errors.Is(err, react.ErrBudgetExceeded) {
		t.Fatalf("resumed over-budget err = %v, want ErrBudgetExceeded", err)
	}
	if serverCalls.Load() != 0 {
		t.Fatalf("resumed over-budget made %d model calls, want 0", serverCalls.Load())
	}
}

// TestReactAgentSeedUsageContinuesStepLimitAndUsage 验证恢复注入历史步数与用量后，
// 步数上限与最终汇报累计值均连续统计。
func TestReactAgentSeedUsageContinuesStepLimitAndUsage(t *testing.T) {
	var summaryBody atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		summaryBody.Store(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"req-final\",\"choices\":[{\"delta\":{\"content\":\"恢复收尾\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":10}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "provider", ModelID: "model", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: server.URL, APIKey: "test-key",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 4,
		MaxSwitchesPerRun: 1, RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewReactAgent(context.Background(), ReactConfig{
		Router: router, Registry: testRegistry{}, Emitter: &testEmitter{},
		MaxSteps: 2, InitialSteps: 2, InitialInputTokens: 100, InitialOutputTokens: 50, InitialCost: 0.25,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "continue"}})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Steps != 3 || result.InputTokens != 120 || result.OutputTokens != 60 || result.EstimatedCost < 0.25 {
		t.Fatalf("cumulative result = %#v", result)
	}
	if body, _ := summaryBody.Load().(string); !strings.Contains(body, "已达到工具调用步数上限") {
		t.Fatalf("expected seeded step limit to trigger final summary, body = %s", body)
	}
}

// barrierTool 在调用时等待同一批次的其他工具，用于验证并行执行。
type barrierTool struct {
	name    string
	barrier *sync.WaitGroup
	calls   atomic.Int64
}

func (t *barrierTool) Spec() react.ToolSpec {
	return react.ToolSpec{Name: t.name, Description: t.name, Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (t *barrierTool) RiskLevel() string { return "low" }
func (t *barrierTool) Invoke(context.Context, json.RawMessage) (json.RawMessage, error) {
	t.calls.Add(1)
	t.barrier.Done()
	// 两个同批次工具都进入 Invoke 才能通过；串行执行会在这里超时。
	done := make(chan struct{})
	go func() {
		t.barrier.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		return nil, errors.New("tool calls were executed sequentially")
	}
	return json.RawMessage(`{"ok":"` + t.name + `"}`), nil
}

type barrierRegistry struct{ tools map[string]*barrierTool }

func (r barrierRegistry) Lookup(name string) (react.Tool, bool) {
	tool, ok := r.tools[name]
	return tool, ok
}
func (r barrierRegistry) List() []react.ToolSpec {
	specs := make([]react.ToolSpec, 0, len(r.tools))
	for _, tool := range r.tools {
		specs = append(specs, tool.Spec())
	}
	return specs
}

// TestReactAgentRunsToolCallsInParallel 验证同一轮多个独立工具调用并行执行。
func TestReactAgentRunsToolCallsInParallel(t *testing.T) {
	barrier := &sync.WaitGroup{}
	barrier.Add(2)
	first := &barrierTool{name: "first", barrier: barrier}
	second := &barrierTool{name: "second", barrier: barrier}
	registry := barrierRegistry{tools: map[string]*barrierTool{"first": first, "second": second}}
	var calls atomic.Int64
	agent := newGuardTestAgent(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"","tool_calls":[`+
				`{"id":"call-1","function":{"name":"first","arguments":"{}"}},`+
				`{"id":"call-2","function":{"name":"second","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`)
	}, registry)
	result, err := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "run both"}})
	if err != nil || result.Content != "done" {
		t.Fatalf("parallel result = %#v, %v", result, err)
	}
	if first.calls.Load() != 1 || second.calls.Load() != 1 {
		t.Fatalf("parallel calls = %d/%d", first.calls.Load(), second.calls.Load())
	}
}

// TestReactAgentRecoversFromReasoningOnlyLengthTruncation 复现长思考耗尽 8192 输出上限场景：
// 首次返回 reasoning_content + finish_reason=length 后，自动关闭思考模式并重试一次，成功输出最终答案且累计真实用量。
func TestReactAgentRecoversFromReasoningOnlyLengthTruncation(t *testing.T) {
	var calls atomic.Int64
	var sawDisabledThinking atomic.Bool
	var sawRetryInstruction atomic.Bool
	agent := newGuardTestAgent(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"","reasoning_content":"very long chain of thought..."},"finish_reason":"length"}],"usage":{"prompt_tokens":69943,"completion_tokens":8192}}`)
			return
		}
		if thinking, ok := body["thinking"].(map[string]any); ok && thinking["type"] == "disabled" {
			sawDisabledThinking.Store(true)
		}
		raw, _ := json.Marshal(body["messages"])
		if strings.Contains(string(raw), "上一次输出只包含思考过程") {
			sawRetryInstruction.Store(true)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"已生成 tenant_data 表结构文档"},"finish_reason":"stop"}],"usage":{"prompt_tokens":70000,"completion_tokens":500}}`)
	}, testRegistry{})

	result, err := agent.Run(context.Background(), []react.Message{{Role: react.RoleUser, Content: "生成表结构文档"}})
	if err != nil {
		t.Fatalf("expected recovery from reasoning-only truncation, got error = %v", err)
	}
	if result.Content != "已生成 tenant_data 表结构文档" {
		t.Fatalf("content = %q", result.Content)
	}
	if calls.Load() != 2 || !sawDisabledThinking.Load() || !sawRetryInstruction.Load() {
		t.Fatalf("calls=%d disabledThinking=%t retryInstruction=%t", calls.Load(), sawDisabledThinking.Load(), sawRetryInstruction.Load())
	}
	if result.OutputTokens != 8192+500 || result.InputTokens != 69943+70000 {
		t.Fatalf("expected combined token usage, got in=%d out=%d", result.InputTokens, result.OutputTokens)
	}
}

// TestChatModelGenerateAndSummarizeRecoverFromReasoningOnly 验证非流式 Generate 与步数耗尽收尾 summarize 均支持关思考恢复重试。
func TestChatModelGenerateAndSummarizeRecoverFromReasoningOnly(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n%2 == 1 {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"","reasoning_content":"thinking only"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":100}}`)
			return
		}
		if thinking, ok := body["thinking"].(map[string]any); !ok || thinking["type"] != "disabled" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"expected thinking disabled on retry"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"recovered answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":20}}`)
	}))
	defer server.Close()
	router, err := model.NewRouter([]model.Candidate{{
		Ref: model.ModelRef{
			ProviderID: "p", ModelID: "m", RemoteModelName: "deepseek",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: server.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 8,
		MaxSwitchesPerRun: 1, RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cm := NewChatModel(router, &testEmitter{}, 2, 0, 0)
	msg, err := cm.Generate(context.Background(), ToSchemaMessages([]react.Message{{Role: react.RoleUser, Content: "hello"}}))
	if err != nil || msg.Content != "recovered answer" {
		t.Fatalf("Generate recovery = (%+v, %v)", msg, err)
	}
	// 步数耗尽进入 summarize，同样支持 reasoning-only 自动恢复。
	cm.SeedUsage(2, 0, 0, 0)
	summaryMsg, err := cm.Generate(context.Background(), ToSchemaMessages([]react.Message{{Role: react.RoleUser, Content: "hello"}}))
	if err != nil || summaryMsg.Content != "recovered answer" {
		t.Fatalf("summarize recovery = (%+v, %v)", summaryMsg, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("total calls = %d, want 4", calls.Load())
	}
}
