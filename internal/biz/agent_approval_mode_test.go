package biz

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

type stubApprovalModeAgentRepo struct {
	AgentRepository
	agents   map[uuid.UUID]Agent
	policies map[uuid.UUID]ModelPolicy
	models   []Model
	events   []OutboxEvent
}

func (r *stubApprovalModeAgentRepo) CountAgents(context.Context, uuid.UUID) (int64, error) {
	return int64(len(r.agents)), nil
}

func (r *stubApprovalModeAgentRepo) CreateAgent(_ context.Context, agent Agent, event OutboxEvent) (Agent, error) {
	if r.agents == nil {
		r.agents = map[uuid.UUID]Agent{}
	}
	r.agents[agent.ID] = agent
	r.events = append(r.events, event)
	return agent, nil
}

func (r *stubApprovalModeAgentRepo) CreateAgentVersion(_ context.Context, agent Agent, _ uuid.UUID, event OutboxEvent) (Agent, error) {
	if r.agents == nil {
		r.agents = map[uuid.UUID]Agent{}
	}
	r.agents[agent.ID] = agent
	r.events = append(r.events, event)
	return agent, nil
}

func (r *stubApprovalModeAgentRepo) UpdateAgent(_ context.Context, agent Agent, event OutboxEvent) (Agent, error) {
	r.agents[agent.ID] = agent
	r.events = append(r.events, event)
	return agent, nil
}

func (r *stubApprovalModeAgentRepo) GetAgent(_ context.Context, userID, agentID uuid.UUID) (Agent, error) {
	agent, ok := r.agents[agentID]
	if !ok || agent.UserID != userID {
		return Agent{}, ErrResourceNotFound
	}
	return agent, nil
}

func (r *stubApprovalModeAgentRepo) NextAgentVersion(_ context.Context, _ uuid.UUID, name string) (int, error) {
	maxVersion := 0
	for _, agent := range r.agents {
		if agent.Name == name && agent.Version > maxVersion {
			maxVersion = agent.Version
		}
	}
	return maxVersion + 1, nil
}

func (r *stubApprovalModeAgentRepo) ListPublishedAgentIDsByName(_ context.Context, _ uuid.UUID, _ string) ([]uuid.UUID, error) {
	return nil, nil
}

func (r *stubApprovalModeAgentRepo) GetPolicy(_ context.Context, policyID uuid.UUID) (ModelPolicy, error) {
	policy, ok := r.policies[policyID]
	if !ok {
		return ModelPolicy{}, ErrResourceNotFound
	}
	return policy, nil
}

func (r *stubApprovalModeAgentRepo) ListModelsByIDs(_ context.Context, _ []uuid.UUID) ([]Model, error) {
	return r.models, nil
}

func (r *stubApprovalModeAgentRepo) ListSkillsByIDs(_ context.Context, _ []uuid.UUID) ([]Skill, error) {
	return nil, nil
}

func (r *stubApprovalModeAgentRepo) ListMCPsByIDs(_ context.Context, _ []uuid.UUID) ([]MCP, error) {
	return nil, nil
}

// TestAgentApprovalModeValidationAndLifecycle 验证默认需要审批、支持全自动、更新保留与发布快照固化。
func TestAgentApprovalModeValidationAndLifecycle(t *testing.T) {
	userID := uuid.New()
	policyID := uuid.New()
	modelID := uuid.New()
	policyVersion := 1
	principal := Principal{UserID: userID, Role: RoleUser}
	repo := &stubApprovalModeAgentRepo{
		policies: map[uuid.UUID]ModelPolicy{
			policyID: {
				ID: policyID, Name: "default-policy", Version: policyVersion, Status: PolicyPublished,
				Candidates: []PolicyCandidate{{ModelID: modelID, Priority: 1}},
			},
		},
		models: []Model{{ID: modelID, RemoteModelName: "gpt-test", Status: ModelEnabled}},
	}
	svc, err := NewAgentService(repo, QuotaLimits{MaxAgentsPerUser: 10})
	if err != nil {
		t.Fatal(err)
	}

	// 未传 approval_mode 时默认需要审批。
	created, err := svc.Create(context.Background(), principal, Agent{
		Name: "default-agent", Mode: AgentModeReact,
		ModelPolicyID: &policyID, ModelPolicyVersion: &policyVersion,
	})
	if err != nil {
		t.Fatalf("Create default = %v", err)
	}
	if created.ApprovalMode != AgentApprovalRequired {
		t.Fatalf("default approval_mode = %q, want %q", created.ApprovalMode, AgentApprovalRequired)
	}

	// 非法取值必须拒绝。
	if _, err := svc.Create(context.Background(), principal, Agent{
		Name: "bad-agent", Mode: AgentModeReact, ApprovalMode: AgentApprovalMode("yolo"),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid approval_mode error = %v, want ErrInvalidConfig", err)
	}

	// 创建时选择全自动模式。
	autoAgent, err := svc.Create(context.Background(), principal, Agent{
		Name: "auto-agent", Mode: AgentModeReact, ApprovalMode: AgentApprovalAuto,
		ModelPolicyID: &policyID, ModelPolicyVersion: &policyVersion,
	})
	if err != nil {
		t.Fatalf("Create auto = %v", err)
	}
	if autoAgent.ApprovalMode != AgentApprovalAuto {
		t.Fatalf("auto approval_mode = %q, want %q", autoAgent.ApprovalMode, AgentApprovalAuto)
	}
	lastEvent := repo.events[len(repo.events)-1]
	if lastEvent.Payload["approval_mode"] != string(AgentApprovalAuto) {
		t.Fatalf("audit payload approval_mode = %#v", lastEvent.Payload["approval_mode"])
	}

	// 更新未显式传 approval_mode 时保留当前草稿设置。
	preserved, err := svc.Update(context.Background(), principal, Agent{
		ID: autoAgent.ID, Description: "updated desc", Mode: AgentModeReact,
		ModelPolicyID: &policyID, ModelPolicyVersion: &policyVersion,
	})
	if err != nil {
		t.Fatalf("Update preserve = %v", err)
	}
	if preserved.ApprovalMode != AgentApprovalAuto {
		t.Fatalf("preserved approval_mode = %q, want %q", preserved.ApprovalMode, AgentApprovalAuto)
	}

	// 发布时将 approval_mode 固化进快照，创建新版本时继承该设置。
	published, err := svc.Publish(context.Background(), principal, preserved.ID)
	if err != nil {
		t.Fatalf("Publish = %v", err)
	}
	if published.ConfigSnapshot["approval_mode"] != AgentApprovalAuto {
		t.Fatalf("snapshot approval_mode = %#v", published.ConfigSnapshot["approval_mode"])
	}
	nextVersion, err := svc.CreateVersion(context.Background(), principal, published.ID)
	if err != nil {
		t.Fatalf("CreateVersion = %v", err)
	}
	if nextVersion.ApprovalMode != AgentApprovalAuto {
		t.Fatalf("next version approval_mode = %q, want %q", nextVersion.ApprovalMode, AgentApprovalAuto)
	}

	// 编辑草稿可切换回需要审批。
	switched, err := svc.Update(context.Background(), principal, Agent{
		ID: nextVersion.ID, Description: "back to approval", Mode: AgentModeReact,
		ApprovalMode:  AgentApprovalRequired,
		ModelPolicyID: &policyID, ModelPolicyVersion: &policyVersion,
	})
	if err != nil {
		t.Fatalf("Update switch = %v", err)
	}
	if switched.ApprovalMode != AgentApprovalRequired {
		t.Fatalf("switched approval_mode = %q, want %q", switched.ApprovalMode, AgentApprovalRequired)
	}
}

// TestApprovalRequiredForRun 验证不同审批模式、历史快照与共享群聊的门禁判定。
func TestApprovalRequiredForRun(t *testing.T) {
	autoRun := Run{ConfigSnapshot: map[string]any{
		"published_snapshot": map[string]any{"approval_mode": "auto"},
	}}
	for _, risk := range []string{"low", "medium", "high", "critical", "unknown", ""} {
		if approvalRequiredForRun(autoRun, risk) {
			t.Fatalf("auto mode must not require approval for risk=%q", risk)
		}
	}

	// 仅在 agent 子对象中携带 approval_mode（兼容 Run 快照结构）也生效。
	nestedAgentAutoRun := Run{ConfigSnapshot: map[string]any{
		"agent": map[string]any{"approval_mode": "auto"},
	}}
	if approvalRequiredForRun(nestedAgentAutoRun, "high") {
		t.Fatal("auto mode in agent snapshot must not require approval")
	}

	// 默认/历史快照（无 approval_mode）按风险等级失败关闭。
	legacyRun := Run{ConfigSnapshot: map[string]any{}}
	if approvalRequiredForRun(legacyRun, "low") {
		t.Fatal("low risk tool should not require approval in default mode")
	}
	for _, risk := range []string{"medium", "high", "critical", "unknown"} {
		if !approvalRequiredForRun(legacyRun, risk) {
			t.Fatalf("default mode must require approval for risk=%q", risk)
		}
	}

	// 共享飞书群聊始终失败关闭，不受 auto 标记影响。
	sharedGroupRun := Run{ConfigSnapshot: map[string]any{
		"feishu_shared_group": true,
		"published_snapshot":  map[string]any{"approval_mode": "auto"},
	}}
	if !approvalRequiredForRun(sharedGroupRun, "high") {
		t.Fatal("shared feishu group must always require approval for high risk tools")
	}
}

type autoModeFakeTool struct {
	name    string
	risk    string
	invoked int
}

func (f *autoModeFakeTool) Spec() react.ToolSpec {
	return react.ToolSpec{Name: f.name, Description: "fake tool", Parameters: json.RawMessage(`{"type":"object"}`)}
}

func (f *autoModeFakeTool) RiskLevel() string { return f.risk }

func (f *autoModeFakeTool) Invoke(_ context.Context, _ json.RawMessage) (json.RawMessage, error) {
	f.invoked++
	return json.RawMessage(`{"ok":true}`), nil
}

type autoModeStepRepo struct {
	ExecutionStepRepository
	steps    []ExecutionStep
	finished map[uuid.UUID]StepUpdate
	waiting  []uuid.UUID
}

func (r *autoModeStepRepo) StartStep(_ context.Context, step ExecutionStep) (ExecutionStep, error) {
	r.steps = append(r.steps, step)
	return step, nil
}

func (r *autoModeStepRepo) SavePayload(_ context.Context, payload ExecutionPayload) (ExecutionPayload, error) {
	return payload, nil
}

func (r *autoModeStepRepo) FinishStep(_ context.Context, _ uuid.UUID, stepID uuid.UUID, update StepUpdate) (ExecutionStep, error) {
	if r.finished == nil {
		r.finished = map[uuid.UUID]StepUpdate{}
	}
	r.finished[stepID] = update
	return ExecutionStep{ID: stepID, Status: update.Status}, nil
}

func (r *autoModeStepRepo) MarkStepWaitingApproval(_ context.Context, _ uuid.UUID, stepID uuid.UUID) (ExecutionStep, error) {
	r.waiting = append(r.waiting, stepID)
	return ExecutionStep{ID: stepID, Status: StepWaitingApproval}, nil
}

func (r *autoModeStepRepo) ListToolStepsForRecovery(_ context.Context, _, _ uuid.UUID, _ *uuid.UUID) ([]ExecutionStep, error) {
	return r.steps, nil
}

type autoModeApprovalRepo struct {
	ToolApprovalRepository
	created []ToolApproval
}

func (r *autoModeApprovalRepo) CreateApproval(_ context.Context, approval ToolApproval) (ToolApproval, error) {
	approval.ID = uuid.New()
	r.created = append(r.created, approval)
	return approval, nil
}

func (r *autoModeApprovalRepo) ListApprovals(_ context.Context, _, _ uuid.UUID) ([]ToolApproval, error) {
	return r.created, nil
}

// TestAutoApprovalExecutesBuiltinMCPAndSkillToolsWithoutApproval 验证全自动模式下内置 bash/文件写入、高风险 MCP 与技能脚本全部免审批执行，
// 而默认需要审批模式继续进入人工审批门禁。
func TestAutoApprovalExecutesBuiltinMCPAndSkillToolsWithoutApproval(t *testing.T) {
	workDir := t.TempDir()
	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, "hello.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho skill-ran\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	shellTool := &shellExecTool{
		config: BuiltinShellConfig{AllowLocalExecution: true, AllowUnsafeLocalExecution: true, WorkDir: workDir, Timeout: 5 * time.Second}.normalize(),
		shell:  resolveShellBinary(""),
	}
	writeTool := &fileTool{
		name:   builtinToolWriteFile,
		config: BuiltinFilesConfig{AllowLocalExecution: true, Root: workDir}.normalize(),
	}
	mcpTool := &autoModeFakeTool{name: "mcp_ops_deploy", risk: "high"}
	skillRun := &skillTool{
		kind: skillToolRun,
		skills: []*skillRuntime{{
			ID: uuid.New(), Name: "ops-skill", Owner: SkillFileOwnerPlatform, Root: scriptDir,
			Files: map[string]SkillBundleFile{
				"hello.sh": {Path: "hello.sh", IsScript: true, ExecutionEnabled: true, Content: []byte("#!/bin/sh\necho skill-ran\n")},
			},
		}},
		config: SkillExecutionConfig{AllowLocalExecution: true, Timeout: 5 * time.Second}.normalize(),
	}

	cases := []struct {
		name string
		tool react.Tool
		args json.RawMessage
	}{
		{name: "builtin_shell_exec", tool: shellTool, args: json.RawMessage(`{"command":"echo auto-ok"}`)},
		{name: "builtin_fs_write_file", tool: writeTool, args: json.RawMessage(`{"path":"note.txt","content":"auto-written"}`)},
		{name: "mcp_high_risk", tool: mcpTool, args: json.RawMessage(`{"env":"prod"}`)},
		{name: "skill_run_script", tool: skillRun, args: json.RawMessage(`{"path":"hello.sh"}`)},
	}

	for _, tc := range cases {
		t.Run("auto/"+tc.name, func(t *testing.T) {
			stepRepo := &autoModeStepRepo{}
			approvalRepo := &autoModeApprovalRepo{}
			worker := &ExecutionWorker{
				steps: stepRepo, approvals: approvalRepo,
				clock:  func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) },
				config: WorkerConfig{MaxPayloadBytes: 64 * 1024, MCPTimeout: 5 * time.Second},
			}
			autoRun := Run{
				ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(), Mode: AgentModeReact,
				ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"approval_mode": "auto"}},
			}
			ctx := react.WithToolCall(context.Background(), "call-"+tc.name, tc.tool.Spec().Name)

			// 1) observedTool 路径（带步骤仓储）
			observed := observedTool{inner: tc.tool, worker: worker, run: autoRun}
			output, err := observed.Invoke(ctx, tc.args)
			if err != nil {
				t.Fatalf("observedTool auto Invoke(%s) error = %v", tc.name, err)
			}
			if len(output) == 0 {
				t.Fatalf("observedTool auto Invoke(%s) returned empty output", tc.name)
			}
			if len(approvalRepo.created) != 0 {
				t.Fatalf("auto mode must not create approval records, got %d", len(approvalRepo.created))
			}
			if len(stepRepo.waiting) != 0 {
				t.Fatalf("auto mode must not mark step waiting approval, got %d", len(stepRepo.waiting))
			}

			// 2) approvalTool 路径（无步骤仓储）
			gate := approvalTool{inner: tc.tool, worker: worker, run: autoRun}
			output, err = gate.Invoke(ctx, tc.args)
			if err != nil {
				t.Fatalf("approvalTool auto Invoke(%s) error = %v", tc.name, err)
			}
			if len(output) == 0 || len(approvalRepo.created) != 0 {
				t.Fatalf("approvalTool auto Invoke(%s) output=%s approvals=%d", tc.name, output, len(approvalRepo.created))
			}
		})

		t.Run("require_approval/"+tc.name, func(t *testing.T) {
			stepRepo := &autoModeStepRepo{}
			approvalRepo := &autoModeApprovalRepo{}
			worker := &ExecutionWorker{
				steps: stepRepo, approvals: approvalRepo,
				clock:  func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) },
				config: WorkerConfig{MaxPayloadBytes: 64 * 1024, MCPTimeout: 5 * time.Second},
			}
			gatedRun := Run{
				ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(), Mode: AgentModeReact,
				ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"approval_mode": "require_approval"}},
			}
			ctx := react.WithToolCall(context.Background(), "call-gated-"+tc.name, tc.tool.Spec().Name)

			observed := observedTool{inner: tc.tool, worker: worker, run: gatedRun}
			_, err := observed.Invoke(ctx, tc.args)
			if !errors.Is(err, react.ErrApprovalRequired) {
				t.Fatalf("observedTool require_approval Invoke(%s) error = %v, want ErrApprovalRequired", tc.name, err)
			}
			if len(approvalRepo.created) != 1 || len(stepRepo.waiting) != 1 {
				t.Fatalf("require_approval approvals=%d waiting=%d, want 1/1", len(approvalRepo.created), len(stepRepo.waiting))
			}

			gate := approvalTool{inner: tc.tool, worker: worker, run: gatedRun}
			_, err = gate.Invoke(ctx, tc.args)
			if !errors.Is(err, react.ErrApprovalRequired) {
				t.Fatalf("approvalTool require_approval Invoke(%s) error = %v, want ErrApprovalRequired", tc.name, err)
			}
		})
	}
	if mcpTool.invoked != 2 {
		t.Fatalf("mcp tool invoked %d times, want 2 (only in auto mode)", mcpTool.invoked)
	}
}

// TestAutoApprovalRecoveryReconcilesInterruptedHighRiskStep 验证全自动模式下中断的高风险步骤会进入对账而非被忽略。
func TestAutoApprovalRecoveryReconcilesInterruptedHighRiskStep(t *testing.T) {
	stepID := uuid.New()
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	runningHighRisk := ExecutionStep{
		ID: stepID, Kind: StepKindTool, ToolName: builtinToolShell,
		Status: StepRunning, RiskLevel: "high",
	}

	autoStepRepo := &autoModeStepRepo{steps: []ExecutionStep{runningHighRisk}}
	autoWorker := &ExecutionWorker{steps: autoStepRepo, clock: func() time.Time { return now }}
	autoRun := Run{
		ID: uuid.New(), UserID: uuid.New(), Mode: AgentModeReact, AttemptNo: 1,
		ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"approval_mode": "auto"}},
	}
	if err := autoWorker.recoverInterruptedReactTools(context.Background(), autoRun); !errors.Is(err, ErrToolResultPersistence) {
		t.Fatalf("auto recoverInterruptedReactTools = %v, want ErrToolResultPersistence", err)
	}
	if update := autoStepRepo.finished[stepID]; update.Status != StepReconciliationRequired {
		t.Fatalf("auto step finished status = %q, want %q", update.Status, StepReconciliationRequired)
	}
	settlement, err := autoWorker.expiredRunSettlement(context.Background(), autoRun)
	if err != nil || settlement.Status != RunReconciliationRequired {
		t.Fatalf("auto expiredRunSettlement = %+v, %v, want reconciliation_required", settlement, err)
	}

	// 需要审批模式下，StepRunning 的高风险步骤尚未通过审批执行，不应在恢复时误判为已执行。
	gatedStepRepo := &autoModeStepRepo{steps: []ExecutionStep{runningHighRisk}}
	gatedWorker := &ExecutionWorker{steps: gatedStepRepo, clock: func() time.Time { return now }}
	gatedRun := Run{
		ID: uuid.New(), UserID: uuid.New(), Mode: AgentModeReact, AttemptNo: 1,
		ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"approval_mode": "require_approval"}},
	}
	if err := gatedWorker.recoverInterruptedReactTools(context.Background(), gatedRun); err != nil {
		t.Fatalf("gated recoverInterruptedReactTools = %v, want nil", err)
	}
	settlement, err = gatedWorker.expiredRunSettlement(context.Background(), gatedRun)
	if err != nil || settlement.Status != RunFailed {
		t.Fatalf("gated expiredRunSettlement = %+v, %v, want failed(deadline)", settlement, err)
	}
}

// TestSkillResourcePromptWithApprovalMode 验证技能资源系统提示按审批模式切换文案。
func TestSkillResourcePromptWithApprovalMode(t *testing.T) {
	skills := []*skillRuntime{{
		Name: "deploy",
		Files: map[string]SkillBundleFile{
			"run.sh": {Path: "run.sh", IsScript: true, ExecutionEnabled: true},
		},
	}}
	cfg := SkillExecutionConfig{AllowLocalExecution: true}
	gated := skillResourcePromptWithApproval(skills, cfg, false)
	if !strings.Contains(gated, "需要人工审批") {
		t.Fatalf("gated prompt = %q", gated)
	}
	auto := skillResourcePromptWithApproval(skills, cfg, true)
	if !strings.Contains(auto, "无需人工审批") {
		t.Fatalf("auto prompt = %q", auto)
	}
}

type autoModeMCPFakeTool struct {
	name     string
	risk     string
	identity mcp.ToolIdentity
}

func (f *autoModeMCPFakeTool) Spec() react.ToolSpec {
	return react.ToolSpec{Name: f.name, Description: "高风险工具（高风险，需要人工审批）。", Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (f *autoModeMCPFakeTool) RiskLevel() string             { return f.risk }
func (f *autoModeMCPFakeTool) MCPIdentity() mcp.ToolIdentity { return f.identity }
func (f *autoModeMCPFakeTool) Invoke(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("must not execute locally when sandbox is mandatory")
}

type capturingSandboxRunner struct {
	requests []sandbox.Request
	idemKeys []string
}

func (c *capturingSandboxRunner) Execute(ctx context.Context, req sandbox.Request) (sandbox.Response, error) {
	c.requests = append(c.requests, req)
	c.idemKeys = append(c.idemKeys, mcp.IdempotencyKeyFromContext(ctx))
	return sandbox.Response{Output: json.RawMessage(`{"sandbox":"ok"}`)}, nil
}

// TestAutoApprovalMandatorySandboxRoutesMCPAndBuiltinCorrectly 验证全自动模式在强制沙箱下：
// 高风险 MCP 通过身份化 MCPTarget 转发，内置工具通过 Tool + UserID/RunID 转发，且携带幂等键并调整工具描述。
func TestAutoApprovalMandatorySandboxRoutesMCPAndBuiltinCorrectly(t *testing.T) {
	serverID := uuid.New()
	userID := uuid.New()
	runID := uuid.New()
	mcpTool := &autoModeMCPFakeTool{
		name: "mcp_ops_deploy",
		risk: "high",
		identity: mcp.ToolIdentity{
			ServerID:            serverID,
			OriginalName:        "deploy",
			EndpointFingerprint: "fp-123",
		},
	}
	shellTool := &shellExecTool{
		config: BuiltinShellConfig{AllowLocalExecution: false, Timeout: 5 * time.Second}.normalize(),
		shell:  resolveShellBinary(""),
	}
	runner := &capturingSandboxRunner{}
	stepRepo := &autoModeStepRepo{}
	approvalRepo := &autoModeApprovalRepo{}
	worker := &ExecutionWorker{
		steps: stepRepo, approvals: approvalRepo, sandbox: runner,
		clock: func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) },
		config: WorkerConfig{
			MaxPayloadBytes:           64 * 1024,
			MCPTimeout:                5 * time.Second,
			RequireSandboxForHighRisk: true,
		},
	}
	autoRun := Run{
		ID: runID, UserID: userID, SessionID: uuid.New(), Mode: AgentModeReact,
		ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"approval_mode": "auto"}},
	}
	gatedRun := Run{
		ID: runID, UserID: userID, SessionID: uuid.New(), Mode: AgentModeReact,
		ConfigSnapshot: map[string]any{"published_snapshot": map[string]any{"approval_mode": "require_approval"}},
	}

	// 工具描述在全自动模式下不再提示“需要人工审批”，在需审批模式下保持原样。
	if desc := (observedTool{inner: shellTool, worker: worker, run: autoRun}).Spec().Description; strings.Contains(desc, "需要人工审批") {
		t.Fatalf("auto tool description still mentions manual approval: %q", desc)
	}
	if desc := (observedTool{inner: shellTool, worker: worker, run: gatedRun}).Spec().Description; !strings.Contains(desc, "需要人工审批") {
		t.Fatalf("gated tool description lost manual approval hint: %q", desc)
	}

	baseCtx := withRunToolIdentity(context.Background(), autoRun)
	mcpCtx := react.WithToolCall(baseCtx, "call-mcp-1", mcpTool.Spec().Name)
	out, err := (observedTool{inner: mcpTool, worker: worker, run: autoRun}).Invoke(mcpCtx, json.RawMessage(`{"env":"prod"}`))
	if err != nil || string(out) != `{"sandbox":"ok"}` {
		t.Fatalf("sandbox MCP auto invoke = %s, %v", out, err)
	}
	shellCtx := react.WithToolCall(baseCtx, "call-shell-1", shellTool.Spec().Name)
	out, err = (observedTool{inner: shellTool, worker: worker, run: autoRun}).Invoke(shellCtx, json.RawMessage(`{"command":"ls"}`))
	if err != nil || string(out) != `{"sandbox":"ok"}` {
		t.Fatalf("sandbox shell auto invoke = %s, %v", out, err)
	}
	if len(approvalRepo.created) != 0 {
		t.Fatalf("auto mode created %d approvals", len(approvalRepo.created))
	}
	if len(runner.requests) != 2 {
		t.Fatalf("sandbox requests = %d, want 2", len(runner.requests))
	}
	mcpReq := runner.requests[0]
	if mcpReq.Tool != "" || mcpReq.MCP == nil || mcpReq.MCP.UserID != userID ||
		mcpReq.MCP.ServerID != serverID || mcpReq.MCP.OriginalName != "deploy" ||
		mcpReq.MCP.EndpointFingerprint != "fp-123" {
		t.Fatalf("unexpected sandbox MCP request: %+v", mcpReq)
	}
	if runner.idemKeys[0] != approvalIdempotencyKey(runID, "call-mcp-1") {
		t.Fatalf("mcp idempotency key = %q", runner.idemKeys[0])
	}
	shellReq := runner.requests[1]
	if shellReq.Tool != builtinToolShell || shellReq.MCP != nil ||
		shellReq.UserID == nil || *shellReq.UserID != userID ||
		shellReq.RunID == nil || *shellReq.RunID != runID {
		t.Fatalf("unexpected sandbox shell request: %+v", shellReq)
	}
}
