package biz

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/Mark-Panda/harness-agent/pkg/skillpkg"
	"github.com/google/uuid"
)

type fakeLifecycleSandbox struct {
	supportsSkills bool
	requests       []sandbox.Request
	released       [][2]uuid.UUID
	releasedUsers  []uuid.UUID
	lastDeadline   time.Time
}

func (f *fakeLifecycleSandbox) SupportsSkillScripts() bool { return f.supportsSkills }

func (f *fakeLifecycleSandbox) Execute(ctx context.Context, req sandbox.Request) (sandbox.Response, error) {
	if deadline, ok := ctx.Deadline(); ok {
		f.lastDeadline = deadline
	}
	f.requests = append(f.requests, req)
	return sandbox.Response{Output: json.RawMessage(`{"status":"ok","exit_code":0,"output":"from-opensandbox"}`)}, nil
}

func (f *fakeLifecycleSandbox) ReleaseSession(_ context.Context, userID, sessionID uuid.UUID) error {
	f.released = append(f.released, [2]uuid.UUID{userID, sessionID})
	return nil
}

func (f *fakeLifecycleSandbox) ReleaseUser(_ context.Context, userID uuid.UUID) error {
	f.releasedUsers = append(f.releasedUsers, userID)
	return nil
}

func (f *fakeLifecycleSandbox) Close(context.Context) error { return nil }

var _ sandbox.LifecycleRunner = (*fakeLifecycleSandbox)(nil)

type fakeSkillBundleReaderForSandbox struct {
	files []SkillBundleFile
}

func (f fakeSkillBundleReaderForSandbox) ListBoundSkillFiles(context.Context, uuid.UUID, []uuid.UUID, []uuid.UUID) ([]SkillBundleFile, error) {
	return f.files, nil
}

// TestPrepareSkillToolsEnablesScriptExecutionWithOpenSandbox 验证强制沙箱模式下：
// 1) OpenSandbox 等支持技能脚本的 LifecycleRunner 允许暴露并通过沙箱执行 skill_run_script；
// 2) 不支持技能脚本的传统 Runner 保持失败关闭。
func TestPrepareSkillToolsEnablesScriptExecutionWithOpenSandbox(t *testing.T) {
	userID := uuid.New()
	sessionID := uuid.New()
	runID := uuid.New()
	skillID := uuid.New()
	files := []SkillBundleFile{{
		Owner: SkillFileOwnerPlatform, SkillID: skillID, SkillName: "deploy-skill",
		Path: "scripts/deploy.sh", MIME: "text/x-shellscript", IsScript: true, ExecutionEnabled: true,
		Content: []byte("#!/bin/sh\necho hello\n"), SizeBytes: 21,
	}}
	run := Run{
		ID: runID, UserID: userID, SessionID: sessionID, Mode: AgentModeReact,
		ConfigSnapshot: map[string]any{
			"published_snapshot": map[string]any{
				"approval_mode": "auto",
				"skills":        []map[string]any{{"id": skillID.String(), "name": "deploy-skill"}},
			},
		},
	}

	// 1) 支持技能脚本的 LifecycleRunner（如 OpenSandbox）：暴露 skill_run_script 且直通沙箱。
	osb := &fakeLifecycleSandbox{supportsSkills: true}
	worker := &ExecutionWorker{
		skillBundles: fakeSkillBundleReaderForSandbox{files: files},
		sandbox:      osb,
		steps:        &autoModeStepRepo{},
		approvals:    &autoModeApprovalRepo{},
		clock:        func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) },
		config: WorkerConfig{
			RequireSandboxForHighRisk: true,
			MaxPayloadBytes:           64 * 1024,
			MCPTimeout:                10 * time.Second,
			SkillExecution:            SkillExecutionConfig{Timeout: 5 * time.Second},
		},
	}
	registry, prompt, cleanup, err := worker.prepareSkillTools(context.Background(), run)
	if err != nil {
		t.Fatalf("prepareSkillTools err = %v", err)
	}
	defer cleanup()
	if !strings.Contains(prompt, "skill_run_script") {
		t.Fatalf("prompt missing skill_run_script: %q", prompt)
	}
	tool, ok := registry.Lookup("skill_run_script")
	if !ok {
		t.Fatal("expected skill_run_script to be registered when OpenSandbox supports skill scripts")
	}

	// 全自动模式下直接通过沙箱执行，并透传 UserID/SessionID/RunID 与技能包文件。
	ctx := react.WithToolCall(withRunToolIdentity(context.Background(), run), "call-skill-1", "skill_run_script")
	out, err := (observedTool{inner: tool, worker: worker, run: run}).Invoke(ctx, json.RawMessage(`{"path":"scripts/deploy.sh","args":["prod"]}`))
	if err != nil || !strings.Contains(string(out), "from-opensandbox") {
		t.Fatalf("sandbox skill_run_script = %s, %v", out, err)
	}
	if len(osb.requests) != 1 {
		t.Fatalf("sandbox requests = %d, want 1", len(osb.requests))
	}
	req := osb.requests[0]
	if req.SkillScript == nil || req.SkillScript.SkillID != skillID || req.SkillScript.Interpreter != skillpkg.Interpreter("scripts/deploy.sh") ||
		len(req.SkillScript.Files) != 1 || req.UserID == nil || *req.UserID != userID ||
		req.SessionID == nil || *req.SessionID != sessionID || req.RunID == nil || *req.RunID != runID {
		t.Fatalf("unexpected sandbox skill request: %+v", req)
	}

	// 2) 不支持技能脚本的传统沙箱：强制沙箱模式下必须继续禁止暴露与执行。
	legacy := &fakeLifecycleSandbox{supportsSkills: false}
	legacyWorker := &ExecutionWorker{
		skillBundles: fakeSkillBundleReaderForSandbox{files: files},
		sandbox:      legacy,
		config:       WorkerConfig{RequireSandboxForHighRisk: true},
	}
	legacyReg, _, legacyCleanup, err := legacyWorker.prepareSkillTools(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	defer legacyCleanup()
	if _, exists := legacyReg.Lookup("skill_run_script"); exists {
		t.Fatal("legacy sandbox must not expose skill_run_script")
	}
	if _, err := legacyWorker.invokeTool(ctx, tool, json.RawMessage(`{"path":"scripts/deploy.sh"}`)); !errors.Is(err, ErrSandboxRequired) {
		t.Fatalf("legacy sandbox invokeTool err = %v, want ErrSandboxRequired", err)
	}
}

type archiveOnlySessionRepo struct {
	SessionRepository
	session Session
}

func (r *archiveOnlySessionRepo) GetSession(context.Context, uuid.UUID, uuid.UUID) (Session, error) {
	return r.session, nil
}

func (r *archiveOnlySessionRepo) ArchiveSession(_ context.Context, session Session, _ OutboxEvent) (Session, error) {
	r.session = session
	return session, nil
}

// TestSessionArchiveReleasesSandbox 验证会话归档时主动释放关联的 OpenSandbox 实例。
func TestSessionArchiveReleasesSandbox(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	releaser := &fakeLifecycleSandbox{supportsSkills: true}
	repo := &archiveOnlySessionRepo{session: Session{ID: sessionID, UserID: userID, Status: SessionActive, Version: 1}}
	svc, err := NewSessionService(repo, QuotaLimits{MaxSessionsPerUser: 10}, WithSessionSandboxReleaser(releaser))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Archive(context.Background(), Principal{UserID: userID, Role: RoleUser}, sessionID); err != nil {
		t.Fatalf("Archive = %v", err)
	}
	if len(releaser.released) != 1 || releaser.released[0] != [2]uuid.UUID{userID, sessionID} {
		t.Fatalf("released = %v", releaser.released)
	}
}

type stubDeletionRepoForSandbox struct {
	request   DeletionRequest
	claimed   bool
	completed bool
	failed    bool
}

func (r *stubDeletionRepoForSandbox) Create(context.Context, DeletionRequest, OutboxEvent) (DeletionRequest, error) {
	return DeletionRequest{}, nil
}
func (r *stubDeletionRepoForSandbox) Get(context.Context, uuid.UUID, uuid.UUID) (DeletionRequest, error) {
	return DeletionRequest{}, nil
}
func (r *stubDeletionRepoForSandbox) List(context.Context, uuid.UUID, int, string) (Page[DeletionRequest], error) {
	return Page[DeletionRequest]{}, nil
}
func (r *stubDeletionRepoForSandbox) Claim(context.Context, string, time.Duration, time.Time) (DeletionRequest, bool, error) {
	if r.claimed {
		return DeletionRequest{}, false, nil
	}
	r.claimed = true
	return r.request, true, nil
}
func (r *stubDeletionRepoForSandbox) Renew(context.Context, uuid.UUID, string, int64, time.Duration, time.Time) error {
	return nil
}
func (r *stubDeletionRepoForSandbox) Complete(context.Context, uuid.UUID, string, int64, time.Time, OutboxEvent) error {
	r.completed = true
	return nil
}
func (r *stubDeletionRepoForSandbox) Fail(context.Context, uuid.UUID, string, int64, time.Time, string, time.Time) error {
	r.failed = true
	return nil
}

type stubDeletionExecutorForSandbox struct{}

func (stubDeletionExecutorForSandbox) DeleteSession(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (stubDeletionExecutorForSandbox) DeleteMemory(context.Context, uuid.UUID) error  { return nil }
func (stubDeletionExecutorForSandbox) DeleteAccount(context.Context, uuid.UUID) error { return nil }

type stubDeletionSandboxReleaser struct {
	sessionReleases [][2]uuid.UUID
	userReleases    []uuid.UUID
	err             error
}

func (s *stubDeletionSandboxReleaser) ReleaseSession(_ context.Context, userID, sessionID uuid.UUID) error {
	s.sessionReleases = append(s.sessionReleases, [2]uuid.UUID{userID, sessionID})
	return s.err
}

func (s *stubDeletionSandboxReleaser) ReleaseUser(_ context.Context, userID uuid.UUID) error {
	s.userReleases = append(s.userReleases, userID)
	return s.err
}

// TestDeletionWorkerReleasesSessionAndAccountSandboxes 验证删除会话与注销账号同步销毁关联沙箱，释放失败时退避重试。
func TestDeletionWorkerReleasesSessionAndAccountSandboxes(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()

	// 1) 删除会话：调用 ReleaseSession 并完成。
	repo := &stubDeletionRepoForSandbox{request: DeletionRequest{
		ID: uuid.New(), UserID: userID, ResourceType: DeletionResourceSession, ResourceID: sessionID.String(),
		Attempts: 1, MaxAttempts: 5, FencingToken: 1,
	}}
	releaser := &stubDeletionSandboxReleaser{}
	worker, err := NewDeletionWorker(DeletionWorkerDependencies{
		Requests: repo, Executor: stubDeletionExecutorForSandbox{}, Sandbox: releaser,
	}, DeletionWorkerConfig{WorkerID: "w1", Lease: time.Minute, Heartbeat: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = worker.ProcessOne(context.Background())
	if !repo.completed || len(releaser.sessionReleases) != 1 || releaser.sessionReleases[0] != [2]uuid.UUID{userID, sessionID} {
		t.Fatalf("session deletion completed=%v releases=%v", repo.completed, releaser.sessionReleases)
	}

	// 2) 注销账号：调用 ReleaseUser 并完成。
	accountRepo := &stubDeletionRepoForSandbox{request: DeletionRequest{
		ID: uuid.New(), UserID: userID, ResourceType: DeletionResourceAccount, ResourceID: userID.String(),
		Attempts: 1, MaxAttempts: 5, FencingToken: 1,
	}}
	accountWorker, err := NewDeletionWorker(DeletionWorkerDependencies{
		Requests: accountRepo, Executor: stubDeletionExecutorForSandbox{}, Sandbox: releaser,
	}, DeletionWorkerConfig{WorkerID: "w1", Lease: time.Minute, Heartbeat: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = accountWorker.ProcessOne(context.Background())
	if !accountRepo.completed || len(releaser.userReleases) != 1 || releaser.userReleases[0] != userID {
		t.Fatalf("account deletion completed=%v userReleases=%v", accountRepo.completed, releaser.userReleases)
	}

	// 3) 沙箱释放失败：不得标记完成，须走 Fail 重试。
	failRepo := &stubDeletionRepoForSandbox{request: DeletionRequest{
		ID: uuid.New(), UserID: userID, ResourceType: DeletionResourceAccount, ResourceID: userID.String(),
		Attempts: 1, MaxAttempts: 5, FencingToken: 1,
	}}
	failReleaser := &stubDeletionSandboxReleaser{err: errors.New("opensandbox unreachable")}
	failWorker, err := NewDeletionWorker(DeletionWorkerDependencies{
		Requests: failRepo, Executor: stubDeletionExecutorForSandbox{}, Sandbox: failReleaser,
	}, DeletionWorkerConfig{WorkerID: "w1", Lease: time.Minute, Heartbeat: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = failWorker.ProcessOne(context.Background())
	if failRepo.completed || !failRepo.failed {
		t.Fatalf("expected failed deletion on sandbox release error, completed=%v failed=%v", failRepo.completed, failRepo.failed)
	}
}

// TestWorkerConfiguredSandboxWithoutRequireColdStartGraceAndSharedGroupGuard 验证：
// 1) 配置了沙箱但未开启 RequireSandboxForHighRisk 时，高风险与内置工具仍路由到沙箱而非静默落回应用进程；
// 2) 沙箱调用上下文为冷启动预留 AcquireGrace，同时 request.TimeoutMS 保持工具自身超时；
// 3) 飞书共享群聊收窄工具后不暴露任何内置工具或高风险技能脚本（避免跨发言人沙箱分裂）。
func TestWorkerConfiguredSandboxWithoutRequireColdStartGraceAndSharedGroupGuard(t *testing.T) {
	userID, sessionID, runID := uuid.New(), uuid.New(), uuid.New()
	osb := &fakeLifecycleSandbox{supportsSkills: true}
	worker := &ExecutionWorker{
		sandbox: osb,
		config: WorkerConfig{
			RequireSandboxForHighRisk: false,
			MCPTimeout:                10 * time.Second,
			BuiltinTools: BuiltinToolConfig{
				Shell: BuiltinShellConfig{Enabled: true, Timeout: 8 * time.Second, MaxOutputBytes: 4096},
				Files: BuiltinFilesConfig{Enabled: true, MaxReadBytes: 4096, MaxWriteBytes: 4096, MaxResults: 20},
			},
		},
	}
	run := Run{ID: runID, UserID: userID, SessionID: sessionID}
	ctx := withRunToolIdentity(context.Background(), run)

	reg := newBuiltinToolRegistry(worker.config.BuiltinTools, make(chan struct{}, 1))
	shellTool, ok := reg.Lookup(builtinToolShell)
	if !ok {
		t.Fatal("shell_exec not registered")
	}
	before := time.Now()
	if _, err := worker.invokeTool(ctx, shellTool, json.RawMessage(`{"command":"echo hi"}`)); err != nil {
		t.Fatalf("invokeTool with configured unforced sandbox err = %v", err)
	}
	if len(osb.requests) != 1 || osb.requests[0].Tool != builtinToolShell || osb.requests[0].TimeoutMS != (8*time.Second).Milliseconds() {
		t.Fatalf("unexpected sandbox request: %+v", osb.requests)
	}
	// 上下文截止时间须大于 toolTimeout + AcquireGrace - 2s（扣除极短测试耗时），确保冷启动不吃掉工具超时。
	minExpected := before.Add(8*time.Second + sandbox.AcquireGrace - 2*time.Second)
	if osb.lastDeadline.Before(minExpected) {
		t.Fatalf("sandbox ctx deadline %v shorter than expected cold-start grace %v", osb.lastDeadline, minExpected)
	}

	// 飞书共享群聊收窄工具集：内置工具与高风险工具（含 skill_run_script）均被剔除。
	restricted := restrictSharedGroupTools(combineToolRegistries(reg, &fakeSharedGroupSkillRegistry{}))
	if _, exists := restricted.Lookup(builtinToolShell); exists {
		t.Fatal("shared group must not expose shell_exec")
	}
	if _, exists := restricted.Lookup(builtinToolReadFile); exists {
		t.Fatal("shared group must not expose fs_read_file")
	}
	if _, exists := restricted.Lookup(string(skillToolRun)); exists {
		t.Fatal("shared group must not expose skill_run_script")
	}
}

type fakeSharedGroupSkillRegistry struct{}

func (fakeSharedGroupSkillRegistry) Lookup(name string) (react.Tool, bool) {
	if name == string(skillToolRun) {
		return &skillTool{kind: skillToolRun}, true
	}
	return nil, false
}

func (fakeSharedGroupSkillRegistry) List() []react.ToolSpec {
	return []react.ToolSpec{(&skillTool{kind: skillToolRun}).Spec()}
}
