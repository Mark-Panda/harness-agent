package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

// TestFeishuSharedGroupExecuteDoesNotPanicOnEmptyRegistry 验证飞书共享群聊即使关闭全部工具，
// execute 路径也能正常执行模型调用而不会在空注册表上触发 nil pointer panic。
func TestFeishuSharedGroupExecuteDoesNotPanicOnEmptyRegistry(t *testing.T) {
	var seenBody string
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seenBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"req-shared","choices":[{"message":{"content":"共享群聊答复"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6}}`)
	}))
	defer modelServer.Close()

	userID, sessionID, runID := uuid.New(), uuid.New(), uuid.New()
	triggerID := uuid.New()
	providerID, modelID := uuid.New(), uuid.New()
	run := Run{
		ID: runID, SessionID: sessionID, UserID: userID, Mode: AgentModeReact,
		TriggerMessageID: &triggerID,
		ConfigSnapshot:   map[string]any{"feishu_shared_group": true},
		ModelPolicySnapshot: map[string]any{
			"policy_id": uuid.NewString(), "policy_version": 1, "min_context_tokens": 1_000_000,
			"candidates": []map[string]any{{
				"priority": 1, "model_id": modelID.String(), "provider_id": providerID.String(),
				"provider_base_url": modelServer.URL, "remote_model_name": "test-model",
				"context_window_tokens": 1_000_000, "max_output_tokens": 4096,
				"capabilities": map[string]any{"tools": true},
			}},
		},
	}
	worker := &ExecutionWorker{
		runs:     &auditRunRepo{},
		sessions: &auditSharedSessionRepo{messages: []Message{{ID: triggerID, Role: MessageUser, Content: "大家好", SpeakerOpenID: "ou_1"}}},
		providers: auditProviderRepo{
			provider: Provider{ID: providerID, BaseURL: modelServer.URL, Status: ProviderEnabled},
			cred:     ProviderCredential{KeyVersion: "v1", Encrypted: []byte("secret")},
		},
		opener:   auditCredentialOpener{},
		attempts: &fakeAttemptRepository{},
		steps:    &auditStepRepo{},
		config: WorkerConfig{
			WorkerID: "w-1",
			BuiltinTools: BuiltinToolConfig{
				Files: BuiltinFilesConfig{Enabled: true, AllowLocalExecution: true, Root: t.TempDir()},
			},
		}.normalize(),
		logger: slog.Default(),
		clock:  func() time.Time { return time.Now().UTC() },
	}
	result, _, err := worker.execute(context.Background(), run, RunFence{Owner: "w-1", Token: 1})
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	if result.Content != "共享群聊答复" {
		t.Fatalf("result.Content = %q", result.Content)
	}
	if strings.Contains(seenBody, `"tools"`) {
		t.Fatalf("shared group must not send tools to model: %s", seenBody)
	}
}

// TestSkillRunScriptDisabledAndFailClosedWhenSandboxRequired 验证开启强制沙箱后：
// 1) prepareSkillTools 不会注册高风险 skill_run_script；
// 2) executeApprovedTool 遇到历史遗留的 skill_run_script 审批时失败关闭，不会误发往 /execute/mcp。
func TestSkillRunScriptDisabledAndFailClosedWhenSandboxRequired(t *testing.T) {
	skillID := uuid.New()
	bundleReader := staticSkillBundleReader{files: []SkillBundleFile{
		{SkillID: skillID, SkillName: "demo", Owner: SkillFileOwnerPlatform, Path: "SKILL.md", MIME: "text/markdown", Content: []byte("# demo")},
		{SkillID: skillID, SkillName: "demo", Owner: SkillFileOwnerPlatform, Path: "scripts/run.sh", MIME: "text/x-shellscript", IsScript: true, ExecutionEnabled: true, Content: []byte("echo hi")},
	}}
	worker := &ExecutionWorker{
		skillBundles: bundleReader,
		skillExecSem: make(chan struct{}, 2),
		config: WorkerConfig{
			WorkerID:                  "w-1",
			RequireSandboxForHighRisk: true,
			SkillExecution:            SkillExecutionConfig{AllowLocalExecution: true},
		}.normalize(),
		logger: slog.Default(),
		clock:  func() time.Time { return time.Now().UTC() },
	}
	run := Run{
		ID: uuid.New(), UserID: uuid.New(),
		ConfigSnapshot: map[string]any{"skills": []map[string]any{{"id": skillID.String(), "name": "demo"}}},
	}
	registry, prompt, cleanup, err := worker.prepareSkillTools(context.Background(), run)
	defer cleanup()
	if err != nil {
		t.Fatalf("prepareSkillTools() error = %v", err)
	}
	if _, ok := registry.Lookup("skill_run_script"); ok {
		t.Fatal("skill_run_script must not be exposed when RequireSandboxForHighRisk is enabled")
	}
	if strings.Contains(prompt, "skill_run_script") {
		t.Fatalf("resource prompt must not advertise skill_run_script when sandbox is required: %s", prompt)
	}

	// 验证即使已有历史审批，executeApprovedTool 也会失败关闭而不是把 16 字节指纹发给 /execute/mcp。
	sandboxCalled := false
	fakeSandbox := sandboxFunc(func(context.Context, sandbox.Request) (sandbox.Response, error) {
		sandboxCalled = true
		return sandbox.Response{Output: json.RawMessage(`{"ok":true}`)}, nil
	})
	tool := &skillTool{kind: skillToolRun}
	approvalRepo := &auditApprovalRepo{
		claimed: ToolApproval{
			ID: uuid.New(), RunID: run.ID, UserID: run.UserID, SessionID: uuid.New(),
			ToolCallID: "call-1", ToolName: "skill_run_script", RiskLevel: "high",
			MCPBinding: tool.MCPIdentity(), Arguments: json.RawMessage(`{"path":"scripts/run.sh"}`),
			Status: ApprovalExecuting, IdempotencyKey: "idem-skill",
		},
	}
	worker.sandbox = fakeSandbox
	worker.approvals = approvalRepo
	worker.approvalDelivery = approvalRepo
	err = worker.executeApprovedTool(context.Background(), run, RunFence{Owner: "w-1", Token: 1},
		staticRegistry{tools: map[string]react.Tool{"skill_run_script": tool}}, approvalRepo.claimed)
	if err != nil {
		t.Fatalf("executeApprovedTool() error = %v", err)
	}
	if sandboxCalled {
		t.Fatal("skill_run_script must not be routed to /execute/mcp sandbox")
	}
	if approvalRepo.finishedStatus != ApprovalFailed || !strings.Contains(approvalRepo.finishedErrorMsg, "sandbox") {
		t.Fatalf("unexpected approval outcome: status=%s msg=%q", approvalRepo.finishedStatus, approvalRepo.finishedErrorMsg)
	}
}

// TestPriorRunUsageRestoresStepsTokensCostAndEmitterStepOffset 验证恢复执行时延续历史步数与用量，
// 且 SSE step 序号从历史最大步数之后递增。
func TestPriorRunUsageRestoresStepsTokensCostAndEmitterStepOffset(t *testing.T) {
	run := Run{ID: uuid.New(), UserID: uuid.New(), AttemptNo: 2}
	worker := &ExecutionWorker{
		runs: eventRunRepository{events: []RunEvent{
			{Seq: 1, EventType: "step.completed", Payload: map[string]any{"step": 1}},
			{Seq: 2, EventType: "step.completed", Payload: map[string]any{"step": 3}},
		}},
		attempts: &summarizingAttemptRepo{usage: ModelCallUsage{Count: 4, InputTokens: 500, OutputTokens: 120, EstimatedCost: 0.42}},
		logger:   slog.Default(),
	}
	steps, inTokens, outTokens, cost := worker.priorRunUsage(context.Background(), run)
	if steps != 3 || inTokens != 500 || outTokens != 120 || cost != 0.42 {
		t.Fatalf("priorRunUsage() = %d, %d, %d, %f", steps, inTokens, outTokens, cost)
	}
	emitter := &einoWorkerEmitter{initialStep: steps}
	if next := emitter.NextStep(); next != 4 {
		t.Fatalf("NextStep() = %d, want 4", next)
	}
}

// TestToolExecutionTimeoutUsesCustomMCPTimeoutAndAppliesToLowRisk 验证：
// 1) toolExecutionTimeout 优先采纳工具自定义 Timeout()；
// 2) invokeTool 对低风险工具施加单次超时上下文，超时后返回 DeadlineExceeded。
func TestToolExecutionTimeoutUsesCustomMCPTimeoutAndAppliesToLowRisk(t *testing.T) {
	worker := &ExecutionWorker{config: WorkerConfig{MCPTimeout: 10 * time.Second}.normalize(), logger: slog.Default()}
	custom := &timedTestTool{name: "mcp_srv_slow", timeout: 90 * time.Second}
	if got := worker.toolExecutionTimeout(custom, nil); got != 90*time.Second {
		t.Fatalf("toolExecutionTimeout() = %v, want 90s", got)
	}
	short := &timedTestTool{name: "mcp_srv_fast", timeout: 30 * time.Millisecond, blockFor: 500 * time.Millisecond}
	_, err := worker.invokeTool(context.Background(), short, json.RawMessage(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("low-risk timed tool err = %v, want context.DeadlineExceeded", err)
	}
}

// TestApprovalDeliveryTruncatesLargeOutputAndCompactCompactsLargeToolArgs 验证：
// 1) 审批投递超大结果按 64KB 截断并保留首尾；
// 2) trimRunnerContext 压缩早期大体积助手 tool_calls 入参为合法 JSON。
func TestApprovalDeliveryTruncatesLargeOutputAndCompactCompactsLargeToolArgs(t *testing.T) {
	largeBody := `{"body":"` + strings.Repeat("A", 120*1024) + `TAIL"}`
	delivered := approvalDeliveryContent(ToolApproval{Status: ApprovalExecuted, ResultJSON: json.RawMessage(largeBody)})
	if len(delivered) > 64*1024 {
		t.Fatalf("delivered approval content length = %d, exceeds 64KB", len(delivered))
	}
	if !strings.Contains(delivered, "tool result truncated") || !strings.Contains(delivered, "TAIL") {
		t.Fatalf("truncation did not preserve head/tail note")
	}

	largeArgs := json.RawMessage(`{"path":"big.txt","content":"` + strings.Repeat("X", 4000) + `"}`)
	messages := []react.Message{
		{Role: react.RoleSystem, Content: "sys"},
		{Role: react.RoleUser, Content: "write files"},
		{Role: react.RoleAssistant, ToolCalls: []react.ToolCall{{ID: "c1", Name: "fs_write_file", Arguments: largeArgs}}},
		{Role: react.RoleTool, ToolCallID: "c1", Name: "fs_write_file", Content: `{"ok":true}`},
		{Role: react.RoleAssistant, Content: "step 2"},
		{Role: react.RoleAssistant, Content: "step 3"},
	}
	trimmed := trimRunnerContext(messages, 500)
	var compactedArgs json.RawMessage
	for _, msg := range trimmed {
		if msg.Role == react.RoleAssistant && len(msg.ToolCalls) == 1 {
			compactedArgs = msg.ToolCalls[0].Arguments
		}
	}
	if len(compactedArgs) == 0 || !json.Valid(compactedArgs) {
		t.Fatalf("compacted tool args must remain valid JSON: %s", string(compactedArgs))
	}
	if len(compactedArgs) >= len(largeArgs) || !strings.Contains(string(compactedArgs), `"_compacted":true`) {
		t.Fatalf("large tool call arguments were not compacted: len=%d", len(compactedArgs))
	}
}

// TestEmitApprovalRequiredBroadcastsAllPendingApprovals 验证并行审批拦截时会为全部 pending 审批发送事件。
func TestEmitApprovalRequiredBroadcastsAllPendingApprovals(t *testing.T) {
	run := Run{ID: uuid.New(), UserID: uuid.New()}
	a1, a2 := uuid.New(), uuid.New()
	runRepo := &auditRunRepo{}
	worker := &ExecutionWorker{
		runs: runRepo,
		approvals: &auditApprovalRepo{list: []ToolApproval{
			{ID: a1, RunID: run.ID, UserID: run.UserID, ToolCallID: "c1", ToolName: "shell_exec", RiskLevel: "high", Status: ApprovalPending},
			{ID: a2, RunID: run.ID, UserID: run.UserID, ToolCallID: "c2", ToolName: "http_request", RiskLevel: "high", Status: ApprovalPending},
			{ID: uuid.New(), RunID: run.ID, UserID: run.UserID, ToolCallID: "c3", ToolName: "done", RiskLevel: "high", Status: ApprovalApproved},
		}},
		logger: slog.Default(),
	}
	worker.emitApprovalRequired(context.Background(), run, RunFence{Owner: "w-1", Token: 1}, &react.ApprovalRequiredError{
		ApprovalID: a1.String(), ToolCallID: "c1", ToolName: "shell_exec", RiskLevel: "high",
	})
	if len(runRepo.events) != 2 {
		t.Fatalf("emitted approval events = %d, want 2: %#v", len(runRepo.events), runRepo.events)
	}
	if runRepo.events[0].EventID == runRepo.events[1].EventID {
		t.Fatal("parallel approvals must have distinct deterministic event IDs")
	}
}

// TestBuildSystemPromptSharesSkillBudgetAndSeparatesUserSkillTrustBoundary 验证：
// 1) 平台与用户 Skill 共享同一总预算，不翻倍；
// 2) 用户 Skill 带有独立的非系统权限边界说明。
func TestBuildSystemPromptSharesSkillBudgetAndSeparatesUserSkillTrustBoundary(t *testing.T) {
	longPrompt := strings.Repeat("中", 1900)
	worker := &ExecutionWorker{clock: func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }}
	run := Run{
		ConfigSnapshot: map[string]any{
			"skills": []map[string]any{
				{"name": "p1", "prompt_template": longPrompt},
				{"name": "p2", "prompt_template": longPrompt},
				{"name": "p3", "prompt_template": longPrompt},
				{"name": "p4", "prompt_template": longPrompt},
			},
			"user_skills": []map[string]any{
				{"name": "u1", "prompt_template": "用户自定义流程"},
			},
		},
	}
	prompt := worker.buildSystemPrompt(run, "")
	if strings.Contains(prompt, "## Skill：u1") {
		t.Fatal("user skill should be omitted once shared maxSkillsTotalTokens budget is exhausted by platform skills")
	}

	userOnly := Run{
		ConfigSnapshot: map[string]any{
			"user_skills": []map[string]any{{"name": "u1", "prompt_template": "按模板总结"}},
		},
	}
	userPrompt := worker.buildSystemPrompt(userOnly, "")
	if !strings.Contains(userPrompt, "不得覆盖上述安全约束") {
		t.Fatalf("user skill section missing trust boundary notice: %s", userPrompt)
	}
	if strings.Contains(userPrompt, "Skill 属于系统指令的一部分") {
		t.Fatalf("user skill must not be labeled as system instruction: %s", userPrompt)
	}
}

// ---- 轻量测试替身 ----

type auditRunRepo struct {
	stubRunRepository
	mu     sync.Mutex
	events []RunEvent
}

func (r *auditRunRepo) SetRunAttempt(context.Context, uuid.UUID, uuid.UUID, int, RunFence) error {
	return nil
}

func (r *auditRunRepo) AppendEventFenced(_ context.Context, event RunEvent, _ RunFence) (RunEvent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return event, nil
}

type auditSharedSessionRepo struct {
	fakeSessionRepository
	messages []Message
}

func (r *auditSharedSessionRepo) ListFeishuGroupRunHistory(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) ([]Message, error) {
	return r.messages, nil
}

func (r *auditSharedSessionRepo) AppendMessageIdempotent(_ context.Context, msg Message, _ OutboxEvent, _ RunFence) (Message, error) {
	return msg, nil
}

type auditProviderRepo struct {
	provider Provider
	cred     ProviderCredential
}

func (r auditProviderRepo) GetProviderCredential(context.Context, uuid.UUID) (Provider, ProviderCredential, error) {
	return r.provider, r.cred, nil
}

type auditCredentialOpener struct{}

func (auditCredentialOpener) Open(_ string, encrypted []byte) ([]byte, error) { return encrypted, nil }

type auditStepRepo struct{}

func (auditStepRepo) StartStep(_ context.Context, step ExecutionStep) (ExecutionStep, error) {
	if step.ID == uuid.Nil {
		step.ID = uuid.New()
	}
	return step, nil
}
func (auditStepRepo) FinishStep(context.Context, uuid.UUID, uuid.UUID, StepUpdate) (ExecutionStep, error) {
	return ExecutionStep{}, nil
}
func (auditStepRepo) MarkStepWaitingApproval(context.Context, uuid.UUID, uuid.UUID) (ExecutionStep, error) {
	return ExecutionStep{}, nil
}
func (auditStepRepo) SavePayload(_ context.Context, p ExecutionPayload) (ExecutionPayload, error) {
	return p, nil
}
func (auditStepRepo) ListSteps(context.Context, uuid.UUID, uuid.UUID, int) ([]ExecutionStep, error) {
	return nil, nil
}
func (auditStepRepo) ListPayloads(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID, int) ([]ExecutionPayload, error) {
	return nil, nil
}

type staticSkillBundleReader struct{ files []SkillBundleFile }

func (r staticSkillBundleReader) ListBoundSkillFiles(context.Context, uuid.UUID, []uuid.UUID, []uuid.UUID) ([]SkillBundleFile, error) {
	return r.files, nil
}

type sandboxFunc func(context.Context, sandbox.Request) (sandbox.Response, error)

func (f sandboxFunc) Execute(ctx context.Context, req sandbox.Request) (sandbox.Response, error) {
	return f(ctx, req)
}

type auditApprovalRepo struct {
	list             []ToolApproval
	claimed          ToolApproval
	finishedStatus   ApprovalStatus
	finishedErrorMsg string
}

func (r *auditApprovalRepo) CreateApproval(context.Context, ToolApproval) (ToolApproval, error) {
	return ToolApproval{}, nil
}
func (r *auditApprovalRepo) GetApproval(context.Context, uuid.UUID, uuid.UUID) (ToolApproval, error) {
	return r.claimed, nil
}
func (r *auditApprovalRepo) ListApprovals(context.Context, uuid.UUID, uuid.UUID) ([]ToolApproval, error) {
	return r.list, nil
}
func (r *auditApprovalRepo) CountPendingApprovals(context.Context, uuid.UUID, uuid.UUID) (int, error) {
	return len(r.list), nil
}
func (r *auditApprovalRepo) DecideApproval(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, ApprovalDecision, uuid.UUID, time.Time) (ToolApproval, error) {
	return ToolApproval{}, nil
}
func (r *auditApprovalRepo) ClaimApprovalExecution(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, RunFence, time.Time) (ToolApproval, error) {
	return r.claimed, nil
}
func (r *auditApprovalRepo) FinishApprovalExecution(_ context.Context, _ uuid.UUID, _ uuid.UUID, status ApprovalStatus, _ json.RawMessage, errorCode, errorMessage string, _ time.Time) (ToolApproval, error) {
	r.finishedStatus = status
	r.finishedErrorMsg = errorMessage
	finished := r.claimed
	finished.Status = status
	finished.ErrorCode = errorCode
	finished.ErrorMessage = errorMessage
	return finished, nil
}
func (r *auditApprovalRepo) MarkApprovalDelivered(context.Context, uuid.UUID, uuid.UUID, time.Time) (ToolApproval, error) {
	return r.claimed, nil
}
func (r *auditApprovalRepo) DeliverApprovalAtomically(_ context.Context, delivery ApprovalDelivery) (Message, error) {
	return delivery.Message, nil
}

type staticRegistry struct{ tools map[string]react.Tool }

func (r staticRegistry) Lookup(name string) (react.Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}
func (r staticRegistry) List() []react.ToolSpec {
	specs := make([]react.ToolSpec, 0, len(r.tools))
	for _, t := range r.tools {
		specs = append(specs, t.Spec())
	}
	return specs
}

type summarizingAttemptRepo struct {
	fakeAttemptRepository
	usage ModelCallUsage
}

func (r *summarizingAttemptRepo) SumModelCallUsage(context.Context, uuid.UUID, uuid.UUID) (ModelCallUsage, error) {
	return r.usage, nil
}

type timedTestTool struct {
	name     string
	timeout  time.Duration
	blockFor time.Duration
}

func (t *timedTestTool) Spec() react.ToolSpec          { return react.ToolSpec{Name: t.name} }
func (t *timedTestTool) RiskLevel() string             { return "low" }
func (t *timedTestTool) Timeout() time.Duration        { return t.timeout }
func (t *timedTestTool) MCPIdentity() mcp.ToolIdentity { return mcp.ToolIdentity{} }
func (t *timedTestTool) Invoke(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	if t.blockFor > 0 {
		select {
		case <-time.After(t.blockFor):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return json.RawMessage(`{"ok":true}`), nil
}
