package einoext

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/cloudwego/eino/schema"
)

func TestInRunCompactorFoldsSafelyAndEmitsEvent(t *testing.T) {
	var events []CompactionEvent
	var compactCalls int
	compactor := NewInRunCompactor(CompactionConfig{
		Enabled:            true,
		ContextBudget:      100,
		ThresholdRatio:     0.6,
		KeepRecentMessages: 3,
		MaxCompactions:     2,
		EstimateTokens: func(msgs []react.Message) int {
			total := 0
			for _, m := range msgs {
				total += len(m.Content)
			}
			return total
		},
		Compact: func(_ context.Context, prev string, fold []react.Message) (string, error) {
			compactCalls++
			if len(fold) == 0 {
				t.Fatal("expected non-empty fold slice")
			}
			return "SUMMARY_" + strings.TrimSpace(prev) + "_DONE", nil
		},
		AnchorMessages: func() []react.Message {
			return []react.Message{{Role: react.RoleSystem, Content: "<task_checklist>- [in_progress] step 1</task_checklist>"}}
		},
		OnCompacted: func(ev CompactionEvent) {
			events = append(events, ev)
		},
	})

	input := []*schema.Message{
		schema.SystemMessage("SYS"),
		schema.UserMessage(strings.Repeat("u", 25)),
		{Role: schema.Assistant, Content: "", ToolCalls: []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "fs_read_file", Arguments: `{"path":"a"}`}}}},
		{Role: schema.Tool, ToolCallID: "c1", ToolName: "fs_read_file", Content: strings.Repeat("r", 30)},
		{Role: schema.Assistant, Content: "", ToolCalls: []schema.ToolCall{{ID: "c2", Function: schema.FunctionCall{Name: "fs_read_file", Arguments: `{"path":"b"}`}}}},
		{Role: schema.Tool, ToolCallID: "c2", ToolName: "fs_read_file", Content: strings.Repeat("x", 30)},
		schema.UserMessage("continue"),
	}

	rewritten := compactor.Rewrite(context.Background(), input)
	if compactCalls != 1 {
		t.Fatalf("compactCalls = %d, want 1", compactCalls)
	}
	if len(events) != 1 || events[0].CompactionNo != 1 || events[0].CoveredMessages <= 0 {
		t.Fatalf("unexpected compaction events: %+v", events)
	}
	nonSys := 0
	hasProgress := false
	hasTodo := false
	for _, msg := range rewritten {
		if msg.Role == schema.System {
			if strings.Contains(msg.Content, "<compacted_progress>") {
				hasProgress = true
			}
			if strings.Contains(msg.Content, "<task_checklist>") {
				hasTodo = true
			}
			continue
		}
		if nonSys == 0 && msg.Role == schema.Tool {
			t.Fatalf("orphan tool message at start of tail: %+v", msg)
		}
		nonSys++
	}
	if !hasProgress || !hasTodo {
		t.Fatalf("expected progress=%v and todo=%v anchors", hasProgress, hasTodo)
	}
	// 压缩后第一条非 system 消息必须是 user（桥接或原 user），确保严格模型网关不报 400。
	for _, msg := range rewritten {
		if msg.Role == schema.System {
			continue
		}
		if msg.Role != schema.User {
			t.Fatalf("first non-system message after compaction must be user, got role=%s", msg.Role)
		}
		break
	}

	// 再次调用但未新增消息时，因已折叠后低于阈值，不应重复触发压缩。
	_ = compactor.Rewrite(context.Background(), input)
	if compactCalls != 1 {
		t.Fatalf("expected no duplicate compaction, got %d", compactCalls)
	}
}

func TestInRunCompactorFallsBackOnError(t *testing.T) {
	trimmed := false
	compactor := NewInRunCompactor(CompactionConfig{
		Enabled:            true,
		ContextBudget:      40,
		ThresholdRatio:     0.5,
		KeepRecentMessages: 2,
		EstimateTokens:     func([]react.Message) int { return 100 },
		Compact: func(context.Context, string, []react.Message) (string, error) {
			return "", errors.New("upstream unavailable")
		},
		MicroTrim: func(msgs []react.Message, _ int) []react.Message {
			trimmed = true
			return msgs
		},
	})
	input := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("m1"),
		schema.AssistantMessage("m2", nil),
		schema.UserMessage("m3"),
		schema.AssistantMessage("m4", nil),
	}
	out := compactor.Rewrite(context.Background(), input)
	if !trimmed || len(out) != len(input) {
		t.Fatalf("expected graceful fallback to MicroTrim, trimmed=%v len=%d", trimmed, len(out))
	}
}

func TestStallGuardWarningResetAndStop(t *testing.T) {
	guard := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 2, StopSteps: 2})

	guard.RecordToolOutcome("fs_read_file", "completed", `{"content":"same"}`)
	if warn, stop, _ := guard.OnBeforeModelCall(); warn != "" || stop {
		t.Fatalf("first distinct read should count as progress: warn=%q stop=%v", warn, stop)
	}
	guard.RecordToolOutcome("fs_read_file", "completed", `{"content":"same"}`)
	if warn, stop, stalled := guard.OnBeforeModelCall(); warn != "" || stop || stalled != 1 {
		t.Fatalf("round 1 stall = (%q, %v, %d)", warn, stop, stalled)
	}
	guard.RecordToolOutcome("fs_read_file", "failed", `{"error":"boom"}`)
	warn, stop, stalled := guard.OnBeforeModelCall()
	if warn == "" || stop || stalled != 2 {
		t.Fatalf("round 2 should warn: warn=%q stop=%v stalled=%d", warn, stop, stalled)
	}

	// 写工具成功后必须清零停滞计数。
	guard.RecordToolOutcome("fs_write_file", "completed", `{"bytes":12}`)
	if warn, stop, stalled := guard.OnBeforeModelCall(); warn != "" || stop || stalled != 0 {
		t.Fatalf("write progress must reset stall: (%q, %v, %d)", warn, stop, stalled)
	}

	// 连续 4 轮失败（2+2）触发优雅停机。
	for i := 1; i <= 4; i++ {
		guard.RecordToolOutcome("shell_exec", "completed", `{"exit_code":1,"output":"err"}`)
		warn, stop, _ = guard.OnBeforeModelCall()
		if i == 2 && warn == "" {
			t.Fatal("expected warning at step 2")
		}
		if i < 4 && stop {
			t.Fatalf("unexpected early stop at step %d", i)
		}
		if i == 4 && !stop {
			t.Fatal("expected stop at step 4")
		}
	}
}

func TestChatModelStallGuardTriggersGracefulSummary(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp-1",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "graceful summary after stall"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer srv.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1000, MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 10, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	em := &stallTestEmitter{}
	cm := NewChatModel(router, em, 10, 0, 0)
	guard := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 1, StopSteps: 1})
	ctx := WithStallGuard(context.Background(), guard)

	// 模拟第 1 轮失败 -> 触发 warning 注入。
	guard.RecordToolOutcome("shell_exec", "failed", `{"error":"denied"}`)
	if _, err := cm.Generate(ctx, []*schema.Message{schema.UserMessage("do work")}); err != nil {
		t.Fatalf("Generate warn turn error = %v", err)
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], "系统反思提示") {
		t.Fatalf("expected stall warning message injected, got %+v", bodies)
	}

	// 模拟第 2 轮仍失败 -> 触发无工具收尾总结。
	guard.RecordToolOutcome("shell_exec", "failed", `{"error":"denied"}`)
	msg, err := cm.Generate(ctx, []*schema.Message{schema.UserMessage("do work")})
	if err != nil {
		t.Fatalf("Generate stop turn error = %v", err)
	}
	if msg.Content != "graceful summary after stall" {
		t.Fatalf("content = %q", msg.Content)
	}
	if len(bodies) != 2 || !strings.Contains(bodies[1], "停止继续调用工具") || strings.Contains(bodies[1], `"tools"`) {
		t.Fatalf("expected no-tools stall summary call, got %s", bodies[1])
	}
}

func TestFormatCompactionTranscriptAndStreamStallGuard(t *testing.T) {
	transcript := FormatCompactionTranscript([]react.Message{
		{ID: "m1", Role: react.RoleUser, Content: strings.Repeat("a", 50)},
		{ID: "m2", Role: react.RoleAssistant, Content: "plan", ToolCalls: []react.ToolCall{{ID: "c1", Name: "fs_read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}}},
		{ID: "m3", Role: react.RoleTool, Name: "fs_read_file", ToolCallID: "c1", Content: "ok"},
	}, 20)
	if !strings.Contains(transcript, "[truncated]") || !strings.Contains(transcript, "fs_read_file") {
		t.Fatalf("unexpected transcript: %s", transcript)
	}
	if fallbackEstimateMessagesTokens([]react.Message{{Role: react.RoleUser, Content: "hello", ToolCalls: []react.ToolCall{{Name: "t", Arguments: json.RawMessage(`{}`)}}}}) <= 0 {
		t.Fatal("expected positive fallback token estimate")
	}

	// 验证 Stream 路径触发 StallGuard 反思提示与无工具停机。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":\"stream stall summary\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1000, MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 10, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	em := &stallTestEmitter{}
	cm := NewChatModel(router, em, 10, 0, 0)
	guard := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 1, StopSteps: 1})
	ctx := WithStallGuard(context.Background(), guard)

	guard.RecordToolOutcome("shell_exec", "failed", `{"error":"err"}`)
	sr, err := cm.Stream(ctx, []*schema.Message{schema.UserMessage("go")})
	if err != nil {
		t.Fatalf("Stream warn error = %v", err)
	}
	for {
		if _, rerr := sr.Recv(); errors.Is(rerr, io.EOF) {
			break
		} else if rerr != nil {
			t.Fatalf("Recv warn err = %v", rerr)
		}
	}
	sr.Close()

	guard.RecordToolOutcome("shell_exec", "failed", `{"error":"err"}`)
	sr2, err := cm.Stream(ctx, []*schema.Message{schema.UserMessage("go")})
	if err != nil {
		t.Fatalf("Stream stop error = %v", err)
	}
	var got strings.Builder
	for {
		chunk, rerr := sr2.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv stop err = %v", rerr)
		}
		if chunk != nil {
			got.WriteString(chunk.Content)
		}
	}
	sr2.Close()
	if got.String() != "stream stall summary" {
		t.Fatalf("stream summary = %q", got.String())
	}
	// 验证 WithoutEmitter 确实清除父级 emitter。
	cleanCtx := WithoutEmitter(WithEmitter(context.Background(), em))
	if gotEm, _ := EmitterFromContext(cleanCtx); gotEm != nil {
		t.Fatalf("WithoutEmitter must clear emitter, got %#v", gotEm)
	}

	// 验证消息 ID 往返保留与 RecordExternalUsage 不消耗步数但计入 Token/费用预算。
	roundTrip := ToReactMessages(ToSchemaMessages([]react.Message{
		{ID: "msg-abc", Role: react.RoleUser, Content: "hello"},
		{ID: "msg-tool", Role: react.RoleTool, ToolCallID: "call-99", Name: "fs_read_file", Content: "ok"},
	}))
	if roundTrip[0].ID != "msg-abc" || roundTrip[1].ID != "msg-tool" || roundTrip[1].ToolCallID != "call-99" {
		t.Fatalf("message ID round-trip failed: %+v", roundTrip)
	}
	beforeCalls, beforeIn, beforeOut, beforeCost := cm.Usage()
	cm.RecordExternalUsage(500, 120, 0.25)
	afterCalls, afterIn, afterOut, afterCost := cm.Usage()
	if afterCalls != beforeCalls || afterIn != beforeIn+500 || afterOut != beforeOut+120 || afterCost <= beforeCost {
		t.Fatalf("RecordExternalUsage mismatch: before=(%d,%d,%d,%v) after=(%d,%d,%d,%v)",
			beforeCalls, beforeIn, beforeOut, beforeCost, afterCalls, afterIn, afterOut, afterCost)
	}
}

type memoryStallGuardStore struct {
	snap  StallGuardSnapshot
	saved bool
}

func (s *memoryStallGuardStore) Load(context.Context) (StallGuardSnapshot, bool, error) {
	return s.snap, s.saved, nil
}

func (s *memoryStallGuardStore) Save(_ context.Context, snap StallGuardSnapshot) error {
	s.snap = snap
	s.saved = true
	return nil
}

func TestStallGuardPersistsAcrossRestartViaStore(t *testing.T) {
	store := &memoryStallGuardStore{}
	first := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 2, StopSteps: 1, Store: store})
	first.RecordToolOutcomeContext(context.Background(), "shell_exec", "failed", `{"error":"e1"}`)
	if warn, stop, stalled := first.OnBeforeModelCallContext(context.Background()); warn != "" || stop || stalled != 1 {
		t.Fatalf("first guard round 1 = (%q,%v,%d)", warn, stop, stalled)
	}

	// 模拟审批暂停或 Worker 崩溃后新建 StallGuard 实例，从 Store 恢复计数：再失败 1 轮即触发 warn，再失败 1 轮即 stop。
	resumed := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 2, StopSteps: 1, Store: store})
	resumed.RecordToolOutcomeContext(context.Background(), "shell_exec", "failed", `{"error":"e2"}`)
	if warn, stop, stalled := resumed.OnBeforeModelCallContext(context.Background()); warn == "" || stop || stalled != 2 {
		t.Fatalf("resumed guard round 2 should warn: (%q,%v,%d)", warn, stop, stalled)
	}
	resumed.RecordToolOutcomeContext(context.Background(), "shell_exec", "failed", `{"error":"e3"}`)
	if _, stop, stalled := resumed.OnBeforeModelCallContext(context.Background()); !stop || stalled != 3 {
		t.Fatalf("resumed guard round 3 should stop: (stop=%v, stalled=%d)", stop, stalled)
	}
}

func TestChatModelSoftDeadlineAndSteerPoller(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		if strings.Contains(string(raw), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":\"deadline stream report\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "g1",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "steered or wrapup response"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer srv.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1000, MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 10, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	em := &stallTestEmitter{}
	cm := NewChatModel(router, em, 10, 0, 0)
	cm.SetSoftDeadline(now.Add(5*time.Minute), func() time.Time { return now })
	polled := false
	cm.SetSteerPoller(func(context.Context) []string {
		if polled {
			return nil
		}
		polled = true
		return []string{"优先跳过前端构建，先验证数据库迁移"}
	})
	// 验证 WithTools 拷贝了 softDeadline/clock/steerPoll。
	bound, err := cm.WithTools([]*schema.ToolInfo{{Name: "fs_read_file", Desc: "read"}})
	if err != nil {
		t.Fatalf("WithTools: %v", err)
	}
	// 第 1 次 Generate：未到软截止，应注入 steer 引导并发射 run.steer_applied。
	if _, err := bound.Generate(context.Background(), []*schema.Message{schema.UserMessage("start")}); err != nil {
		t.Fatalf("Generate steered: %v", err)
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], "优先跳过前端构建") {
		t.Fatalf("expected steer guidance injected, got %+v", bodies)
	}
	// 推进时间跨过软截止：Generate 与 Stream 均应发射 run.deadline_wrapup 且不带 tools 收尾。
	now = now.Add(6 * time.Minute)
	if _, err := bound.Generate(context.Background(), []*schema.Message{schema.UserMessage("next")}); err != nil {
		t.Fatalf("Generate soft deadline: %v", err)
	}
	if !strings.Contains(bodies[1], "时间预算上限") || strings.Contains(bodies[1], `"tools"`) {
		t.Fatalf("expected no-tools deadline wrapup, got %s", bodies[1])
	}
	sr, err := bound.Stream(context.Background(), []*schema.Message{schema.UserMessage("next stream")})
	if err != nil {
		t.Fatalf("Stream soft deadline: %v", err)
	}
	for {
		if _, rerr := sr.Recv(); errors.Is(rerr, io.EOF) {
			break
		} else if rerr != nil {
			t.Fatalf("Stream Recv: %v", rerr)
		}
	}
	sr.Close()
	joined := strings.Join(em.events, ",")
	if !strings.Contains(joined, "run.steer_applied") || !strings.Contains(joined, "run.deadline_wrapup") {
		t.Fatalf("expected steer_applied and deadline_wrapup events, got %v", em.events)
	}
}

type stallTestEmitter struct {
	events []string
	step   int
	msgIdx int
}

func (e *stallTestEmitter) Emit(eventType string, _ map[string]any) {
	e.events = append(e.events, eventType)
}
func (e *stallTestEmitter) NextMessageIndex() int { e.msgIdx++; return e.msgIdx }
func (e *stallTestEmitter) NextStep() int         { e.step++; return e.step }
func (e *stallTestEmitter) LastMessageID() string { return "msg-" + string(rune('0'+e.msgIdx)) }

// TestShellBGPollExemptFromLoopGuardAndStallNormalized 验证：
// 1) shell_bg_poll 多次相同参数轮询不被 3 次阈值 LoopGuard 误杀；
// 2) StallGuard 忽略 duration_ms，能识破挂死的后台轮询与重复只读 shell_exec / todo_write，新产出时清零。
func TestShellBGPollExemptFromLoopGuardAndStallNormalized(t *testing.T) {
	loopGuard := NewLoopGuard(3)
	for i := 0; i < 8; i++ {
		content, err := loopGuard.checkToolCall(context.Background(), "shell_bg_poll", `{"command_id":"bg_1","cursor":0,"wait_seconds":25}`)
		if err != nil || content != "" {
			t.Fatalf("poll #%d unexpectedly blocked by LoopGuard: content=%q err=%v", i+1, content, err)
		}
	}

	stall := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 2, StopSteps: 2})
	// 第 1 次 poll 记为新观测；后续即使 duration_ms 变化，只要其余字段不变即记为停滞。
	stall.RecordToolOutcome("shell_bg_poll", "completed", `{"command_id":"bg_1","running":true,"output_delta":"","cursor":0,"next_cursor":0,"duration_ms":25001}`)
	if _, _, stalled := stall.OnBeforeModelCall(); stalled != 0 {
		t.Fatalf("first poll should be progress, stalled=%d", stalled)
	}
	stall.RecordToolOutcome("shell_bg_poll", "completed", `{"command_id":"bg_1","running":true,"output_delta":"","cursor":0,"next_cursor":0,"duration_ms":50012}`)
	if _, _, stalled := stall.OnBeforeModelCall(); stalled != 1 {
		t.Fatalf("second identical poll (only duration_ms changed) should stall, stalled=%d", stalled)
	}
	stall.RecordToolOutcome("shell_bg_poll", "completed", `{"command_id":"bg_1","running":true,"output_delta":"PASS\n","cursor":0,"next_cursor":5,"duration_ms":75030}`)
	if _, _, stalled := stall.OnBeforeModelCall(); stalled != 0 {
		t.Fatalf("poll with new output_delta should reset stall, stalled=%d", stalled)
	}

	// 相同输出的 shell_exec 与 todo_write 不得无条件清零停滞计数。
	stall.RecordToolOutcome("shell_exec", "completed", `{"exit_code":0,"output":"same","duration_ms":10}`)
	_, _, _ = stall.OnBeforeModelCall()
	stall.RecordToolOutcome("shell_exec", "completed", `{"exit_code":0,"output":"same","duration_ms":25}`)
	if _, _, stalled := stall.OnBeforeModelCall(); stalled != 1 {
		t.Fatalf("repeated identical shell_exec should stall, got stalled=%d", stalled)
	}
	stall.RecordToolOutcome("todo_write", "completed", `{"ok":true,"total":1}`)
	_, _, _ = stall.OnBeforeModelCall()
	stall.RecordToolOutcome("todo_write", "completed", `{"ok":true,"total":1}`)
	if _, _, stalled := stall.OnBeforeModelCall(); stalled != 1 {
		t.Fatalf("repeated identical todo_write should stall, got stalled=%d", stalled)
	}
}

// TestChatModelMergesConsecutiveUserAndContinuesFinalSummary 验证：
// 1) steer + stall_warning + 首轮 user 不会产生连续两条 user 消息；
// 2) 流式收尾报告被 length 截断时自动续写一次并成功落库完整答案。
func TestChatModelMergesConsecutiveUserAndContinuesFinalSummary(t *testing.T) {
	var seenRoleSeqs [][]string
	callNo := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNo++
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		roles := make([]string, 0, len(req.Messages))
		for _, m := range req.Messages {
			roles = append(roles, m.Role)
		}
		seenRoleSeqs = append(seenRoleSeqs, roles)
		if callNo == 1 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "c1",
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ack"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if callNo == 2 {
			_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"choices\":[{\"delta\":{\"content\":\"第一段报告：\"},\"finish_reason\":\"length\"}]}\n\n")
		} else {
			_, _ = io.WriteString(w, "data: {\"id\":\"c3\",\"choices\":[{\"delta\":{\"content\":\"第二段收尾。\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 10, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	em := &stallTestEmitter{}
	cm := NewChatModel(router, em, 1, 0, 0)
	steerOnce := false
	cm.SetSteerPoller(func(context.Context) []string {
		if steerOnce {
			return nil
		}
		steerOnce = true
		return []string{"改用精简输出"}
	})
	guard := NewStallGuard(StallGuardConfig{Enabled: true, WarnSteps: 1, StopSteps: 2})
	guard.RecordToolOutcome("fs_read_file", "failed", `{"error":"e"}`)
	ctx := WithEmitter(WithStallGuard(context.Background(), guard), em)

	msg, err := cm.Generate(ctx, []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("原需求")})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if msg.Extra == nil || msg.Extra[extraMessageIDKey] == "" {
		t.Fatalf("expected harness_message_id on assistant message, got %+v", msg.Extra)
	}
	for i := 1; i < len(seenRoleSeqs[0]); i++ {
		if seenRoleSeqs[0][i] == "user" && seenRoleSeqs[0][i-1] == "user" {
			t.Fatalf("consecutive user messages sent to gateway: %v", seenRoleSeqs[0])
		}
	}

	// 第 2 次调用已达 step limit -> 进入流式收尾 -> 首段 length 截断 -> 自动续写成功合并。
	sr, err := cm.Stream(ctx, []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("原需求")})
	if err != nil {
		t.Fatalf("Stream summary: %v", err)
	}
	var out strings.Builder
	for {
		chunk, rerr := sr.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("Stream summary Recv err = %v", rerr)
		}
		if chunk != nil {
			out.WriteString(chunk.Content)
		}
	}
	sr.Close()
	if got := out.String(); !strings.Contains(got, "第一段报告：") || !strings.Contains(got, "第二段收尾。") {
		t.Fatalf("expected continued final summary, got %q", got)
	}
}

// TestInRunCompactorSkipsTinySingleMessageBloat 验证切分点退到 1 条短消息时不会白耗压缩配额。
func TestInRunCompactorSkipsTinySingleMessageBloat(t *testing.T) {
	compactCalls := 0
	// 1 条短 user + 1 条 assistant(4 并行工具) + 4 条 tool：safeCompactionSplitIndex 会退回 1（仅 1 条短 user）。
	input := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("hi"),
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
			{ID: "c1", Function: schema.FunctionCall{Name: "t", Arguments: "{}"}},
			{ID: "c2", Function: schema.FunctionCall{Name: "t", Arguments: "{}"}},
			{ID: "c3", Function: schema.FunctionCall{Name: "t", Arguments: "{}"}},
			{ID: "c4", Function: schema.FunctionCall{Name: "t", Arguments: "{}"}},
		}},
		{Role: schema.Tool, ToolCallID: "c1", ToolName: "t", Content: "1"},
		{Role: schema.Tool, ToolCallID: "c2", ToolName: "t", Content: "2"},
		{Role: schema.Tool, ToolCallID: "c3", ToolName: "t", Content: "3"},
		{Role: schema.Tool, ToolCallID: "c4", ToolName: "t", Content: "4"},
	}
	// 使用按字符数估算才能准确识别单条短 user 远小于 ContextBudget/4。
	compactor := NewInRunCompactor(CompactionConfig{
		Enabled:            true,
		ContextBudget:      1000,
		ThresholdRatio:     0.1,
		KeepRecentMessages: 4,
		EstimateTokens: func(msgs []react.Message) int {
			if len(msgs) == 1 {
				return 10
			}
			return 600
		},
		Compact: func(_ context.Context, _ string, _ []react.Message) (string, error) {
			compactCalls++
			return "summary", nil
		},
	})
	_ = compactor.Rewrite(context.Background(), input)
	if compactCalls != 0 {
		t.Fatalf("expected tiny 1-message fold to be skipped, compactCalls=%d", compactCalls)
	}
}
