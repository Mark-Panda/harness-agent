//go:build integration

package data

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/google/uuid"
)

// approvalIntegrationRun 创建审批测试所需的会话与 Run，返回 Run ID。
func approvalIntegrationRun(t *testing.T, ctx context.Context, sessions *SessionRepository, runs *RunRepository, userID uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	sessionID, runID := uuid.New(), uuid.New()
	if _, err := sessions.CreateSession(ctx, biz.Session{
		ID: sessionID, UserID: userID, Title: "approval", Source: biz.SessionSourceWeb,
		Status: biz.SessionActive, Version: 1,
	}, testOutboxEvent(userID, "session.created")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Minute).UTC()
	if _, err := runs.CreateRun(ctx, biz.Run{
		ID: runID, SessionID: sessionID, UserID: userID, Mode: biz.AgentModeReact, Status: biz.RunQueued,
		ConfigSnapshot:      map[string]any{"agent": map[string]any{"name": "审批测试"}},
		ModelPolicySnapshot: map[string]any{}, DeadlineAt: &deadline,
	}); err != nil {
		t.Fatal(err)
	}
	return sessionID, runID
}

// TestToolApprovalRepositoryLifecycle 验证审批幂等创建、决策、执行与投递的真实数据库语义。
func TestToolApprovalRepositoryLifecycle(t *testing.T) {
	if os.Getenv("REQUIRE_DATABASE") != "true" {
		t.Skip("requires PostgreSQL")
	}
	adminDB := openIntegrationDatabase(t, integrationDSN("TEST_ADMIN_DATABASE_URL", "postgres://harness:harness@localhost:5432/harness?sslmode=disable"))
	appDB := openIntegrationDatabase(t, integrationDSN("TEST_APP_DATABASE_URL", "postgres://harness_app:harness@localhost:5432/harness?sslmode=disable"))
	authDB := openIntegrationDatabase(t, integrationDSN("TEST_AUTH_DATABASE_URL", "postgres://harness_auth:harness@localhost:5432/harness?sslmode=disable"))
	ctx := context.Background()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	users := NewUserRepository(appDB, authDB)
	userA, err := users.CreateUser(ctx, biz.User{
		Username: "approval_a_" + suffix, PasswordHash: "hash", Role: biz.RoleUser,
		Status: biz.UserStatusActive, CredentialVersion: 1,
	}, testOutboxEvent(uuid.Nil, "test.register"))
	if err != nil {
		t.Fatal(err)
	}
	userB, err := users.CreateUser(ctx, biz.User{
		Username: "approval_b_" + suffix, PasswordHash: "hash", Role: biz.RoleUser,
		Status: biz.UserStatusActive, CredentialVersion: 1,
	}, testOutboxEvent(uuid.Nil, "test.register"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminDB.Exec("DELETE FROM users WHERE id IN (?, ?)", userA.ID, userB.ID).Error }()

	sessions := NewSessionRepository(appDB)
	runs := NewRunRepository(appDB)
	approvals := NewToolApprovalRepository(appDB)
	sessionID, runID := approvalIntegrationRun(t, ctx, sessions, runs, userA.ID)

	created, err := approvals.CreateApproval(ctx, biz.ToolApproval{
		RunID: runID, UserID: userA.ID, ToolCallID: "call-1", ToolName: "mcp_admin_delete",
		Arguments: json.RawMessage(`{"id":"x"}`), RiskLevel: "high", Status: biz.ApprovalPending,
		IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 同一 Run 与 tool_call_id 重复创建必须返回既有记录，不产生第二条审批；
	// 参数仅空白/键序不同但语义相同，仍视为同一次调用。
	again, err := approvals.CreateApproval(ctx, biz.ToolApproval{
		RunID: runID, UserID: userA.ID, SessionID: sessionID, ToolCallID: "call-1", ToolName: "mcp_admin_delete",
		Arguments: json.RawMessage(` { "id" : "x" } `), RiskLevel: "high", IdempotencyKey: "idem-other",
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != created.ID || again.IdempotencyKey != "idem-1" {
		t.Fatalf("idempotent create = %#v, want %s", again, created.ID)
	}
	otherSession, _ := approvalIntegrationRun(t, ctx, sessions, runs, userA.ID)
	for _, input := range []struct {
		name      string
		tool      string
		risk      string
		sessionID uuid.UUID
	}{
		{"tool", "mcp_admin_archive", "high", sessionID},
		{"risk", "mcp_admin_delete", "medium", sessionID},
		{"session", "mcp_admin_delete", "high", otherSession},
	} {
		t.Run("reject reused identity with different "+input.name, func(t *testing.T) {
			if _, err := approvals.CreateApproval(ctx, biz.ToolApproval{
				RunID: runID, UserID: userA.ID, SessionID: input.sessionID, ToolCallID: "call-1",
				ToolName: input.tool, Arguments: json.RawMessage(`{"id":"x"}`), RiskLevel: input.risk,
				IdempotencyKey: "idem-other",
			}); !errors.Is(err, biz.ErrResourceConflict) {
				t.Fatalf("reused tool call error = %v, want conflict", err)
			}
		})
	}
	// tool_call_id 被复用但参数不同：必须显式冲突，避免以旧审批执行新参数。
	if _, err := approvals.CreateApproval(ctx, biz.ToolApproval{
		RunID: runID, UserID: userA.ID, ToolCallID: "call-1", ToolName: "mcp_admin_delete",
		Arguments: json.RawMessage(`{"id":"y"}`), RiskLevel: "high", IdempotencyKey: "idem-other",
	}); !errors.Is(err, biz.ErrResourceConflict) {
		t.Fatalf("reused tool call error = %v", err)
	}
	list, err := approvals.ListApprovals(ctx, userA.ID, runID)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListApprovals() = %#v, %v", list, err)
	}
	if pending, err := approvals.CountPendingApprovals(ctx, userA.ID, runID); err != nil || pending != 1 {
		t.Fatalf("pending count = %d, %v", pending, err)
	}
	// 其他用户受 RLS 约束，无法读取审批。
	if _, err := approvals.GetApproval(ctx, userB.ID, created.ID); !errors.Is(err, biz.ErrResourceNotFound) {
		t.Fatalf("cross-user approval read error = %v", err)
	}

	_, fence, err := runs.ClaimRun(ctx, userA.ID, runID, "approval-worker", time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	approved, err := approvals.DecideApproval(ctx, userA.ID, runID, created.ID, biz.ApprovalDecisionApprove, userA.ID, time.Now().UTC())
	if err != nil || approved.Status != biz.ApprovalApproved || approved.DecidedAt == nil {
		t.Fatalf("DecideApproval() = %#v, %v", approved, err)
	}
	// 同一决策重复提交幂等返回。
	if repeated, err := approvals.DecideApproval(ctx, userA.ID, runID, created.ID, biz.ApprovalDecisionApprove, userA.ID, time.Now().UTC()); err != nil || repeated.Status != biz.ApprovalApproved {
		t.Fatalf("repeated decision = %#v, %v", repeated, err)
	}
	// 已批准的审批不能被反向拒绝。
	if _, err := approvals.DecideApproval(ctx, userA.ID, runID, created.ID, biz.ApprovalDecisionDeny, userA.ID, time.Now().UTC()); !errors.Is(err, biz.ErrResourceConflict) {
		t.Fatalf("reverse decision error = %v", err)
	}
	executing, err := approvals.ClaimApprovalExecution(ctx, userA.ID, runID, created.ID, fence, time.Now().UTC())
	if err != nil || executing.Status != biz.ApprovalExecuting {
		t.Fatalf("ClaimApprovalExecution() = %#v, %v", executing, err)
	}
	// 已进入执行态后再次认领必须冲突，避免重复副作用。
	if _, err := approvals.ClaimApprovalExecution(ctx, userA.ID, runID, created.ID, fence, time.Now().UTC()); !errors.Is(err, biz.ErrResourceConflict) {
		t.Fatalf("second claim error = %v", err)
	}
	executed, err := approvals.FinishApprovalExecution(ctx, userA.ID, created.ID, biz.ApprovalExecuted,
		json.RawMessage(`{"ok":true}`), "", "", time.Now().UTC())
	if err != nil || executed.Status != biz.ApprovalExecuted || len(executed.ResultJSON) == 0 {
		t.Fatalf("FinishApprovalExecution() = %#v, %v", executed, err)
	}
	if _, err := approvals.FinishApprovalExecution(ctx, userA.ID, created.ID, biz.ApprovalFailed,
		nil, "x", "y", time.Now().UTC()); !errors.Is(err, biz.ErrResourceConflict) {
		t.Fatalf("reverse finish error = %v", err)
	}
	delivered, err := approvals.MarkApprovalDelivered(ctx, userA.ID, created.ID, time.Now().UTC())
	if err != nil || delivered.DeliveredAt == nil {
		t.Fatalf("MarkApprovalDelivered() = %#v, %v", delivered, err)
	}
	if repeated, err := approvals.MarkApprovalDelivered(ctx, userA.ID, created.ID, time.Now().UTC()); err != nil || repeated.DeliveredAt == nil {
		t.Fatalf("repeated delivery = %#v, %v", repeated, err)
	}
	var rowCount int64
	if err := adminDB.Raw("SELECT COUNT(*) FROM tool_approvals WHERE run_id = ?", runID).Scan(&rowCount).Error; err != nil || rowCount != 1 {
		t.Fatalf("approval rows = %d, %v", rowCount, err)
	}
	t.Run("persist business error result_json on ApprovalFailed", func(t *testing.T) {
		bizApproval, err := approvals.CreateApproval(ctx, biz.ToolApproval{
			RunID: runID, UserID: userA.ID, ToolCallID: "biz-err-call", ToolName: "mcp_admin_delete",
			Arguments: json.RawMessage(`{"id":"missing"}`), RiskLevel: "high", IdempotencyKey: "biz-err-idem",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := approvals.DecideApproval(ctx, userA.ID, runID, bizApproval.ID, biz.ApprovalDecisionApprove, userA.ID, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if _, err := approvals.ClaimApprovalExecution(ctx, userA.ID, runID, bizApproval.ID, fence, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		failed, err := approvals.FinishApprovalExecution(ctx, userA.ID, bizApproval.ID, biz.ApprovalFailed,
			json.RawMessage(`{"error":"record_not_found","id":"missing"}`), "tool_business_error", "record not found", time.Now().UTC())
		if err != nil || failed.Status != biz.ApprovalFailed || !strings.Contains(string(failed.ResultJSON), "record_not_found") {
			t.Fatalf("FinishApprovalExecution(ApprovalFailed) = %#v, %v", failed, err)
		}
	})
	t.Run("persist and deduplicate only the same MCP target", func(t *testing.T) {
		target := mcp.ToolIdentity{ServerID: uuid.New(), OriginalName: "delete", EndpointFingerprint: strings.Repeat("a", 64)}
		request := biz.ToolApproval{
			RunID: runID, UserID: userA.ID, ToolCallID: "bound-call", ToolName: "mcp_admin_delete",
			Arguments: json.RawMessage(`{}`), RiskLevel: "high", IdempotencyKey: "bound-idem", MCPBinding: target,
		}
		first, err := approvals.CreateApproval(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := approvals.GetApproval(ctx, userA.ID, first.ID)
		if err != nil || loaded.MCPBinding != target {
			t.Fatalf("loaded target = %#v, %v, want %#v", loaded.MCPBinding, err, target)
		}
		repeated, err := approvals.CreateApproval(ctx, request)
		if err != nil || repeated.ID != first.ID {
			t.Fatalf("replayed approval = %s, %v, want %s", repeated.ID, err, first.ID)
		}
		for _, different := range []mcp.ToolIdentity{
			{},
			{ServerID: uuid.New(), OriginalName: target.OriginalName, EndpointFingerprint: target.EndpointFingerprint},
			{ServerID: target.ServerID, OriginalName: "DELETE", EndpointFingerprint: target.EndpointFingerprint},
			{ServerID: target.ServerID, OriginalName: target.OriginalName, EndpointFingerprint: strings.Repeat("b", 64)},
		} {
			request.MCPBinding = different
			if _, err := approvals.CreateApproval(ctx, request); !errors.Is(err, biz.ErrResourceConflict) {
				t.Fatalf("reused tool call with binding %#v returned %v, want conflict", different, err)
			}
		}
	})
}

// TestToolApprovalRepositoryDeliverAtomicallyRollbackAndRetry 验证审批投递中途失败不留下半提交事实，
// 旧 Worker 不能写入，修正后重试只提交一次消息、事件、载荷和会话版本。
func TestToolApprovalRepositoryDeliverAtomicallyRollbackAndRetry(t *testing.T) {
	if os.Getenv("REQUIRE_DATABASE") != "true" {
		t.Skip("requires PostgreSQL")
	}
	adminDB := openIntegrationDatabase(t, integrationDSN("TEST_ADMIN_DATABASE_URL", "postgres://harness:harness@localhost:5432/harness?sslmode=disable"))
	appDB := openIntegrationDatabase(t, integrationDSN("TEST_APP_DATABASE_URL", "postgres://harness_app:harness@localhost:5432/harness?sslmode=disable"))
	authDB := openIntegrationDatabase(t, integrationDSN("TEST_AUTH_DATABASE_URL", "postgres://harness_auth:harness@localhost:5432/harness?sslmode=disable"))
	ctx := context.Background()
	user, err := NewUserRepository(appDB, authDB).CreateUser(ctx, biz.User{
		Username: "approval_delivery_" + strings.ReplaceAll(uuid.NewString(), "-", ""), PasswordHash: "hash",
		Role: biz.RoleUser, Status: biz.UserStatusActive, CredentialVersion: 1,
	}, testOutboxEvent(uuid.Nil, "test.register"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminDB.Exec("DELETE FROM users WHERE id = ?", user.ID).Error }()

	sessions := NewSessionRepository(appDB)
	runs := NewRunRepository(appDB)
	steps := NewExecutionStepRepository(appDB)
	approvals := NewToolApprovalRepository(appDB)
	sessionID, runID := approvalIntegrationRun(t, ctx, sessions, runs, user.ID)
	_, fence, err := runs.ClaimRun(ctx, user.ID, runID, "approval-worker-a", time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().UTC()
	step, err := steps.StartStep(ctx, biz.ExecutionStep{
		RunID: runID, UserID: user.ID, Kind: biz.StepKindTool, Name: "delete", ToolName: "mcp_admin_delete",
		Status: biz.StepRunning, RiskLevel: "high", StartedAt: &startedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	approval, err := approvals.CreateApproval(ctx, biz.ToolApproval{
		RunID: runID, StepID: &step.ID, SessionID: sessionID, UserID: user.ID,
		ToolCallID: "call-atomic", ToolName: "mcp_admin_delete", Arguments: json.RawMessage(`{"id":"x"}`),
		RiskLevel: "high", IdempotencyKey: "atomic-delivery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approvals.DecideApproval(ctx, user.ID, runID, approval.ID, biz.ApprovalDecisionApprove, user.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := approvals.ClaimApprovalExecution(ctx, user.ID, runID, approval.ID, fence, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	approval, err = approvals.FinishApprovalExecution(ctx, user.ID, approval.ID, biz.ApprovalExecuted,
		json.RawMessage(`{"ok":true}`), "", "", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	messageID, eventID, payloadID := uuid.New(), uuid.New(), uuid.New()
	delivery := biz.ApprovalDelivery{
		Approval: approval,
		Message: biz.Message{
			ID: messageID, SessionID: sessionID, UserID: user.ID, RunID: &runID, Role: biz.MessageTool,
			Content: `{"ok":true}`, ToolCallID: approval.ToolCallID, ToolName: approval.ToolName,
		},
		Outbox: biz.OutboxEvent{
			UserID: user.ID, EventType: "message.created.agent", AggregateType: "message", AggregateID: messageID.String(),
			DedupeKey: "message.created.agent:" + messageID.String(),
			Payload:   map[string]any{"run_id": runID.String(), "approval_id": approval.ID.String()},
		},
		Event: biz.RunEvent{
			RunID: runID, UserID: user.ID, EventID: eventID, EventType: "tool.completed",
			Payload: map[string]any{"approval_id": approval.ID.String(), "message_id": messageID.String(), "status": "executed"},
		},
		Fence: fence,
		Now:   time.Now().UTC(),
		StepPayload: &biz.ExecutionPayload{
			ID: payloadID, RunID: runID, StepID: &step.ID, UserID: user.ID, Type: biz.PayloadToolOutput,
			ContentText: `{"ok":true}`, CaptureMode: biz.CaptureRedacted,
		},
		StepUpdate: &biz.StepUpdate{Status: biz.StepCompleted, FinishedAt: time.Now().UTC()},
	}

	counts := func() [4]int64 {
		t.Helper()
		var result [4]int64
		queries := []struct {
			table  string
			column string
			value  any
		}{
			{table: "messages", column: "id", value: messageID},
			{table: "outbox_events", column: "dedupe_key", value: delivery.Outbox.DedupeKey},
			{table: "run_events", column: "event_id", value: eventID},
			{table: "execution_payloads", column: "id", value: payloadID},
		}
		for index, query := range queries {
			if err := adminDB.Table(query.table).Where("user_id = ? AND "+query.column+" = ?", user.ID, query.value).
				Count(&result[index]).Error; err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	sessionVersion := func() int64 {
		t.Helper()
		var version int64
		if err := adminDB.Table("sessions").Select("version").Where("id = ?", sessionID).Scan(&version).Error; err != nil {
			t.Fatal(err)
		}
		return version
	}
	assertUndelivered := func() {
		t.Helper()
		storedApproval, err := approvals.GetApproval(ctx, user.ID, approval.ID)
		if err != nil || storedApproval.DeliveredAt != nil {
			t.Fatalf("approval delivery was not rolled back: %#v, %v", storedApproval, err)
		}
		storedSteps, err := steps.ListSteps(ctx, user.ID, runID, 10)
		if err != nil || len(storedSteps) != 1 || storedSteps[0].Status != biz.StepRunning {
			t.Fatalf("approval step was not rolled back: %#v, %v", storedSteps, err)
		}
		if got := counts(); got != ([4]int64{}) || sessionVersion() != 1 {
			t.Fatalf("partial delivery facts remain: counts=%v session_version=%d", got, sessionVersion())
		}
	}

	invalid := delivery
	invalid.Outbox.Payload = map[string]any{"invalid_json": make(chan int)}
	if _, err := approvals.DeliverApprovalAtomically(ctx, invalid); err == nil {
		t.Fatal("delivery with invalid outbox payload succeeded")
	}
	assertUndelivered()

	// 租约被新 Worker 接管后，旧 fence 即使携带完全合法的事实也必须失败关闭。
	if err := adminDB.Exec("UPDATE agent_runs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	_, newFence, err := runs.ClaimRun(ctx, user.ID, runID, "approval-worker-b", time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approvals.DeliverApprovalAtomically(ctx, delivery); !errors.Is(err, biz.ErrResourceConflict) {
		t.Fatalf("stale fence delivery error = %v, want conflict", err)
	}
	assertUndelivered()

	delivery.Fence = newFence
	stored, err := approvals.DeliverApprovalAtomically(ctx, delivery)
	if err != nil || stored.ID != messageID || stored.Content != delivery.Message.Content {
		t.Fatalf("DeliverApprovalAtomically() = %#v, %v", stored, err)
	}
	if got := counts(); got != ([4]int64{1, 1, 1, 1}) || sessionVersion() != 2 {
		t.Fatalf("successful delivery counts=%v session_version=%d", got, sessionVersion())
	}
	delivered, err := approvals.GetApproval(ctx, user.ID, approval.ID)
	if err != nil || delivered.DeliveredAt == nil {
		t.Fatalf("delivered approval = %#v, %v", delivered, err)
	}
	storedSteps, err := steps.ListSteps(ctx, user.ID, runID, 10)
	if err != nil || len(storedSteps) != 1 || storedSteps[0].Status != biz.StepCompleted {
		t.Fatalf("completed approval step = %#v, %v", storedSteps, err)
	}

	// 使用相同确定性 ID 重试只返回既有事实，不重复推进会话版本或写入事件。
	delivery.Now = delivery.Now.Add(time.Second)
	if _, err := approvals.DeliverApprovalAtomically(ctx, delivery); err != nil {
		t.Fatalf("idempotent delivery retry: %v", err)
	}
	if got := counts(); got != ([4]int64{1, 1, 1, 1}) || sessionVersion() != 2 {
		t.Fatalf("retry duplicated delivery facts: counts=%v session_version=%d", got, sessionVersion())
	}
}

// TestRunApprovalStateTransitions 验证 Run 的真实暂停、恢复与人工对账状态及事件。
func TestRunApprovalStateTransitions(t *testing.T) {
	if os.Getenv("REQUIRE_DATABASE") != "true" {
		t.Skip("requires PostgreSQL")
	}
	adminDB := openIntegrationDatabase(t, integrationDSN("TEST_ADMIN_DATABASE_URL", "postgres://harness:harness@localhost:5432/harness?sslmode=disable"))
	appDB := openIntegrationDatabase(t, integrationDSN("TEST_APP_DATABASE_URL", "postgres://harness_app:harness@localhost:5432/harness?sslmode=disable"))
	authDB := openIntegrationDatabase(t, integrationDSN("TEST_AUTH_DATABASE_URL", "postgres://harness_auth:harness@localhost:5432/harness?sslmode=disable"))
	ctx := context.Background()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	users := NewUserRepository(appDB, authDB)
	user, err := users.CreateUser(ctx, biz.User{
		Username: "approval_run_" + suffix, PasswordHash: "hash", Role: biz.RoleUser,
		Status: biz.UserStatusActive, CredentialVersion: 1,
	}, testOutboxEvent(uuid.Nil, "test.register"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminDB.Exec("DELETE FROM users WHERE id = ?", user.ID).Error }()
	sessions := NewSessionRepository(appDB)
	runs := NewRunRepository(appDB)
	_, runID := approvalIntegrationRun(t, ctx, sessions, runs, user.ID)

	claimed, fence, err := runs.ClaimRun(ctx, user.ID, runID, "approval-worker", time.Minute, time.Now().UTC())
	if err != nil || claimed.Status != biz.RunRunning {
		t.Fatalf("ClaimRun() = %#v, %#v, %v", claimed, fence, err)
	}
	paused, err := runs.PauseRun(ctx, user.ID, runID, fence, time.Now().UTC())
	if err != nil || paused.Status != biz.RunWaitingApproval {
		t.Fatalf("PauseRun() = %#v, %v", paused, err)
	}
	// 重复暂停幂等成功且不重复写事件。
	if _, err := runs.PauseRun(ctx, user.ID, runID, fence, time.Now().UTC()); err != nil {
		t.Fatalf("repeated PauseRun() error = %v", err)
	}
	resumed, err := runs.ResumeRun(ctx, user.ID, runID, time.Now().UTC())
	if err != nil || resumed.Status != biz.RunRunning {
		t.Fatalf("ResumeRun() = %#v, %v", resumed, err)
	}
	if resumed.DeadlineAt == nil || !resumed.DeadlineAt.After(*claimed.DeadlineAt) {
		t.Fatalf("deadline was not extended: %v -> %v", claimed.DeadlineAt, resumed.DeadlineAt)
	}
	// 恢复后租约已清空，可再次认领并进入人工对账。
	_, secondFence, err := runs.ClaimRun(ctx, user.ID, runID, "approval-worker", time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatalf("second ClaimRun() error = %v", err)
	}
	reconciled, err := runs.MarkRunReconciliationRequired(ctx, user.ID, runID, secondFence, "tool_execution_unknown", "副作用未知", time.Now().UTC())
	if err != nil || reconciled.Status != biz.RunReconciliationRequired {
		t.Fatalf("MarkRunReconciliationRequired() = %#v, %v", reconciled, err)
	}
	events, err := runs.ListEvents(ctx, user.ID, runID, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]int{}
	for _, event := range events {
		types[event.EventType]++
	}
	if types["run.paused"] != 1 || types["run.resumed"] != 1 || types["run.reconciliation_required"] != 1 {
		t.Fatalf("unexpected run events: %#v", types)
	}
}
