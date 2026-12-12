package biz

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/feishu"
	"github.com/google/uuid"
)

func TestCompileGlobMatchesUTF8ChinesePatterns(t *testing.T) {
	re, err := compileGlob("报告/*.md")
	if err != nil {
		t.Fatalf("compileGlob() error = %v", err)
	}
	if !re.MatchString("报告/周报.md") {
		t.Fatalf("pattern %q failed to match Chinese path", re.String())
	}
	if re.MatchString("其他/周报.md") {
		t.Fatalf("pattern %q falsely matched non-matching path", re.String())
	}
}

func TestSkillListFilesAndPromptRespectExecutionEnabled(t *testing.T) {
	skills := []*skillRuntime{{
		ID: uuid.New(), Name: "demo", Owner: SkillFileOwner("template"),
		Files: map[string]SkillBundleFile{
			"scripts/run.py": {
				Path: "scripts/run.py", SizeBytes: 12, IsScript: true,
				ExecutionEnabled: false, MIME: "text/x-python",
			},
		},
	}}
	cfg := SkillExecutionConfig{AllowLocalExecution: true}.normalize()
	tool := &skillTool{kind: skillToolList, skills: skills, config: cfg}
	raw, err := tool.invokeList(nil)
	if err != nil {
		t.Fatalf("invokeList() error = %v", err)
	}
	if strings.Contains(string(raw), `"executable":true`) {
		t.Fatalf("disabled script must not report executable=true: %s", string(raw))
	}
	prompt := skillResourcePrompt(skills, cfg)
	if strings.Contains(prompt, "skill_run_script") {
		t.Fatalf("skillResourcePrompt must not advertise skill_run_script when no script is enabled: %s", prompt)
	}
}

func TestAttachmentOfficePDFCMapLowercaseHexAndLimits(t *testing.T) {
	// 1. Lowercase hex CID in beginbfchar must decode properly.
	total := 0
	cmap := parsePDFCMap([]byte("beginbfchar\n<000a> <4e2d>\nendbfchar\n"), &total)
	if cmap == nil {
		t.Fatal("expected parsed CMap")
	}
	if got := cmap.decode([]byte{0x00, 0x0a}); got != "中" {
		t.Fatalf("decode(<000a>) = %q, want 中", got)
	}

	// 2. Massive beginbfrange across multiple lines must stop at maxPDFCMapEntriesTotal.
	var bomb strings.Builder
	bomb.WriteString("beginbfrange\n")
	for i := 0; i < 10; i++ {
		bomb.WriteString("<0000> <FFFF> <0000>\n")
	}
	bomb.WriteString("endbfrange\n")
	capped := 0
	_ = parsePDFCMap([]byte(bomb.String()), &capped)
	if capped > maxPDFCMapEntriesTotal {
		t.Fatalf("CMap entries = %d, exceeded cap %d", capped, maxPDFCMapEntriesTotal)
	}
}

func TestUserSkillValidationMultipleUntitledSessionsAndConfidenceRange(t *testing.T) {
	s1 := Session{ID: uuid.New(), Title: ""}
	s2 := Session{ID: uuid.New(), Title: ""}
	messages := map[uuid.UUID][]Message{
		s1.ID: {{ID: uuid.New(), Role: MessageUser, Content: "请严格按模板整理周报数据并输出表格"}},
		s2.ID: {{ID: uuid.New(), Role: MessageUser, Content: "帮我检查本周发布清单里的风险项和回滚方案"}},
	}
	evidence := []SkillEvidence{
		{Session: "(无标题)", Quote: "严格按模板整理周报数据并输出表格"},
		{Session: "(无标题)", Quote: "检查本周发布清单里的风险项和回滚方案"},
	}
	if err := validateSkillEvidence(evidence, []Session{s1, s2}, messages); err != nil {
		t.Fatalf("multiple untitled sessions evidence validation failed: %v", err)
	}

	outOfRange := SkillCandidate{
		ShouldCreate:   true,
		Name:           "weekly-report",
		Description:    "用于按固定模板汇总研发周报并输出结构化表格与风险清单的通用流程",
		PromptTemplate: "# weekly-report\n\n## 何时使用\n当整理周报时\n\n## 步骤\n1. 汇总进展\n\n## 输出格式\nMarkdown 表格\n\n## 约束\n禁止编造数据",
		Confidence:     85, // invalid: > 1
	}
	if err := validateSynthesizedSkillStructure(outOfRange); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("out-of-range confidence error = %v, want ErrInvalidConfig", err)
	}
}

type pass4MemoryReader struct {
	SummaryMessageReader
	recent []Message
}

func (r pass4MemoryReader) ListRecentMessages(context.Context, uuid.UUID, uuid.UUID, int) ([]Message, error) {
	return r.recent, nil
}

type pass4MemoryIndexStore struct {
	EmbeddingIndexRepository
	indexes []EmbeddingIndex
}

func (s pass4MemoryIndexStore) ListIndexes(context.Context) ([]EmbeddingIndex, error) {
	return s.indexes, nil
}

type pass4MemoryQueue struct {
	tasks []MemoryTask
}

func (q *pass4MemoryQueue) EnqueueMemory(_ context.Context, task MemoryTask, _ time.Time) error {
	q.tasks = append(q.tasks, task)
	return nil
}

func TestMemoryIndexerChronologicalOrderForDedupe(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	m1 := Message{ID: uuid.New(), Role: MessageUser, Content: "turn 1", CreatedAt: base}
	m2 := Message{ID: uuid.New(), Role: MessageUser, Content: "turn 2", CreatedAt: base.Add(time.Minute)}
	m3 := Message{ID: uuid.New(), Role: MessageUser, Content: "turn 3", CreatedAt: base.Add(2 * time.Minute)}

	// Simulate ListRecentMessages descending order (newest first).
	reader := pass4MemoryReader{recent: []Message{m3, m2, m1}}
	indexes := pass4MemoryIndexStore{indexes: []EmbeddingIndex{{Version: "v1", Status: EmbeddingIndexActive}}}
	queue := &pass4MemoryQueue{}

	indexer, err := NewMemoryIndexer(reader, indexes, queue, MemoryIndexerConfig{RecentMessages: 10}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := indexer.MaybeEnqueue(context.Background(), userID, sessionID); err != nil {
		t.Fatal(err)
	}
	if len(queue.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(queue.tasks))
	}
	ids := queue.tasks[0].MessageIDs
	if len(ids) != 3 || ids[0] != m1.ID || ids[1] != m2.ID || ids[2] != m3.ID {
		t.Fatalf("MessageIDs = %v, want chronological [%v, %v, %v]", ids, m1.ID, m2.ID, m3.ID)
	}
}

type pass4ApprovalRepo struct {
	ToolApprovalRepository
	approvals []ToolApproval
}

func (r pass4ApprovalRepo) ListApprovals(context.Context, uuid.UUID, uuid.UUID) ([]ToolApproval, error) {
	return r.approvals, nil
}

func TestExpiredRunSettlementMarksExecutedUndeliveredApprovalReconciliation(t *testing.T) {
	worker := &ExecutionWorker{
		approvals: pass4ApprovalRepo{
			approvals: []ToolApproval{{
				ID:          uuid.New(),
				Status:      ApprovalExecuted,
				DeliveredAt: nil,
			}},
		},
	}
	settlement, err := worker.expiredRunSettlement(context.Background(), Run{ID: uuid.New(), UserID: uuid.New(), AttemptNo: 1})
	if err != nil {
		t.Fatalf("expiredRunSettlement() error = %v", err)
	}
	if settlement.Status != RunReconciliationRequired {
		t.Fatalf("settlement.Status = %s, want %s", settlement.Status, RunReconciliationRequired)
	}
}

type pass4ForbiddenTool struct {
	invoked bool
}

func (t *pass4ForbiddenTool) Spec() react.ToolSpec {
	return react.ToolSpec{Name: "dangerous_noop", Description: "test"}
}

func (t *pass4ForbiddenTool) RiskLevel() string { return "low" }

func (t *pass4ForbiddenTool) Invoke(context.Context, json.RawMessage) (json.RawMessage, error) {
	t.invoked = true
	return json.RawMessage(`{"ran":true}`), nil
}

type pass4RecoverRunRepo struct {
	RunRepository
	events []RunEvent
}

func (r *pass4RecoverRunRepo) AppendEventFenced(_ context.Context, event RunEvent, _ RunFence) (RunEvent, error) {
	r.events = append(r.events, event)
	return event, nil
}

type pass4RecoverSessionRepo struct {
	SessionRepository
	appended []Message
}

func (r *pass4RecoverSessionRepo) AppendMessageIdempotent(_ context.Context, msg Message, _ OutboxEvent, _ RunFence) (Message, error) {
	r.appended = append(r.appended, msg)
	return msg, nil
}

func TestRecoverUndispatchedReactToolRejectsInvalidJSONArguments(t *testing.T) {
	tool := &pass4ForbiddenTool{}
	runRepo := &pass4RecoverRunRepo{}
	sessionRepo := &pass4RecoverSessionRepo{}
	worker := &ExecutionWorker{
		runs:     runRepo,
		sessions: sessionRepo,
		clock:    func() time.Time { return time.Now().UTC() },
	}
	run := Run{ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(), Mode: AgentModeReact}
	item := reactToolRecovery{
		assistantID: uuid.New(),
		call:        react.ToolCall{ID: "call-bad", Name: "dangerous_noop", Arguments: json.RawMessage(`{"broken":`)},
	}
	err := worker.recoverUndispatchedReactTool(context.Background(), run, RunFence{Owner: "w1", Token: 1}, singleToolRegistry{tool: tool}, item)
	if err != nil {
		t.Fatalf("recoverUndispatchedReactTool() error = %v", err)
	}
	if tool.invoked {
		t.Fatal("tool must NOT be invoked when persisted tool arguments are malformed JSON")
	}
	if len(runRepo.events) != 1 || runRepo.events[0].Payload["status"] != "invalid_arguments" {
		t.Fatalf("events = %#v, want invalid_arguments", runRepo.events)
	}
}

type pass4FeishuEventStore struct {
	FeishuEventStore
	record FeishuEventRecord
	marked []string
}

func (s *pass4FeishuEventStore) RecordEvent(context.Context, FeishuEventRecord) (bool, error) {
	return false, nil
}

func (s *pass4FeishuEventStore) GetEvent(context.Context, string) (FeishuEventRecord, error) {
	return s.record, nil
}

func (s *pass4FeishuEventStore) MarkEventStatus(_ context.Context, _, status, _ string, _ time.Time) error {
	s.marked = append(s.marked, status)
	return nil
}

type pass4FailingFeishuEnqueuer struct{}

func (pass4FailingFeishuEnqueuer) EnqueueFeishuEvent(context.Context, string, time.Time) error {
	return errors.New("queue down")
}

func TestFeishuIngestDuplicateTerminalEventDoesNotRegressOnEnqueueFailure(t *testing.T) {
	store := &pass4FeishuEventStore{
		record: FeishuEventRecord{EventID: "evt-done", Status: FeishuEventProcessed},
	}
	verifier, err := feishu.NewVerifier(feishu.VerifierConfig{VerificationToken: "verify-token"})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewFeishuIngestService(verifier, store, pass4FailingFeishuEnqueuer{}, FeishuIngestConfig{MaxBodyBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"schema":"2.0","header":{"event_id":"evt-done","event_type":"im.message.receive_v1","tenant_key":"t","token":"verify-token"},"event":{}}`)
	res, err := svc.Handle(context.Background(), feishu.Request{Body: body})
	if err != nil || !res.Accepted {
		t.Fatalf("Handle(duplicate terminal) = (%+v, %v), want accepted nil err", res, err)
	}
	if len(store.marked) != 0 {
		t.Fatalf("terminal event must not be marked failed, marked=%v", store.marked)
	}
}

type pass4SummaryStore struct {
	SummaryRepository
	latestCalls int
	activeV1    SessionSummary
	activeV2    SessionSummary
}

func (s *pass4SummaryStore) LatestSummaryVersion(context.Context, uuid.UUID, uuid.UUID) (int64, error) {
	s.latestCalls++
	// 1st call (before attempt 0): v1; 2nd call (after attempt 0): v2 (concurrent advance!);
	// 3rd & 4th calls (attempt 1): v2 stable.
	if s.latestCalls == 1 {
		return 1, nil
	}
	return 2, nil
}

func (s *pass4SummaryStore) GetActiveSummary(context.Context, uuid.UUID, uuid.UUID) (SessionSummary, bool, error) {
	if s.latestCalls <= 1 {
		return s.activeV1, true, nil
	}
	return s.activeV2, true, nil
}

type pass4SummaryMsgReader struct {
	SummarySourceReader
	messages []Message
}

func (r pass4SummaryMsgReader) ListSummarizableMessages(context.Context, uuid.UUID, uuid.UUID, []uuid.UUID) ([]Message, error) {
	return r.messages, nil
}

type pass4SummaryQueue struct {
	tasks []SummaryTask
}

func (q *pass4SummaryQueue) EnqueueSummary(_ context.Context, task SummaryTask, _ time.Time) error {
	q.tasks = append(q.tasks, task)
	return nil
}

func TestSummaryEnqueueUncoveredTailAvoidsConcurrentOverlap(t *testing.T) {
	userID, sessionID := uuid.New(), uuid.New()
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	m1 := Message{ID: uuid.New(), CreatedAt: base}
	m2 := Message{ID: uuid.New(), CreatedAt: base.Add(time.Minute)}
	m3 := Message{ID: uuid.New(), CreatedAt: base.Add(2 * time.Minute)}
	m4 := Message{ID: uuid.New(), CreatedAt: base.Add(3 * time.Minute)}

	store := &pass4SummaryStore{
		activeV1: SessionSummary{Version: 1, SourceEndMessageID: &m1.ID, SourceEndAt: &m1.CreatedAt, CoveredMessageCount: 1},
		activeV2: SessionSummary{Version: 2, SourceEndMessageID: &m3.ID, SourceEndAt: &m3.CreatedAt, CoveredMessageCount: 3},
	}
	queue := &pass4SummaryQueue{}
	worker := &SummaryWorker{
		summaries: store,
		messages:  pass4SummaryMsgReader{messages: []Message{m2, m3, m4}},
		queue:     queue,
		clock:     func() time.Time { return base.Add(5 * time.Minute) },
		logger:    slog.Default(),
	}
	// Stale task covered m2..m4; while computing from activeV1 (m1), activeV2 (m3) committed concurrently.
	// Retry iteration must recompute from activeV2 so only m4 is enqueued (zero overlap with m2, m3).
	err := worker.enqueueUncoveredTail(context.Background(), SummaryTask{
		UserID: userID, SessionID: sessionID,
		SourceMessageIDs: []uuid.UUID{m2.ID, m3.ID, m4.ID},
		EndMessageID:     m4.ID, EndAt: m4.CreatedAt,
	})
	if err != nil {
		t.Fatalf("enqueueUncoveredTail() error = %v", err)
	}
	if len(queue.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(queue.tasks))
	}
	got := queue.tasks[0]
	if got.BaseVersion != 2 || len(got.SourceMessageIDs) != 1 || got.SourceMessageIDs[0] != m4.ID || got.CoveredMessageCount != 4 {
		t.Fatalf("follow-up task = %+v, want BaseVersion=2 Source=[%v] Covered=4", got, m4.ID)
	}
}

type pass4FeishuOutboundStore struct {
	FeishuOutboundStore
	clearedPosts int
	setPosts     int
	completed    int
	failed       int
	msgID        string
	post         *FeishuOutboundPost
}

func (s *pass4FeishuOutboundStore) CheckOutboundClaim(context.Context, FeishuOutbound, time.Time) error {
	return nil
}

func (s *pass4FeishuOutboundStore) SetOutboundPost(_ context.Context, _ FeishuOutbound, post *FeishuOutboundPost, _ time.Time) error {
	s.post = post
	if post == nil {
		s.clearedPosts++
	} else {
		s.setPosts++
	}
	return nil
}

func (s *pass4FeishuOutboundStore) UpdateOutboundMessageID(_ context.Context, _ FeishuOutbound, messageID string, _ time.Time) error {
	s.msgID = messageID
	return nil
}

func (s *pass4FeishuOutboundStore) CompleteOutbound(context.Context, FeishuOutbound, time.Time) error {
	s.completed++
	return nil
}

func (s *pass4FeishuOutboundStore) FailOutbound(context.Context, FeishuOutbound, string, time.Time, time.Time) error {
	s.failed++
	return nil
}

func (s *pass4FeishuOutboundStore) LatestAssistantMessage(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID) (Message, error) {
	return Message{Role: MessageAssistant, Content: "最终答案"}, nil
}

type pass4FeishuReplySender struct {
	calls int
}

func (s *pass4FeishuReplySender) Reply(_ context.Context, _ string, req feishu.ReplyRequest) (FeishuThreadedMessage, error) {
	s.calls++
	// Reject interactive card with confirmed Feishu rejection code 230001; accept text fallback.
	if req.Type == "interactive" {
		return FeishuThreadedMessage{}, &feishu.APIError{StatusCode: 400, Code: 230001, Message: "card rejected"}
	}
	return FeishuThreadedMessage{MessageID: "om_text_ok"}, nil
}

func (s *pass4FeishuReplySender) UpdateCard(context.Context, string, any) error { return nil }

type pass4FeishuRunReader struct {
	RunRepository
	run Run
}

func (r pass4FeishuRunReader) GetRun(context.Context, uuid.UUID, uuid.UUID) (Run, error) {
	return r.run, nil
}

func (r pass4FeishuRunReader) ListEvents(context.Context, uuid.UUID, uuid.UUID, int64, int) ([]RunEvent, error) {
	return nil, nil
}

func TestFeishuReplyHandleClearsRejectedPersistedPostAndFallsBackToText(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	store := &pass4FeishuOutboundStore{}
	sender := &pass4FeishuReplySender{}
	runID := uuid.New()
	worker, err := NewFeishuReplyWorker(FeishuReplyWorkerDependencies{
		Outbound: store,
		Runs:     pass4FeishuRunReader{run: Run{ID: runID, Status: RunCompleted}},
		Sender:   sender,
		Clock:    func() time.Time { return now },
		Logger:   slog.Default(),
	}, FeishuReplyWorkerConfig{
		WorkerID: "w1", DefaultAppID: "cli_default",
	})
	if err != nil {
		t.Fatal(err)
	}
	outbound := FeishuOutbound{
		ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(), RunID: runID,
		AppID: "cli_default", DefaultRoute: true, ReplyToMessageID: "om_in", Kind: "card",
		Post: &FeishuOutboundPost{
			Request:   feishu.ReplyRequest{Type: "interactive", Content: `{}`, UUID: "old-uuid"},
			StartedAt: now.Add(-10 * time.Second),
		},
	}
	worker.handle(context.Background(), outbound)
	if store.clearedPosts < 1 {
		t.Fatalf("expected persisted rejected Post to be cleared, clearedPosts=%d", store.clearedPosts)
	}
	if store.completed != 1 || store.failed != 0 || store.msgID != "om_text_ok" {
		t.Fatalf("expected fallback text completion, completed=%d failed=%d msgID=%q", store.completed, store.failed, store.msgID)
	}
}
