package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/feishu"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/google/uuid"
)

type pass5ExportSessionRepo struct {
	SessionRepository
	pages map[string]Page[Message]
}

func (r *pass5ExportSessionRepo) ListMessages(_ context.Context, _, _ uuid.UUID, _ int, cursor string) (Page[Message], error) {
	return r.pages[cursor], nil
}

func TestExportAllMessagesMultiPageChronologicalOrder(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	total := 250
	ordered := make([]Message, total)
	for i := 0; i < total; i++ {
		ordered[i] = Message{
			ID:        uuid.New(),
			SessionID: sessionID,
			UserID:    userID,
			Role:      MessageUser,
			Content:   fmt.Sprintf("msg-%03d", i+1),
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}
	}
	// Repository returns newest-first pages: [250..151], [150..51], [50..1].
	revSlice := func(start, end int) []Message {
		out := make([]Message, 0, end-start)
		for i := end - 1; i >= start; i-- {
			out = append(out, ordered[i])
		}
		return out
	}
	repo := &pass5ExportSessionRepo{
		pages: map[string]Page[Message]{
			"":   {Items: revSlice(150, 250), NextCursor: "p2"},
			"p2": {Items: revSlice(50, 150), NextCursor: "p3"},
			"p3": {Items: revSlice(0, 50), NextCursor: ""},
		},
	}
	svc := &ExportService{sessions: repo}
	got, err := svc.allMessages(context.Background(), userID, sessionID)
	if err != nil {
		t.Fatalf("allMessages() error = %v", err)
	}
	if len(got) != total {
		t.Fatalf("len(got) = %d, want %d", len(got), total)
	}
	for i := 0; i < total; i++ {
		want := fmt.Sprintf("msg-%03d", i+1)
		if got[i].Content != want {
			t.Fatalf("got[%d] = %q, want %q", i, got[i].Content, want)
		}
	}
}

type pass5CancelApprovalRepo struct {
	ToolApprovalRepository
	claimed     ToolApproval
	finishCalls int
}

func (r *pass5CancelApprovalRepo) ClaimApprovalExecution(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, RunFence, time.Time) (ToolApproval, error) {
	return r.claimed, nil
}

func (r *pass5CancelApprovalRepo) FinishApprovalExecution(context.Context, uuid.UUID, uuid.UUID, ApprovalStatus, json.RawMessage, string, string, time.Time) (ToolApproval, error) {
	r.finishCalls++
	return r.claimed, nil
}

type pass5CancelTool struct {
	cancel   context.CancelFunc
	identity mcp.ToolIdentity
}

func (t pass5CancelTool) Spec() react.ToolSpec {
	return react.ToolSpec{Name: "mcp_admin_delete", Description: "test"}
}

func (t pass5CancelTool) RiskLevel() string { return "high" }

func (t pass5CancelTool) MCPIdentity() mcp.ToolIdentity { return t.identity }

func (t pass5CancelTool) Invoke(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	t.cancel()
	return nil, ctx.Err()
}

func TestExecuteApprovedToolDoesNotMarkFailedOnParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	userID, runID, approvalID := uuid.New(), uuid.New(), uuid.New()
	target := mcp.ToolIdentity{ServerID: uuid.New(), OriginalName: "delete", EndpointFingerprint: "fp"}
	approval := ToolApproval{
		ID: approvalID, RunID: runID, UserID: userID, ToolCallID: "call-1",
		ToolName: "mcp_admin_delete", Status: ApprovalApproved, Arguments: json.RawMessage(`{}`),
		MCPBinding: target,
	}
	claimed := approval
	claimed.Status = ApprovalExecuting
	repo := &pass5CancelApprovalRepo{claimed: claimed}
	worker := &ExecutionWorker{
		approvals: repo,
		clock:     func() time.Time { return time.Now().UTC() },
	}
	boundTool := pass5CancelTool{cancel: cancel, identity: target}
	err := worker.executeApprovedTool(ctx, Run{ID: runID, UserID: userID}, RunFence{Owner: "w1", Token: 1}, singleToolRegistry{tool: boundTool}, approval)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("executeApprovedTool() error = %v, want context.Canceled", err)
	}
	if repo.finishCalls != 0 {
		t.Fatalf("FinishApprovalExecution must NOT be called when parent ctx is canceled, calls=%d", repo.finishCalls)
	}
}

type pass5StepRepo struct {
	ExecutionStepRepository
	started  int
	finished []StepUpdate
}

func (r *pass5StepRepo) StartStep(_ context.Context, step ExecutionStep) (ExecutionStep, error) {
	r.started++
	step.StepSeq = int64(r.started)
	return step, nil
}

func (r *pass5StepRepo) SavePayload(_ context.Context, payload ExecutionPayload) (ExecutionPayload, error) {
	return payload, nil
}

func (r *pass5StepRepo) FinishStep(_ context.Context, _, stepID uuid.UUID, update StepUpdate) (ExecutionStep, error) {
	r.finished = append(r.finished, update)
	return ExecutionStep{ID: stepID, Status: update.Status}, nil
}

type pass5ModelCallRepo struct {
	ModelCallRepository
	created  int
	finished []ModelCallUpdate
}

func (r *pass5ModelCallRepo) CreateModelCall(_ context.Context, call ModelCall) (ModelCall, error) {
	r.created++
	return call, nil
}

func (r *pass5ModelCallRepo) FinishModelCall(_ context.Context, _, callID uuid.UUID, update ModelCallUpdate) (ModelCall, error) {
	r.finished = append(r.finished, update)
	return ModelCall{ID: callID, Status: update.Status}, nil
}

type pass5FailEventRunRepo struct {
	RunRepository
}

func (pass5FailEventRunRepo) SetRunAttempt(context.Context, uuid.UUID, uuid.UUID, int, RunFence) error {
	return nil
}

func (pass5FailEventRunRepo) AppendEventFenced(context.Context, RunEvent, RunFence) (RunEvent, error) {
	return RunEvent{}, errors.New("event write failed")
}

func TestAttemptStartedCleansUpOrphanedStepAndCallOnEventError(t *testing.T) {
	steps := &pass5StepRepo{}
	calls := &pass5ModelCallRepo{}
	worker := &ExecutionWorker{
		steps:    steps,
		attempts: calls,
		runs:     pass5FailEventRunRepo{},
		clock:    func() time.Time { return time.Now().UTC() },
	}
	observer := &runAttemptObserver{
		worker:  worker,
		run:     Run{ID: uuid.New(), UserID: uuid.New()},
		fence:   RunFence{Owner: "w1", Token: 1},
		callIDs: map[int]uuid.UUID{}, stepIDs: map[int]uuid.UUID{}, stepSeqs: map[int]int64{},
	}
	err := observer.AttemptStarted(context.Background(), model.AttemptRecord{
		AttemptNo: 1, ProviderID: uuid.New().String(), ModelID: uuid.New().String(),
		RemoteModelName: "gpt-test", InputTokens: 500, StartedAt: time.Now().UTC(),
	})
	if err == nil {
		t.Fatal("expected event write error")
	}
	if len(calls.finished) != 1 || calls.finished[0].Status != ModelCallFailed {
		t.Fatalf("expected orphaned model_call settled as failed, got %#v", calls.finished)
	}
	if len(steps.finished) != 1 || steps.finished[0].Status != StepFailed {
		t.Fatalf("expected orphaned step settled as failed, got %#v", steps.finished)
	}
	if len(observer.callIDs) != 0 || len(observer.stepIDs) != 0 {
		t.Fatalf("observer maps must be cleaned up: callIDs=%v stepIDs=%v", observer.callIDs, observer.stepIDs)
	}
}

func TestRunAttemptBudgetEnforcesTokenAndCostLimits(t *testing.T) {
	budget := newRunAttemptBudget(800, 0.5, 1000, 1.0)
	cand := model.Candidate{InputPricePerMillion: 10, OutputPricePerMillion: 20}

	// Remaining tokens = 1000 - 800 - 100 = 100, so maxOutputTokens 4096 must be tightened to 100.
	capOut, settle, err := budget.ReserveAttempt(context.Background(), cand, 100, 4096)
	if err != nil || capOut != 100 {
		t.Fatalf("ReserveAttempt() = (%d, %v), want (100, nil)", capOut, err)
	}
	_ = settle(&model.AttemptRecord{InputTokens: 100, OutputTokens: 100, EstimatedCost: 0.01})

	// Next attempt exceeds 1000 total tokens.
	if _, _, err := budget.ReserveAttempt(context.Background(), cand, 50, 100); !errors.Is(err, react.ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
}

type pass5IdemRepo struct {
	stored []byte
}

func (r *pass5IdemRepo) Begin(context.Context, uuid.UUID, string, []byte, string, time.Time) (IdempotencyOutcome, error) {
	return IdempotencyOutcome{}, nil
}

func (r *pass5IdemRepo) Complete(_ context.Context, _ uuid.UUID, _ string, response []byte, _ string) error {
	r.stored = response
	return nil
}

func (r *pass5IdemRepo) Fail(context.Context, uuid.UUID, string) error { return nil }

func TestIdempotencyComplete204OmitsBodyAndReplayReturnsNilBody(t *testing.T) {
	repo := &pass5IdemRepo{}
	svc, err := NewIdempotencyService(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Complete(context.Background(), uuid.New(), "k-204", 204, nil, ""); err != nil {
		t.Fatalf("Complete(204) error = %v", err)
	}
	outcome, err := ReplayOutcome(repo.stored)
	if err != nil {
		t.Fatalf("ReplayOutcome() error = %v", err)
	}
	if outcome.Status != 204 || len(outcome.Body) != 0 {
		t.Fatalf("ReplayOutcome(204) = %+v, want status=204 empty body", outcome)
	}
}

type pass5CrossSessionRunRepo struct {
	RunRepository
	existing Run
}

func (r pass5CrossSessionRunRepo) CreateRun(context.Context, Run) (Run, error) {
	return r.existing, nil
}

func TestRunServiceCreateRejectsCrossSessionPermanentIdempotencyReuse(t *testing.T) {
	sessionA, sessionB := uuid.New(), uuid.New()
	svc := &RunService{
		repo: pass5CrossSessionRunRepo{
			existing: Run{ID: uuid.New(), SessionID: sessionA, Status: RunCompleted},
		},
	}
	_, err := svc.createAndEnqueue(context.Background(), Run{
		ID: uuid.New(), SessionID: sessionB, IdempotencyKey: "reused-after-24h",
	})
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("cross-session reused key error = %v, want ErrIdempotencyConflict", err)
	}
}

func TestFeishuIngestWrapsMalformedPayloadAsInvalidConfig(t *testing.T) {
	verifier, err := feishu.NewVerifier(feishu.VerifierConfig{VerificationToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewFeishuIngestService(verifier, &pass4FeishuEventStore{}, pass4FailingFeishuEnqueuer{}, FeishuIngestConfig{MaxBodyBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Handle(context.Background(), feishu.Request{Body: []byte("{not-valid-json")})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("malformed webhook error = %v, want ErrInvalidConfig", err)
	}
}

func TestExecutionWorkerDrainingSkipsClaim(t *testing.T) {
	BeginDraining()
	defer ResetDraining()
	worker := &ExecutionWorker{} // nil jobs: must not be called while draining
	claimed, err := worker.ProcessOne(context.Background())
	if err != nil || claimed {
		t.Fatalf("ProcessOne while draining = (%v, %v), want (false, nil)", claimed, err)
	}
}
