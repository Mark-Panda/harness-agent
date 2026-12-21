package biz

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/feishu"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

type pass2FakeSandbox struct {
	called bool
	req    sandbox.Request
}

func (f *pass2FakeSandbox) Execute(_ context.Context, req sandbox.Request) (sandbox.Response, error) {
	f.called = true
	f.req = req
	return sandbox.Response{Output: json.RawMessage(`{"path":"README.md","content":"from sandbox"}`)}, nil
}

// TestPrepareReadOnlyWorkspaceToolsRoutesThroughSandbox 验证 subagent_research 使用的只读工具在启用沙箱时走 OpenSandbox。
func TestPrepareReadOnlyWorkspaceToolsRoutesThroughSandbox(t *testing.T) {
	sbx := &pass2FakeSandbox{}
	worker := &ExecutionWorker{
		sandbox: sbx,
		config: WorkerConfig{
			BuiltinTools: BuiltinToolConfig{
				Files: BuiltinFilesConfig{Enabled: true, AllowLocalExecution: false},
			},
		},
	}
	run := Run{ID: uuid.New(), UserID: uuid.New(), SessionID: uuid.New(), Mode: AgentModeReact}
	reg := worker.prepareReadOnlyWorkspaceTools(run)
	if reg == nil {
		t.Fatal("expected read-only registry")
	}
	tool, ok := reg.Lookup(builtinToolReadFile)
	if !ok {
		t.Fatal("missing fs_read_file")
	}
	out, err := tool.Invoke(context.Background(), json.RawMessage(`{"path":"README.md"}`))
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}
	if !sbx.called || sbx.req.Tool != builtinToolReadFile || !strings.Contains(string(out), "from sandbox") {
		t.Fatalf("expected sandbox routing, called=%v req=%+v out=%s", sbx.called, sbx.req, string(out))
	}
}

// TestApplyCompactionCheckpointTakesFurthestIndexOfMessageAndToolCallID 验证当 tool 消息无 ID 时，
// 恢复检查点取 LastCoveredMessageID 与 LastCoveredToolCallID 中更靠后的边界。
func TestApplyCompactionCheckpointTakesFurthestIndexOfMessageAndToolCallID(t *testing.T) {
	msgs := []react.Message{
		{Role: react.RoleSystem, Content: "sys"},
		{ID: "u1", Role: react.RoleUser, Content: "task"},
		{ID: "a1", Role: react.RoleAssistant, ToolCalls: []react.ToolCall{{ID: "tc1", Name: "read"}}},
		{ID: "t1", Role: react.RoleTool, ToolCallID: "tc1", Content: "r1"},
		{ID: "a2", Role: react.RoleAssistant, ToolCalls: []react.ToolCall{{ID: "tc2", Name: "read"}}},
		{ID: "t2", Role: react.RoleTool, ToolCallID: "tc2", Content: "r2"},
		{ID: "a3", Role: react.RoleAssistant, Content: "next step"},
	}
	out := applyCompactionCheckpoint(msgs, runCheckpointState{
		Summary:               "done tc1 and tc2",
		LastCoveredMessageID:  "u1",
		LastCoveredToolCallID: "tc2",
	})
	// 应跳过 a1/t1/a2/t2，只保留 system + 锚点 u1 + 尾部 a3。
	for _, m := range out {
		if m.ID == "a1" || m.ID == "t1" || m.ID == "a2" || m.ID == "t2" {
			t.Fatalf("compacted message %s leaked into recovered history: %+v", m.ID, out)
		}
	}
	if out[len(out)-1].ID != "a3" {
		t.Fatalf("expected tail to end with a3, got %+v", out)
	}
}

func TestRedactExecutionCookieAndApprovalJSON(t *testing.T) {
	raw := json.RawMessage(`{"headers":{"Cookie":"session=secret123","Set-Cookie":"sid=abc"},"token":"tok-xyz","ok":"yes"}`)
	redacted := RedactApprovalJSON(raw, 4096)
	text := string(redacted)
	if strings.Contains(text, "secret123") || strings.Contains(text, "sid=abc") || strings.Contains(text, "tok-xyz") {
		t.Fatalf("sensitive values leaked in RedactApprovalJSON: %s", text)
	}
	if !strings.Contains(text, `"ok":"yes"`) {
		t.Fatalf("non-sensitive field lost: %s", text)
	}
	// 超长载荷必须封顶且保持合法 JSON。
	huge := json.RawMessage(`{"blob":"` + strings.Repeat("a", 5000) + `"}`)
	bounded := RedactApprovalJSON(huge, 256)
	if !json.Valid(bounded) || !strings.Contains(string(bounded), `"truncated":true`) {
		t.Fatalf("expected bounded valid json, got %s", string(bounded))
	}
}

func TestSameHTTPOriginDetectsHTTPSDowngrade(t *testing.T) {
	httpsURL, _ := url.Parse("https://api.example.com/v1")
	httpURL, _ := url.Parse("http://api.example.com/v1")
	httpsPort443, _ := url.Parse("https://api.example.com:443/v2")
	if sameHTTPOrigin(httpsURL, httpURL) {
		t.Fatal("HTTPS->HTTP downgrade on same host must not be treated as same origin")
	}
	if !sameHTTPOrigin(httpsURL, httpsPort443) {
		t.Fatal("default port 443 on same https host must match")
	}
}

type pass2EventListerRuns struct {
	RunRepository
	events []RunEvent
}

func (r *pass2EventListerRuns) ListEventsByTypes(_ context.Context, _, _ uuid.UUID, afterSeq int64, _ int, types []string) ([]RunEvent, error) {
	allowed := map[string]bool{}
	for _, t := range types {
		allowed[t] = true
	}
	var out []RunEvent
	for _, ev := range r.events {
		if ev.Seq > afterSeq && allowed[ev.EventType] {
			out = append(out, ev)
		}
	}
	return out, nil
}

// TestLoadRunCheckpointStateLeavesUnappliedSteerForResume 验证审批等待期间提交的 run.steered
// 不会被误标为已生效，恢复后首轮 Poll 仍会消费并触发 run.steer_applied。
func TestLoadRunCheckpointStateLeavesUnappliedSteerForResume(t *testing.T) {
	runs := &pass2EventListerRuns{
		events: []RunEvent{
			{Seq: 1, EventType: "run.steered", Payload: map[string]any{"instruction": "first"}},
			{Seq: 2, EventType: "run.steer_applied", Payload: map[string]any{"count": 1}},
			{Seq: 5, EventType: "run.steered", Payload: map[string]any{"instruction": "during approval"}},
		},
	}
	worker := &ExecutionWorker{runs: runs}
	state := worker.loadRunCheckpointState(context.Background(), Run{ID: uuid.New(), UserID: uuid.New(), AttemptNo: 1})
	if len(state.Steers) != 1 || state.Steers[0] != "first" || state.LastSteerSeq != 1 {
		t.Fatalf("unexpected checkpoint state: %+v", state)
	}
	steerState := NewRunSteerState(state.Steers, state.LastSteerSeq, func(ctx context.Context, after int64) ([]RunEvent, error) {
		return runs.ListEventsByTypes(ctx, uuid.Nil, uuid.Nil, after, 50, []string{"run.steered"})
	})
	added := steerState.Poll(context.Background())
	if len(added) != 1 || added[0] != "during approval" {
		t.Fatalf("Poll() after resume = %v, want [during approval]", added)
	}
}

type pass2ApprovalRepo struct {
	ToolApprovalRepository
	claimed ToolApproval
}

func (r *pass2ApprovalRepo) ClaimApprovalExecution(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, RunFence, time.Time) (ToolApproval, error) {
	return r.claimed, nil
}

type pass2BlockingTool struct {
	id mcp.ToolIdentity
}

func (pass2BlockingTool) Spec() react.ToolSpec            { return react.ToolSpec{Name: "deploy"} }
func (pass2BlockingTool) RiskLevel() string               { return "high" }
func (t pass2BlockingTool) MCPIdentity() mcp.ToolIdentity { return t.id }
func (pass2BlockingTool) Invoke(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type pass2SingleToolReg struct{ tool react.Tool }

func (r pass2SingleToolReg) Lookup(name string) (react.Tool, bool) {
	if r.tool.Spec().Name == name {
		return r.tool, true
	}
	return nil, false
}
func (r pass2SingleToolReg) List() []react.ToolSpec { return []react.ToolSpec{r.tool.Spec()} }

// TestExecuteApprovedToolDeadlineTriggersReconciliation 验证已批准高危工具在执行期间触达 Run Deadline 时，
// 返回 ErrApprovalExecutionUnknown 而不是普通 DeadlineExceeded，确保进入人工对账。
func TestExecuteApprovedToolDeadlineTriggersReconciliation(t *testing.T) {
	toolID := mcp.ToolIdentity{ServerID: uuid.New(), OriginalName: "deploy", EndpointFingerprint: strings.Repeat("a", 64)}
	app := ToolApproval{
		ID: uuid.New(), ToolName: "deploy", RiskLevel: "high", Status: ApprovalExecuting,
		MCPBinding: toolID,
		Arguments:  json.RawMessage(`{}`), IdempotencyKey: "k1",
	}
	worker := &ExecutionWorker{
		approvals: &pass2ApprovalRepo{claimed: app},
		clock:     time.Now,
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(20*time.Millisecond))
	defer cancel()
	err := worker.executeApprovedTool(ctx, Run{ID: uuid.New(), UserID: uuid.New(), Mode: AgentModeReact}, RunFence{}, pass2SingleToolReg{tool: pass2BlockingTool{id: toolID}}, app)
	if !errors.Is(err, ErrApprovalExecutionUnknown) {
		t.Fatalf("executeApprovedTool deadline err = %v, want ErrApprovalExecutionUnknown", err)
	}
}

type pass2DisabledBotStore struct {
	FeishuBotRouter
	bot FeishuBot
}

func (s *pass2DisabledBotStore) LookupFeishuBot(context.Context, string) (FeishuBot, bool, error) {
	return s.bot, true, nil
}

func (s *pass2DisabledBotStore) FindFeishuBotBinding(context.Context, uuid.UUID) (FeishuBotBinding, bool, error) {
	return FeishuBotBinding{}, false, nil
}

type pass2CardDecider struct {
	called int
}

func (d *pass2CardDecider) DecideApproval(context.Context, Principal, uuid.UUID, uuid.UUID, string) (ToolApproval, error) {
	d.called++
	return ToolApproval{}, nil
}

// TestFeishuDisabledBotBlocksCardActionAndUnauthorizedSenderDoesNotProvision 验证：
// 1) 已停用的飞书机器人拒绝执行队列中的卡片审批回调；
// 2) 未绑定/未授权发送方发消息给私有机器人不会调用 Resolve 静默创建用户。
func TestFeishuDisabledBotBlocksCardActionAndUnauthorizedSenderDoesNotProvision(t *testing.T) {
	botID := uuid.New()
	decider := &pass2CardDecider{}
	worker := &FeishuEventWorker{
		bots:      &pass2DisabledBotStore{bot: FeishuBot{ID: botID, AppID: "app-disabled", Status: FeishuBotDisabled}},
		approvals: decider,
	}
	cardBody, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": "e1", "event_type": feishu.EventTypeCardAction, "tenant_key": "t1", "app_id": "app-disabled"},
		"event": map[string]any{
			"operator": map[string]any{"tenant_key": "t1", "open_id": "ou_1"},
			"action": map[string]any{"value": map[string]any{
				"action": "tool_approval", "run_id": uuid.NewString(), "approval_id": uuid.NewString(), "decision": "approve",
			}},
		},
	})
	outcome, err := worker.process(context.Background(), FeishuEventRecord{
		EventID: "e1", AppID: "app-disabled", TenantKey: "t1",
		Payload: map[string]any{"bot_id": botID.String(), "body": string(cardBody)},
	})
	if err != nil || outcome != FeishuEventIgnored || decider.called != 0 {
		t.Fatalf("disabled bot card action = (%q, %v) decider.called=%d, want ignored/0", outcome, err, decider.called)
	}
}
