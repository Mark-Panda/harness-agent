package biz

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/platform/observability"
	"github.com/Mark-Panda/harness-agent/pkg/feishu"
	"github.com/google/uuid"
)

type spyFeishuApprovalDecider struct {
	ownerID    uuid.UUID
	called     int
	lastRunID  uuid.UUID
	lastAppID  uuid.UUID
	lastDecide string
}

func (s *spyFeishuApprovalDecider) DecideApproval(_ context.Context, principal Principal, runID, approvalID uuid.UUID, rawDecision string) (ToolApproval, error) {
	s.called++
	if principal.UserID != s.ownerID {
		return ToolApproval{}, ErrResourceNotFound
	}
	s.lastRunID = runID
	s.lastAppID = approvalID
	s.lastDecide = rawDecision
	return ToolApproval{ID: approvalID, RunID: runID, UserID: principal.UserID, Status: ApprovalApproved}, nil
}

type staticFeishuIdentityStore struct {
	byOpenID map[string]uuid.UUID
}

func (s staticFeishuIdentityStore) Resolve(_ context.Context, tenantKey, openID string) (FeishuIdentity, error) {
	uid, ok := s.byOpenID[openID]
	if !ok {
		return FeishuIdentity{}, errors.New("unknown open_id")
	}
	return FeishuIdentity{UserID: uid}, nil
}

func (s staticFeishuIdentityStore) Find(_ context.Context, _ string, openID string) (FeishuIdentity, bool, error) {
	uid, ok := s.byOpenID[openID]
	if !ok {
		return FeishuIdentity{}, false, nil
	}
	return FeishuIdentity{UserID: uid}, true, nil
}

// TestFeishuApprovalCardAndCallbackAuthorization 验证交互审批卡片生成、拥有者批准成功与非拥有者越权拦截。
func TestFeishuApprovalCardAndCallbackAuthorization(t *testing.T) {
	ownerID := uuid.New()
	strangerID := uuid.New()
	runID := uuid.New()
	approvalID := uuid.New()

	pending := []ToolApproval{{
		ID:        approvalID,
		RunID:     runID,
		UserID:    ownerID,
		ToolName:  "shell_exec",
		RiskLevel: "high",
		Status:    ApprovalPending,
	}}
	card := buildFeishuApprovalCard("等待审批", runID, pending, 4096)
	rawCard, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawCard) == 0 || approvalCardFingerprint("等待审批", runID, pending) == "" {
		t.Fatalf("approval card or fingerprint is empty")
	}

	decider := &spyFeishuApprovalDecider{ownerID: ownerID}
	worker := &FeishuEventWorker{
		identities: staticFeishuIdentityStore{byOpenID: map[string]uuid.UUID{
			"ou_owner":    ownerID,
			"ou_stranger": strangerID,
		}},
		approvals: decider,
		logger:    slog.Default(),
		clock:     time.Now,
	}

	makeEnvelope := func(openID, decision string) (FeishuEventRecord, feishu.Envelope) {
		payload, _ := json.Marshal(map[string]any{
			"operator": map[string]any{"tenant_key": "t1", "open_id": openID},
			"action": map[string]any{
				"tag": "button",
				"value": map[string]any{
					"action":      "tool_approval",
					"run_id":      runID.String(),
					"approval_id": approvalID.String(),
					"decision":    decision,
				},
			},
		})
		return FeishuEventRecord{EventID: "evt-1", TenantKey: "t1", AppID: "app-1"}, feishu.Envelope{
			Header: feishu.Header{EventID: "evt-1", EventType: feishu.EventTypeCardAction, TenantKey: "t1", AppID: "app-1"},
			Event:  payload,
		}
	}

	// 1. 陌生人点击按钮：被 RunService 按 user_id 拒绝，事件标记 ignored。
	rec, env := makeEnvelope("ou_stranger", "approve")
	outcome, err := worker.processCardAction(context.Background(), rec, env)
	if err != nil || outcome != FeishuEventIgnored {
		t.Fatalf("stranger approval = (%q, %v), want ignored", outcome, err)
	}

	// 1b. 未注册成员点击按钮：只读 Find 未命中直接忽略，不触发建号也不触发 DecideApproval。
	callsBefore := decider.called
	rec, env = makeEnvelope("ou_unregistered", "approve")
	outcome, err = worker.processCardAction(context.Background(), rec, env)
	if err != nil || outcome != FeishuEventIgnored || decider.called != callsBefore {
		t.Fatalf("unregistered approval = (%q, %v) calls=%d, want ignored with no decide call", outcome, err, decider.called)
	}

	// 2. Run 拥有者点击批准：成功决策并标记 processed。
	rec, env = makeEnvelope("ou_owner", "approve")
	outcome, err = worker.processCardAction(context.Background(), rec, env)
	if err != nil || outcome != FeishuEventProcessed {
		t.Fatalf("owner approval = (%q, %v), want processed", outcome, err)
	}
	if decider.lastRunID != runID || decider.lastAppID != approvalID || decider.lastDecide != "approve" {
		t.Fatalf("unexpected decision recorded: %+v", decider)
	}
}

// TestStartJobSpanExtractsTraceCarrier 验证后台 Worker 共用的 startJobSpan 正确还原入队时的 W3C TraceID。
func TestStartJobSpanExtractsTraceCarrier(t *testing.T) {
	job := Job{
		ID:   uuid.New(),
		Type: SummaryJobType,
		Payload: map[string]any{
			"trace": map[string]any{
				"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			},
		},
	}
	ctx, end := startJobSpan(context.Background(), "job.summary", job)
	defer end()
	if got := observability.TraceIDFrom(ctx); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("TraceIDFrom(ctx) = %q, want 4bf92f3577b34da6a3ce929d0e0e4736", got)
	}
}
