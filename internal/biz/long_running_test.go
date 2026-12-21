package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/einoext"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

func TestExecutionProfileLimitsAndSnapshot(t *testing.T) {
	worker := &ExecutionWorker{config: WorkerConfig{
		ReactMaxSteps:       30,
		RunDeadline:         15 * time.Minute,
		ReactMaxTotalTokens: 20_000_000,
		ReactMaxCost:        20,
		Routing:             model.RouterConfig{MaxAttemptsPerRun: 45},
		LongRunning: LongRunningConfig{
			Enabled:             true,
			RunDeadline:         2 * time.Hour,
			ReactMaxSteps:       200,
			MaxAttemptsPerRun:   260,
			ReactMaxTotalTokens: 80_000_000,
			ReactMaxCost:        100,
		},
	}.normalize()}

	stdLimits, stdAttempts := worker.effectiveRunLimits(Run{ConfigSnapshot: map[string]any{"execution_profile": "standard"}})
	if stdLimits.MaxSteps != 30 || stdLimits.Deadline != 15*time.Minute || stdAttempts != 45 {
		t.Fatalf("standard limits = %+v attempts=%d", stdLimits, stdAttempts)
	}

	lrLimits, lrAttempts := worker.effectiveRunLimits(Run{ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"execution_profile": "long_running"}}})
	if lrLimits.MaxSteps != 200 || lrLimits.Deadline != 2*time.Hour || lrAttempts != 260 || lrLimits.MaxTotalTokens != 80_000_000 {
		t.Fatalf("long_running limits = %+v attempts=%d", lrLimits, lrAttempts)
	}
}

func TestTodoWriteToolValidationAndAnchor(t *testing.T) {
	state := NewRunTodoState(nil)
	tool := newTodoWriteTool(state)
	var emitted []string
	ctx := einoext.WithEmitter(context.Background(), &recordingTestEmitter{
		onEmit: func(eventType string, _ map[string]any) { emitted = append(emitted, eventType) },
	})

	if _, err := tool.Invoke(ctx, json.RawMessage(`{"todos":[{"content":"a","status":"bogus"}]}`)); err == nil {
		t.Fatal("expected invalid status error")
	}
	out, err := tool.Invoke(ctx, json.RawMessage(`{"todos":[{"id":"1","content":"inspect repo","status":"completed"},{"id":"2","content":"run tests","status":"in_progress","note":"go test"}]}`))
	if err != nil {
		t.Fatalf("todo_write Invoke error = %v", err)
	}
	if !strings.Contains(string(out), `"completed":1`) || !strings.Contains(string(out), `"in_progress":1`) {
		t.Fatalf("unexpected todo_write output: %s", out)
	}
	if len(emitted) != 1 || emitted[0] != "run.todo_updated" {
		t.Fatalf("expected run.todo_updated event, got %v", emitted)
	}
	anchor, ok := state.AnchorMessage()
	if !ok || !strings.Contains(anchor.Content, "<task_checklist>") || !strings.Contains(anchor.Content, "run tests") {
		t.Fatalf("unexpected anchor: ok=%v msg=%+v", ok, anchor)
	}
}

func TestApplyCompactionCheckpointSkipsCoveredMessages(t *testing.T) {
	msgs := []react.Message{
		{Role: react.RoleSystem, Content: "sys"},
		{ID: "m1", Role: react.RoleUser, Content: "goal"},
		{ID: "m2", Role: react.RoleAssistant, ToolCalls: []react.ToolCall{{ID: "c1", Name: "fs_read_file"}}},
		{ID: "m3", Role: react.RoleTool, ToolCallID: "c1", Content: "old output"},
		{ID: "m4", Role: react.RoleAssistant, Content: "recent thought"},
		{ID: "m5", Role: react.RoleUser, Content: "latest"},
	}
	trimmed := applyCompactionCheckpoint(msgs, runCheckpointState{
		Summary:              "summary text",
		LastCoveredMessageID: "m3",
	})
	// 期望 [sys, m1(保留触发 user 锚点), m4, m5]，保证首个非 system 消息为 user。
	if len(trimmed) != 4 || trimmed[0].Role != react.RoleSystem || trimmed[1].ID != "m1" || trimmed[2].ID != "m4" || trimmed[3].ID != "m5" {
		t.Fatalf("expected [sys, m1, m4, m5], got %+v", trimmed)
	}
	// 验证按 last_covered_tool_call_id 精准定位折叠边界（即使 mid-Run 消息缺少持久化 ID）。
	trimmedByCallID := applyCompactionCheckpoint(msgs, runCheckpointState{
		Summary:               "summary text",
		LastCoveredToolCallID: "c1",
	})
	if len(trimmedByCallID) != 4 || trimmedByCallID[1].ID != "m1" || trimmedByCallID[2].ID != "m4" {
		t.Fatalf("expected fallback split by tool_call_id preserving user trigger, got %+v", trimmedByCallID)
	}
}

func TestShouldUseSandboxExcludesInProcessControlTools(t *testing.T) {
	worker := &ExecutionWorker{config: WorkerConfig{RequireSandboxForHighRisk: true}.normalize()}
	if worker.shouldUseSandbox("low", builtinToolIdentity(builtinToolTodoWrite)) {
		t.Fatal("todo_write must execute in-process, not in sandbox")
	}
	if worker.shouldUseSandbox("low", builtinToolIdentity(builtinToolSubagentResearch)) {
		t.Fatal("subagent_research must execute in-process, not in sandbox")
	}
	if !worker.shouldUseSandbox("high", builtinToolIdentity(builtinToolShellBGStart)) {
		t.Fatal("shell_bg_start must route to sandbox")
	}
	if !worker.shouldUseSandbox("low", builtinToolIdentity(builtinToolShellBGPoll)) {
		t.Fatal("shell_bg_poll must route to sandbox")
	}
}

func TestResearchSubagentToolRunsIsolatedReadOnlyLoop(t *testing.T) {
	dir := t.TempDir()
	worker := &ExecutionWorker{config: WorkerConfig{
		BuiltinTools: BuiltinToolConfig{
			Files: BuiltinFilesConfig{Enabled: true, AllowLocalExecution: true, Root: dir, MaxReadBytes: 4096, MaxResults: 20},
		},
	}.normalize()}
	run := Run{ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(), Mode: AgentModeReact}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"sub-1\",\"choices\":[{\"delta\":{\"content\":\"关键发现：配置位于 configs/config.yaml\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 2048, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1000, MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 10, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	var events []string
	var billedIn, billedOut int
	ctx := einoext.WithEmitter(context.Background(), &recordingTestEmitter{
		onEmit: func(eventType string, _ map[string]any) { events = append(events, eventType) },
	})
	subTool := newResearchSubagentTool(
		worker, run,
		func() *model.Router { return router },
		func() int { return 32000 },
		func() react.Registry { return filterReadOnlyFileTools(worker.prepareBuiltinTools(run)) },
		func(inTokens, outTokens int, _ float64) {
			billedIn += inTokens
			billedOut += outTokens
		},
	)
	out, err := subTool.Invoke(ctx, json.RawMessage(`{"question":"查找配置文件位置","focus_paths":["configs"]}`))
	if err != nil {
		t.Fatalf("subagent_research Invoke error = %v", err)
	}
	if !strings.Contains(string(out), "configs/config.yaml") {
		t.Fatalf("unexpected subagent output: %s", out)
	}
	if len(events) != 2 || events[0] != "subagent.started" || events[1] != "subagent.completed" {
		t.Fatalf("expected subagent lifecycle events, got %v", events)
	}
	if billedIn+billedOut < 0 {
		t.Fatalf("invalid billed tokens: %d/%d", billedIn, billedOut)
	}
}

func TestShellBGToolSpecsAndLocalRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		risk string
	}{
		{builtinToolShellBGStart, "high"},
		{builtinToolShellBGPoll, "low"},
		{builtinToolShellBGKill, "medium"},
	} {
		tool := &shellBGTool{name: tc.name}
		if tool.Spec().Name != tc.name || tool.RiskLevel() != tc.risk || tool.MCPIdentity().OriginalName != tc.name {
			t.Fatalf("unexpected shellBGTool metadata for %s: risk=%s id=%+v", tc.name, tool.RiskLevel(), tool.MCPIdentity())
		}
		if _, err := tool.Invoke(context.Background(), json.RawMessage(`{}`)); err == nil {
			t.Fatalf("expected local invocation error for %s", tc.name)
		}
	}
}

func TestCompactRunHistoryAndLoadCheckpointState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmp-1",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "【任务目标与约束】完成测试"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42},
		})
	}))
	defer srv.Close()

	router, err := model.NewRouter([]model.Candidate{{
		Priority: 1,
		Ref: model.ModelRef{
			ProviderID: "p1", ModelID: "m1", RemoteModelName: "test-model",
			ContextWindowTokens: 1_000_000, MaxOutputTokens: 2048, Tools: true,
		},
		BaseURL: srv.URL, APIKey: "k",
	}}, nil, model.RouterConfig{
		MinContextTokens: 1000, MaxAttemptsPerModel: 2, MaxAttemptsPerRun: 10, MaxSwitchesPerRun: 1,
		RequestTimeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	worker := &ExecutionWorker{
		config: WorkerConfig{Compaction: InRunCompactionConfig{Enabled: true, RequestTimeout: 5 * time.Second}}.normalize(),
	}
	summary, usage, _, err := worker.compactRunHistory(context.Background(), router, "old summary", []react.Message{
		{ID: "m1", Role: react.RoleUser, Content: "task"},
		{ID: "m2", Role: react.RoleAssistant, Content: "working"},
	})
	if err != nil || !strings.Contains(summary, "完成测试") || usage.InputTokens+usage.OutputTokens != 42 {
		t.Fatalf("compactRunHistory = %q usage=%+v err=%v", summary, usage, err)
	}

	// 验证 prepareBuiltinToolsWithControlTools 在 long_running 档位自动注入控制面工具。
	userID := uuid.New()
	todoState := NewRunTodoState(nil)
	lrReg := worker.prepareBuiltinToolsWithControlTools(
		Run{ID: uuid.New(), UserID: userID, ConfigSnapshot: map[string]any{"execution_profile": "long_running"}},
		todoState, nil,
	)
	if lrReg == nil {
		t.Fatal("expected todo_write injected for long_running profile")
	}
	if _, ok := lrReg.Lookup(builtinToolTodoWrite); !ok {
		t.Fatal("todo_write missing in long_running registry")
	}
	// 显式禁用全部 builtin_tools=[] 时不得注入控制面工具。
	emptyReg := worker.prepareBuiltinToolsWithControlTools(
		Run{ID: uuid.New(), UserID: userID, ConfigSnapshot: map[string]any{"execution_profile": "long_running", "builtin_tools": []any{}}},
		todoState, nil,
	)
	if emptyReg != nil {
		t.Fatalf("expected nil registry for explicit empty builtin_tools, got %#v", emptyReg)
	}
}

func TestLoadRunCheckpointStateAndCleanupBackgroundCommands(t *testing.T) {
	userID := uuid.New()
	sessionID := uuid.New()
	runID := uuid.New()
	repo := &checkpointEventStubRepo{
		events: []RunEvent{
			{
				Seq: 1, EventType: "run.todo_updated",
				Payload: map[string]any{"todos": []map[string]any{{"id": "1", "content": "step A", "status": "completed"}}},
			},
			{
				Seq: 2, EventType: "run.compacted",
				Payload: map[string]any{"compaction_no": float64(2), "last_covered_message_id": "msg-5", "summary": "folded progress"},
			},
		},
	}
	cleaner := &stubBGCleaner{}
	worker := &ExecutionWorker{
		runs:    repo,
		sandbox: cleaner,
		config:  WorkerConfig{}.normalize(),
	}
	state := worker.loadRunCheckpointState(context.Background(), Run{ID: runID, UserID: userID, AttemptNo: 1})
	if state.Summary != "folded progress" || state.CompactionCount != 2 || state.LastCoveredMessageID != "msg-5" || len(state.Todos) != 1 {
		t.Fatalf("unexpected checkpoint state: %+v", state)
	}
	// AttemptNo=0 时不应扫描历史事件。
	if zero := worker.loadRunCheckpointState(context.Background(), Run{ID: runID, UserID: userID, AttemptNo: 0}); zero.Summary != "" {
		t.Fatalf("expected empty state for AttemptNo=0, got %+v", zero)
	}
	worker.cleanupRunBackgroundCommands(context.Background(), Run{ID: runID, UserID: userID, SessionID: sessionID})
	if cleaner.calls != 1 || cleaner.lastRunID != runID {
		t.Fatalf("expected background cleanup call for run %s, got calls=%d run=%s", runID, cleaner.calls, cleaner.lastRunID)
	}
	worker.renewSessionSandbox(context.Background(), Run{ID: runID, UserID: userID, SessionID: sessionID})
	if cleaner.renewCalls != 1 || cleaner.lastSessionID != sessionID {
		t.Fatalf("expected renew call for session %s, got calls=%d", sessionID, cleaner.renewCalls)
	}
	// 验证飞书长任务进度卡片摘要渲染（todo + compaction + subagent + stall）。
	feishuRepo := &checkpointEventStubRepo{
		events: []RunEvent{
			{Seq: 1, EventType: "run.todo_updated", Payload: map[string]any{"todos": []map[string]any{
				{"id": "1", "content": "准备环境", "status": "completed"},
				{"id": "2", "content": "运行单测", "status": "in_progress"},
			}}},
			{Seq: 2, EventType: "run.compacted", Payload: map[string]any{"compaction_no": float64(1)}},
			{Seq: 3, EventType: "subagent.started", Payload: map[string]any{}},
			{Seq: 4, EventType: "run.stall_warning", Payload: map[string]any{}},
		},
	}
	replyWorker := &FeishuReplyWorker{runs: feishuRepo}
	progress := replyWorker.renderRunningProgress(context.Background(), Run{ID: runID, UserID: userID, Status: RunRunning})
	if !strings.Contains(progress, "已完成 1 / 2") || !strings.Contains(progress, "运行单测") || !strings.Contains(progress, "自动压缩上下文 1 次") {
		t.Fatalf("unexpected feishu running progress: %q", progress)
	}
	// 验证 long_running.admin_only 权限校验。
	agentSvc := &AgentService{longRunningAdminOnly: true}
	if err := agentSvc.checkExecutionProfilePermission(Principal{UserID: userID, Role: RoleUser}, AgentExecutionLongRunning); err != ErrForbidden {
		t.Fatalf("expected ErrForbidden for non-admin long_running, got %v", err)
	}
	if err := agentSvc.checkExecutionProfilePermission(Principal{UserID: userID, Role: RoleAdmin}, AgentExecutionLongRunning); err != nil {
		t.Fatalf("expected admin allowed for long_running, got %v", err)
	}
	// 验证 todo_write / subagent_research 元数据与边界校验。
	todoTool := newTodoWriteTool(NewRunTodoState(nil))
	if todoID := mcp.IdentityOf(todoTool); todoTool.RiskLevel() != "low" || todoID.OriginalName != builtinToolTodoWrite {
		t.Fatalf("unexpected todoTool metadata: risk=%s id=%+v", todoTool.RiskLevel(), todoID)
	}
	subTool := newResearchSubagentTool(worker, Run{}, nil, nil, nil)
	if subID := mcp.IdentityOf(subTool); subTool.RiskLevel() != "low" || subID.OriginalName != builtinToolSubagentResearch {
		t.Fatalf("unexpected subTool metadata: risk=%s id=%+v", subTool.RiskLevel(), subID)
	}
	if _, err := subTool.Invoke(context.Background(), json.RawMessage(`{"question":""}`)); err == nil {
		t.Fatal("expected error for empty research question")
	}
	if _, err := subTool.Invoke(context.Background(), json.RawMessage(`{"question":"q"}`)); err == nil {
		t.Fatal("expected error for nil router")
	}
	// 验证 buildLongRunningToolGuidance 按实际绑定工具动态生成指引。
	fullTools := newStaticToolRegistry([]react.Tool{
		todoTool,
		&shellBGTool{name: builtinToolShellBGStart},
		&shellBGTool{name: builtinToolShellBGPoll},
		subTool,
	})
	guidance := buildLongRunningToolGuidance(Run{ConfigSnapshot: map[string]any{"execution_profile": "long_running"}}, fullTools)
	if !strings.Contains(guidance, "todo_write") || !strings.Contains(guidance, "shell_bg_start") || !strings.Contains(guidance, "subagent_research") {
		t.Fatalf("unexpected guidance: %q", guidance)
	}
	if emptyGuidance := buildLongRunningToolGuidance(Run{}, nil); emptyGuidance != "" {
		t.Fatalf("expected empty guidance for nil tools, got %q", emptyGuidance)
	}
	// 验证 intValue 辅助覆盖 int/int64/float64/default。
	if intValue(3) != 3 || intValue(int64(4)) != 4 || intValue(float64(5)) != 5 || intValue("x") != 0 {
		t.Fatal("intValue mismatch")
	}
	// 验证 computeSoftDeadline 档位预留策略。
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if !computeSoftDeadline(base, base.Add(2*time.Minute)).IsZero() {
		t.Fatal("short deadline (<3m) must not set soft deadline")
	}
	if got := computeSoftDeadline(base, base.Add(15*time.Minute)); !got.Equal(base.Add(14*time.Minute + 15*time.Second)) {
		t.Fatalf("15m soft deadline = %v", got)
	}
	if got := computeSoftDeadline(base, base.Add(2*time.Hour)); !got.Equal(base.Add(2*time.Hour - 90*time.Second)) {
		t.Fatalf("2h soft deadline = %v", got)
	}
	// 验证 RunSteerState 增量轮询、去重与 <mid_run_user_guidance> 锚点。
	steerSeq := int64(0)
	steerState := NewRunSteerState([]string{"先查数据库"}, 2, func(_ context.Context, after int64) ([]RunEvent, error) {
		steerSeq = after
		return []RunEvent{
			{Seq: 2, EventType: "run.steered", Payload: map[string]any{"instruction": "duplicate"}},
			{Seq: 5, EventType: "run.steered", Payload: map[string]any{"instruction": "跳过前端编译"}},
		}, nil
	})
	added := steerState.Poll(context.Background())
	if steerSeq != 2 || len(added) != 1 || added[0] != "跳过前端编译" {
		t.Fatalf("steer Poll = %v (after=%d)", added, steerSeq)
	}
	anchor, ok := steerState.AnchorMessage()
	if !ok || !strings.Contains(anchor.Content, "<mid_run_user_guidance>") || !strings.Contains(anchor.Content, "跳过前端编译") {
		t.Fatalf("unexpected steer anchor: ok=%v msg=%+v", ok, anchor)
	}
	// 验证 RunService.Steer 与 ListEventsByTypes。
	steerRepo := &checkpointEventStubRepo{
		run: Run{ID: runID, UserID: userID, Status: RunRunning},
		events: []RunEvent{
			{Seq: 1, EventType: "message.delta", Payload: map[string]any{"delta": "hi"}},
			{Seq: 2, EventType: "run.todo_updated", Payload: map[string]any{"total": 1}},
		},
	}
	runSvc, err := NewRunService(steerRepo, &checkpointSessionStubRepo{})
	if err != nil {
		t.Fatalf("NewRunService: %v", err)
	}
	ev, err := runSvc.Steer(context.Background(), Principal{UserID: userID}, runID, "改看 auth 模块")
	if err != nil || ev.EventType != "run.steered" {
		t.Fatalf("Steer = %+v err=%v", ev, err)
	}
	if _, err := runSvc.Steer(context.Background(), Principal{UserID: userID}, runID, "   "); err == nil {
		t.Fatal("expected error for empty steer instruction")
	}
	if _, err := runSvc.Steer(context.Background(), Principal{}, runID, "hi"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for empty user, got %v", err)
	}
	steerRepo.run.Status = RunCompleted
	if _, err := runSvc.Steer(context.Background(), Principal{UserID: userID}, runID, "too late"); !errors.Is(err, ErrResourceConflict) {
		t.Fatalf("expected ErrResourceConflict for settled run steer, got %v", err)
	}
	steerRepo.run.Status = RunRunning
	filteredEvents, err := runSvc.ListEventsByTypes(context.Background(), Principal{UserID: userID}, runID, -1, 0, []string{"run.todo_updated", "run.steered"})
	if err != nil || len(filteredEvents) != 2 {
		t.Fatalf("ListEventsByTypes = %+v err=%v", filteredEvents, err)
	}
	allEvents, err := runSvc.ListEventsByTypes(context.Background(), Principal{UserID: userID}, runID, 0, 50, nil)
	if err != nil || len(allEvents) != 3 {
		t.Fatalf("ListEventsByTypes(nil) = %+v err=%v", allEvents, err)
	}
	if _, err := runSvc.ListEventsByTypes(context.Background(), Principal{}, runID, 0, 50, nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for ListEventsByTypes empty user, got %v", err)
	}
	// 验证 RunSteerState 超过 16 条自动截断保留最近 16 条，及 nil receiver 安全。
	var nilSteer *RunSteerState
	if _, ok := nilSteer.AnchorMessage(); ok || nilSteer.Poll(context.Background()) != nil {
		t.Fatal("nil RunSteerState must be safe")
	}
	many := make([]RunEvent, 0, 20)
	for i := 1; i <= 20; i++ {
		many = append(many, RunEvent{Seq: int64(i), EventType: "run.steered", Payload: map[string]any{"instruction": fmt.Sprintf("step-%d", i)}})
	}
	cappedSteer := NewRunSteerState(nil, 0, func(context.Context, int64) ([]RunEvent, error) { return many, nil })
	if got := cappedSteer.Poll(context.Background()); len(got) != 20 {
		t.Fatalf("expected 20 polled, got %d", len(got))
	}
	if a, ok := cappedSteer.AnchorMessage(); !ok || strings.Contains(a.Content, "step-1\n") || !strings.Contains(a.Content, "step-20") {
		t.Fatalf("expected capped steer anchor to keep latest 16, got %q", a.Content)
	}
}

type checkpointSessionStubRepo struct {
	SessionRepository
}

type checkpointEventStubRepo struct {
	RunRepository
	run    Run
	events []RunEvent
}

func (r *checkpointEventStubRepo) GetRun(_ context.Context, _, _ uuid.UUID) (Run, error) {
	return r.run, nil
}

func (r *checkpointEventStubRepo) AppendEvent(_ context.Context, event RunEvent) (RunEvent, error) {
	event.Seq = int64(len(r.events) + 1)
	r.events = append(r.events, event)
	return event, nil
}

func (r *checkpointEventStubRepo) ListEventsByTypes(_ context.Context, _, _ uuid.UUID, afterSeq int64, _ int, eventTypes []string) ([]RunEvent, error) {
	all, _ := r.ListEvents(context.Background(), uuid.Nil, uuid.Nil, afterSeq, 200)
	return filterRunEventTypes(all, eventTypes), nil
}

func (r *checkpointEventStubRepo) ListEvents(_ context.Context, _, _ uuid.UUID, afterSeq int64, _ int) ([]RunEvent, error) {
	out := make([]RunEvent, 0, len(r.events))
	for _, ev := range r.events {
		if ev.Seq > afterSeq {
			out = append(out, ev)
		}
	}
	return out, nil
}

type stubBGCleaner struct {
	calls         int
	renewCalls    int
	lastRunID     uuid.UUID
	lastSessionID uuid.UUID
}

func (s *stubBGCleaner) Execute(context.Context, sandbox.Request) (sandbox.Response, error) {
	return sandbox.Response{}, nil
}

func (s *stubBGCleaner) CleanupRunBackgroundCommands(_ context.Context, _, _, runID uuid.UUID) error {
	s.calls++
	s.lastRunID = runID
	return nil
}

func (s *stubBGCleaner) RenewSession(_ context.Context, _, sessionID uuid.UUID) error {
	s.renewCalls++
	s.lastSessionID = sessionID
	return nil
}

type recordingTestEmitter struct {
	onEmit func(string, map[string]any)
	idx    int
	step   int
}

func (e *recordingTestEmitter) Emit(eventType string, payload map[string]any) {
	if e.onEmit != nil {
		e.onEmit(eventType, payload)
	}
}
func (e *recordingTestEmitter) NextMessageIndex() int { e.idx++; return e.idx }
func (e *recordingTestEmitter) NextStep() int         { e.step++; return e.step }

// TestAuditFixesLongRunningRegressions 覆盖单轮超长工具链 L1 裁剪、子代理只读工具独立装配、
// 长程截断恢复步数上限、长程独立队列路由与 Steer 次数上限。
func TestAuditFixesLongRunningRegressions(t *testing.T) {
	// 1. 单轮长工具链（1 user + 12 步工具交互）在紧预算下由 trimRunnerContext 淘汰最旧完整步组，绝不拆散 tool 配对。
	msgs := []react.Message{
		{Role: react.RoleSystem, Content: "sys"},
		{Role: react.RoleUser, Content: "fix all bugs"},
	}
	for i := 0; i < 12; i++ {
		callID := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			react.Message{Role: react.RoleAssistant, ToolCalls: []react.ToolCall{{ID: callID, Name: "fs_read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}}},
			react.Message{Role: react.RoleTool, ToolCallID: callID, Name: "fs_read_file", Content: strings.Repeat("code-line-", 40)},
		)
	}
	trimmed := trimRunnerContext(msgs, 500)
	if len(trimmed) >= len(msgs) {
		t.Fatalf("expected single-turn tool chain to be trimmed, got %d >= %d", len(trimmed), len(msgs))
	}
	for i, m := range trimmed {
		if m.Role == react.RoleTool && (i == 0 || (trimmed[i-1].Role != react.RoleAssistant && trimmed[i-1].Role != react.RoleTool)) {
			t.Fatalf("orphan tool message at index %d: %+v", i, m)
		}
	}

	// 2. Agent 仅绑定 subagent_research 而未勾选 fs_* 时，prepareReadOnlyWorkspaceTools 仍提供 4 个只读文件工具。
	userID := uuid.New()
	worker := &ExecutionWorker{
		config: WorkerConfig{
			ReactMaxSteps: 30,
			LongRunning:   LongRunningConfig{Enabled: true, ReactMaxSteps: 200},
			BuiltinTools:  BuiltinToolConfig{Files: BuiltinFilesConfig{Enabled: true, AllowLocalExecution: true, Root: t.TempDir()}},
		}.normalize(),
	}
	subTools := worker.prepareReadOnlyWorkspaceTools(Run{
		UserID:         userID,
		ConfigSnapshot: map[string]any{"builtin_tools": []any{"subagent_research"}},
	})
	if subTools == nil || len(subTools.List()) != 4 {
		t.Fatalf("expected 4 read-only workspace tools for subagent_research, got %#v", subTools)
	}

	// 3. long_running 任务在第 35 步发生 length 截断后崩溃，recoverReactResult 不得按标准 30 步上限误判为已完成。
	runID := uuid.New()
	eventsRepo := &checkpointEventStubRepo{events: []RunEvent{
		{Seq: 1, EventType: "step.completed", Payload: map[string]any{"step": 35, "finish_reason": "length"}},
	}}
	worker.runs = eventsRepo
	lrRun := Run{
		ID: runID, UserID: userID, Mode: AgentModeReact,
		ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"execution_profile": "long_running"}},
	}
	if _, ok, err := worker.recoverReactResult(context.Background(), lrRun, []react.Message{
		{ID: uuid.NewString(), RunID: runID.String(), Role: react.RoleAssistant, Content: "half answer"},
	}); err != nil || ok {
		t.Fatalf("long_running length-truncated at step 35 must NOT be recovered as completed: ok=%v err=%v", ok, err)
	}

	// 4. Steer 超过单 Run 上限（maxSteersPerRun=32）必须返回 ErrQuotaExceeded。
	steerRepo := &checkpointEventStubRepo{}
	for i := 0; i < maxSteersPerRun; i++ {
		_, _ = steerRepo.AppendEvent(context.Background(), RunEvent{
			RunID: runID, UserID: userID, EventType: "run.steered", Payload: map[string]any{"instruction": "x"},
		})
	}
	steerRepo.run = Run{ID: runID, UserID: userID, Status: RunRunning}
	lrEnqueuer := &stubLongRunningEnqueuer{}
	runSvc, err := NewRunService(steerRepo, &checkpointSessionStubRepo{}, WithRunEnqueuer(lrEnqueuer))
	if err != nil {
		t.Fatalf("NewRunService: %v", err)
	}
	if _, err := runSvc.Steer(context.Background(), Principal{UserID: userID, Role: RoleUser}, runID, "one more"); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded on 33rd steer, got %v", err)
	}

	// 5. RunService.enqueueRun 将 long_running 投递到独立长程队列，standard 投递到普通队列。
	if err := runSvc.enqueueRun(context.Background(), lrRun); err != nil {
		t.Fatalf("enqueueRun long_running: %v", err)
	}
	if lrEnqueuer.longRunningCalls != 1 || lrEnqueuer.standardCalls != 0 {
		t.Fatalf("expected long_running queue call, got lr=%d std=%d", lrEnqueuer.longRunningCalls, lrEnqueuer.standardCalls)
	}
	if err := runSvc.enqueueRun(context.Background(), Run{ID: runID, UserID: userID}); err != nil {
		t.Fatalf("enqueueRun standard: %v", err)
	}
	if lrEnqueuer.standardCalls != 1 {
		t.Fatalf("expected standard queue call, got %d", lrEnqueuer.standardCalls)
	}
}

type stubLongRunningEnqueuer struct {
	standardCalls    int
	longRunningCalls int
}

func (s *stubLongRunningEnqueuer) EnqueueRun(context.Context, uuid.UUID, uuid.UUID, time.Time) error {
	s.standardCalls++
	return nil
}

func (s *stubLongRunningEnqueuer) EnqueueLongRunningRun(context.Context, uuid.UUID, uuid.UUID, time.Time) error {
	s.longRunningCalls++
	return nil
}
