package biz

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

type pass3DirectMessageSessionRepo struct {
	SessionRepository
	messages    map[uuid.UUID]Message
	listCalled  int
	directCalls int
}

func (r *pass3DirectMessageSessionRepo) GetMessage(_ context.Context, userID, sessionID, messageID uuid.UUID) (Message, error) {
	r.directCalls++
	msg, ok := r.messages[messageID]
	if !ok || msg.UserID != userID || msg.SessionID != sessionID {
		return Message{}, ErrResourceNotFound
	}
	return msg, nil
}

func (r *pass3DirectMessageSessionRepo) ListMessages(_ context.Context, _, _ uuid.UUID, _ int, _ string) (Page[Message], error) {
	r.listCalled++
	return Page[Message]{}, nil
}

type pass3PagedSessionRepo struct {
	SessionRepository
	pages     map[string]Page[Message]
	listCalls int
}

func (r *pass3PagedSessionRepo) ListMessages(_ context.Context, _, _ uuid.UUID, _ int, cursor string) (Page[Message], error) {
	r.listCalls++
	return r.pages[cursor], nil
}

func TestResolveTriggerMessageUsesDirectFinder(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	targetID := uuid.New()
	assistantID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)

	repo := &pass3DirectMessageSessionRepo{
		messages: map[uuid.UUID]Message{
			targetID:    {ID: targetID, UserID: userID, SessionID: sessionID, Role: MessageUser, CreatedAt: now},
			assistantID: {ID: assistantID, UserID: userID, SessionID: sessionID, Role: MessageAssistant, CreatedAt: now},
		},
	}
	svc := &RunService{sessions: repo}

	gotID, gotAt, err := svc.resolveTriggerMessage(context.Background(), userID, sessionID, &targetID)
	if err != nil {
		t.Fatalf("resolveTriggerMessage() error = %v", err)
	}
	if gotID == nil || *gotID != targetID || gotAt == nil || !gotAt.Equal(now) {
		t.Fatalf("resolveTriggerMessage() = (%v, %v), want (%v, %v)", gotID, gotAt, targetID, now)
	}
	if repo.directCalls != 1 || repo.listCalled != 0 {
		t.Fatalf("directCalls=%d listCalled=%d, want 1 and 0", repo.directCalls, repo.listCalled)
	}

	if _, _, err := svc.resolveTriggerMessage(context.Background(), userID, sessionID, &assistantID); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("non-user trigger error = %v, want ErrInvalidConfig", err)
	}
	missingID := uuid.New()
	if _, _, err := svc.resolveTriggerMessage(context.Background(), userID, sessionID, &missingID); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing trigger error = %v, want ErrInvalidConfig", err)
	}
}

func TestResolveTriggerMessagePaginatesBeyondFirstPage(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	targetID := uuid.New()
	targetAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)

	// 第一页全是 25 条非用户消息（模拟多轮 ReAct 工具调用输出超过 20 条）。
	page1 := make([]Message, 0, 25)
	for i := 0; i < 25; i++ {
		role := MessageTool
		if i%2 == 0 {
			role = MessageAssistant
		}
		page1 = append(page1, Message{
			ID: uuid.New(), UserID: userID, SessionID: sessionID, Role: role,
			CreatedAt: targetAt.Add(time.Duration(i+1) * time.Second),
		})
	}
	repo := &pass3PagedSessionRepo{
		pages: map[string]Page[Message]{
			"":       {Items: page1, NextCursor: "page-2"},
			"page-2": {Items: []Message{{ID: targetID, UserID: userID, SessionID: sessionID, Role: MessageUser, CreatedAt: targetAt}}},
		},
	}
	svc := &RunService{sessions: repo}

	// 1. 显式传入超过首屏的触发消息 ID，应跨页命中。
	gotID, gotAt, err := svc.resolveTriggerMessage(context.Background(), userID, sessionID, &targetID)
	if err != nil {
		t.Fatalf("provided trigger across pages error = %v", err)
	}
	if gotID == nil || *gotID != targetID || gotAt == nil || !gotAt.Equal(targetAt) {
		t.Fatalf("provided trigger = (%v, %v), want (%v, %v)", gotID, gotAt, targetID, targetAt)
	}
	if repo.listCalls != 2 {
		t.Fatalf("listCalls = %d, want 2", repo.listCalls)
	}

	// 2. 缺省触发消息时，同样跨页找到最近一条用户消息。
	repo.listCalls = 0
	gotID, gotAt, err = svc.resolveTriggerMessage(context.Background(), userID, sessionID, nil)
	if err != nil {
		t.Fatalf("default trigger across pages error = %v", err)
	}
	if gotID == nil || *gotID != targetID || gotAt == nil || !gotAt.Equal(targetAt) {
		t.Fatalf("default trigger = (%v, %v), want (%v, %v)", gotID, gotAt, targetID, targetAt)
	}
	if repo.listCalls != 2 {
		t.Fatalf("listCalls = %d, want 2", repo.listCalls)
	}
}

func TestApprovalDeliveryContentIncludesBusinessResultAndErrorDetail(t *testing.T) {
	business := ToolApproval{
		Status:     ApprovalFailed,
		ErrorCode:  "tool_business_error",
		ResultJSON: json.RawMessage(`{"error":"insufficient_balance","needed":100}`),
	}
	if got := approvalDeliveryContent(business); got != `{"error":"insufficient_balance","needed":100}` {
		t.Fatalf("business error delivery = %s", got)
	}

	failedWithMsg := ToolApproval{
		Status:       ApprovalFailed,
		ErrorCode:    "tool_timeout",
		ErrorMessage: "工具执行超时",
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(approvalDeliveryContent(failedWithMsg)), &payload); err != nil {
		t.Fatalf("unmarshal failed delivery: %v", err)
	}
	if payload["error"] != "tool_timeout" || payload["detail"] != "工具执行超时" {
		t.Fatalf("failed delivery payload = %#v", payload)
	}
}

type pass3DecideRunRepo struct {
	RunRepository
	run            Run
	events         []RunEvent
	appendConflict bool
	resumeCalls    int
	resumeErr      error
}

func (r *pass3DecideRunRepo) GetRun(_ context.Context, _, _ uuid.UUID) (Run, error) {
	return r.run, nil
}

func (r *pass3DecideRunRepo) AppendEvent(_ context.Context, event RunEvent) (RunEvent, error) {
	r.events = append(r.events, event)
	if r.appendConflict {
		return RunEvent{}, ErrResourceConflict
	}
	return event, nil
}

func (r *pass3DecideRunRepo) ResumeRun(_ context.Context, _, _ uuid.UUID, _ time.Time) (Run, error) {
	r.resumeCalls++
	if r.resumeErr != nil {
		return Run{}, r.resumeErr
	}
	resumed := r.run
	resumed.Status = RunRunning
	return resumed, nil
}

type pass3DecideApprovalRepo struct {
	ToolApprovalRepository
	approval ToolApproval
	pending  int
}

func (r *pass3DecideApprovalRepo) GetApproval(_ context.Context, _, _ uuid.UUID) (ToolApproval, error) {
	return r.approval, nil
}

func (r *pass3DecideApprovalRepo) DecideApproval(_ context.Context, _, _, _ uuid.UUID, decision ApprovalDecision, _ uuid.UUID, _ time.Time) (ToolApproval, error) {
	out := r.approval
	if decision == ApprovalDecisionApprove {
		out.Status = ApprovalApproved
	} else {
		out.Status = ApprovalDenied
	}
	return out, nil
}

func (r *pass3DecideApprovalRepo) CountPendingApprovals(_ context.Context, _, _ uuid.UUID) (int, error) {
	return r.pending, nil
}

type pass3Enqueuer struct {
	calls int
}

func (e *pass3Enqueuer) EnqueueRun(_ context.Context, _, _ uuid.UUID, _ time.Time) error {
	e.calls++
	return nil
}

func TestDecideApprovalIdempotentEventIDAndConcurrentResume(t *testing.T) {
	userID, runID, approvalID := uuid.New(), uuid.New(), uuid.New()
	runRepo := &pass3DecideRunRepo{
		// 模拟 GetRun 读取时还是 running，但审批提交期间 Worker 并发暂停为 waiting_approval。
		run: Run{ID: runID, UserID: userID, Status: RunRunning},
	}
	approvalRepo := &pass3DecideApprovalRepo{
		approval: ToolApproval{
			ID: approvalID, RunID: runID, UserID: userID,
			ToolCallID: "call-1", ToolName: "mcp_danger", Status: ApprovalPending,
		},
		pending: 0,
	}
	enqueuer := &pass3Enqueuer{}
	svc, err := NewRunService(runRepo, &pass3PagedSessionRepo{}, WithToolApprovals(approvalRepo), WithRunEnqueuer(enqueuer))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.DecideApproval(context.Background(), Principal{UserID: userID}, runID, approvalID, "approve"); err != nil {
		t.Fatalf("first DecideApproval() error = %v", err)
	}
	if runRepo.resumeCalls != 1 {
		t.Fatalf("resumeCalls = %d, want 1 even when initial run.Status was running", runRepo.resumeCalls)
	}
	if enqueuer.calls != 1 {
		t.Fatalf("enqueuer calls = %d, want 1", enqueuer.calls)
	}
	if len(runRepo.events) != 1 || runRepo.events[0].EventID == uuid.Nil {
		t.Fatalf("expected deterministic non-nil EventID, got %#v", runRepo.events)
	}

	// 重试相同决策时 AppendEvent 命中唯一约束冲突（ErrResourceConflict）应幂等成功且 EventID 一致。
	runRepo.appendConflict = true
	runRepo.resumeErr = ErrResourceConflict
	if _, err := svc.DecideApproval(context.Background(), Principal{UserID: userID}, runID, approvalID, "approve"); err != nil {
		t.Fatalf("retry DecideApproval() error = %v", err)
	}
	if len(runRepo.events) != 2 || runRepo.events[0].EventID != runRepo.events[1].EventID {
		t.Fatalf("EventID mismatch across retries: %v vs %v", runRepo.events[0].EventID, runRepo.events[1].EventID)
	}
}

func TestCompileGlobDoubleStarSlashBoundary(t *testing.T) {
	cases := []struct {
		pattern string
		match   []string
		reject  []string
	}{
		{
			pattern: "**/foo.go",
			match:   []string{"foo.go", "a/foo.go", "a/b/foo.go"},
			reject:  []string{"barfoo.go", "a/x_foo.go", "foo.go.bak", "a/foo.go/bar"},
		},
		{
			pattern: "src/**/foo.go",
			match:   []string{"src/foo.go", "src/a/foo.go", "src/a/b/foo.go"},
			reject:  []string{"foo.go", "src/barfoo.go", "src/a/barfoo.go", "other/src/foo.go"},
		},
		{
			pattern: "**/*.go",
			match:   []string{"main.go", "internal/biz/worker.go"},
			reject:  []string{"README.md", "go.mod"},
		},
		{
			pattern: "src/**",
			match:   []string{"src/a.go", "src/a/b.go"},
			reject:  []string{"other/a.go"},
		},
	}
	for _, tc := range cases {
		re, err := compileGlob(tc.pattern)
		if err != nil {
			t.Fatalf("compileGlob(%q) error = %v", tc.pattern, err)
		}
		for _, path := range tc.match {
			if !re.MatchString(path) {
				t.Errorf("pattern %q (%s) should match %q", tc.pattern, re.String(), path)
			}
		}
		for _, path := range tc.reject {
			if re.MatchString(path) {
				t.Errorf("pattern %q (%s) must NOT match %q", tc.pattern, re.String(), path)
			}
		}
	}
}
