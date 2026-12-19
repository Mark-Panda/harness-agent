package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/google/uuid"
)

// 审批相关错误，供上层决定暂停、恢复或进入人工对账。
var (
	// ErrApprovalPending Run 仍存在待决策审批，不得继续执行。
	ErrApprovalPending = errors.New("run has pending tool approvals")
	// ErrApprovalExecutionUnknown 审批已进入执行态但结果未知，必须人工对账，禁止盲目重试。
	ErrApprovalExecutionUnknown = errors.New("tool approval execution state is unknown")
	// ErrToolResultPersistence 工具副作用已执行但结果无法落库，必须人工对账，禁止自动重试导致重复副作用。
	ErrToolResultPersistence = errors.New("tool result persistence failed")
	// ErrApprovalDeliveryUnsupported 当前审批仓储不具备原子投递能力，禁止退回非原子写入链。
	ErrApprovalDeliveryUnsupported = errors.New("atomic approval delivery is unavailable")
)

// ApprovalStatus 是工具审批的生命周期状态。
type ApprovalStatus string

const (
	// ApprovalPending 等待人工决策。
	ApprovalPending ApprovalStatus = "pending"
	// ApprovalApproved 已批准，等待 Worker 执行。
	ApprovalApproved ApprovalStatus = "approved"
	// ApprovalDenied 已拒绝，工具不得执行。
	ApprovalDenied ApprovalStatus = "denied"
	// ApprovalExecuting 已进入执行态；崩溃后结果未知，需对账。
	ApprovalExecuting ApprovalStatus = "executing"
	// ApprovalExecuted 工具执行成功，结果已保存。
	ApprovalExecuted ApprovalStatus = "executed"
	// ApprovalFailed 工具执行失败，已保存脱敏错误。
	ApprovalFailed ApprovalStatus = "failed"
)

// ApprovalDecision 是人工决策取值。
type ApprovalDecision string

const (
	// ApprovalDecisionApprove 批准执行。
	ApprovalDecisionApprove ApprovalDecision = "approve"
	// ApprovalDecisionDeny 拒绝执行。
	ApprovalDecisionDeny ApprovalDecision = "deny"
)

// ToolApproval 是一次中高风险工具调用的人工审批聚合。
type ToolApproval struct {
	// ID 审批唯一标识。
	ID uuid.UUID
	// RunID 所属 Run。
	RunID uuid.UUID
	// StepID 请求审批的工具步骤，可为空。
	StepID *uuid.UUID
	// SessionID 发起工具调用的会话；零值表示主会话。
	SessionID uuid.UUID
	// UserID 所属用户，RLS 隔离键；决策人必须与之一致。
	UserID uuid.UUID
	// ToolCallID 模型产生的工具调用 ID。
	ToolCallID string
	// ToolName 规范化工具名。
	ToolName string
	// MCPBinding 审批时实际选择的工具目标，旧审批的值为空。
	MCPBinding mcp.ToolIdentity
	// Arguments 待确认的工具参数快照，必须为合法 JSON。
	Arguments json.RawMessage
	// RiskLevel 风险等级：low/medium/high。
	RiskLevel string
	// Status 审批状态。
	Status ApprovalStatus
	// IdempotencyKey 工具执行幂等键，崩溃恢复时用于识别重复副作用。
	IdempotencyKey string
	// ResultJSON 工具执行成功的结果快照。
	ResultJSON json.RawMessage
	// ErrorCode 执行失败业务码。
	ErrorCode string
	// ErrorMessage 脱敏执行失败原因。
	ErrorMessage string
	// DecidedBy 决策人用户 ID。
	DecidedBy *uuid.UUID
	// DecidedAt 决策时间（UTC）。
	DecidedAt *time.Time
	// DeliveredAt 结果回填为 tool 消息的时间（UTC）。
	DeliveredAt *time.Time
	// CreatedAt 创建时间（UTC）。
	CreatedAt time.Time
	// UpdatedAt 更新时间（UTC）。
	UpdatedAt time.Time
}

// ToolApprovalRepository 定义审批持久化契约，所有方法强制携带 userID。
type ToolApprovalRepository interface {
	// CreateApproval 幂等创建审批；同一 Run 与 tool_call_id 重复时返回既有记录。
	CreateApproval(ctx context.Context, approval ToolApproval) (ToolApproval, error)
	// GetApproval 按用户与审批 ID 读取。
	GetApproval(ctx context.Context, userID, approvalID uuid.UUID) (ToolApproval, error)
	// ListApprovals 按创建时间升序返回 Run 的全部审批。
	ListApprovals(ctx context.Context, userID, runID uuid.UUID) ([]ToolApproval, error)
	// CountPendingApprovals 统计 Run 中仍待决策的审批数量。
	CountPendingApprovals(ctx context.Context, userID, runID uuid.UUID) (int, error)
	// DecideApproval 锁定父 Run 后以 CAS 方式把 pending 推进到 approved/denied；重复相同决策幂等返回。
	DecideApproval(ctx context.Context, userID, runID, approvalID uuid.UUID, decision ApprovalDecision, decidedBy uuid.UUID, now time.Time) (ToolApproval, error)
	// ClaimApprovalExecution 仅在 Run 租约有效时允许领取审批。
	ClaimApprovalExecution(ctx context.Context, userID, runID, approvalID uuid.UUID, fence RunFence, now time.Time) (ToolApproval, error)
	// FinishApprovalExecution 以 CAS 方式把 executing 推进到 executed/failed，并保存结果或脱敏错误。
	FinishApprovalExecution(ctx context.Context, userID, approvalID uuid.UUID, status ApprovalStatus, result json.RawMessage, errorCode, errorMessage string, now time.Time) (ToolApproval, error)
	// MarkApprovalDelivered 记录结果已回填为 tool 消息，重复调用幂等。
	MarkApprovalDelivered(ctx context.Context, userID, approvalID uuid.UUID, now time.Time) (ToolApproval, error)
}

// ApprovalDelivery 包含一次审批结果投递的全部持久化事实。
type ApprovalDelivery struct {
	Approval    ToolApproval
	Message     Message
	Outbox      OutboxEvent
	Event       RunEvent
	Fence       RunFence
	Now         time.Time
	StepPayload *ExecutionPayload
	StepUpdate  *StepUpdate
}

// AtomicApprovalDeliveryRepository 在一个事务中提交审批消息、Outbox、Run 事件、投递时间与步骤结算。
type AtomicApprovalDeliveryRepository interface {
	DeliverApprovalAtomically(ctx context.Context, delivery ApprovalDelivery) (Message, error)
}

// TransitionApprovalStatus 校验审批状态迁移；非法迁移返回 ErrResourceConflict。
func TransitionApprovalStatus(current, next ApprovalStatus) error {
	allowed := false
	switch current {
	case ApprovalPending:
		allowed = next == ApprovalApproved || next == ApprovalDenied
	case ApprovalApproved:
		allowed = next == ApprovalExecuting
	case ApprovalExecuting:
		allowed = next == ApprovalExecuted || next == ApprovalFailed
	}
	if !allowed {
		return fmt.Errorf("%w: approval cannot transition from %s to %s", ErrResourceConflict, current, next)
	}
	return nil
}

// ApprovalTerminal 判断审批是否已结束，终态不得再被决策或执行推进。
func ApprovalTerminal(status ApprovalStatus) bool {
	return status == ApprovalExecuted || status == ApprovalFailed || status == ApprovalDenied
}

// ParseApprovalDecision 校验并转换人工决策取值。
func ParseApprovalDecision(raw string) (ApprovalDecision, error) {
	switch ApprovalDecision(raw) {
	case ApprovalDecisionApprove, ApprovalDecisionDeny:
		return ApprovalDecision(raw), nil
	default:
		return "", invalid("approval decision must be approve or deny")
	}
}

// approvalRating 判断风险等级是否必须人工审批；unknown 等级按高风险处理以失败关闭。
func approvalRequired(riskLevel string) bool {
	return riskLevel != "low"
}

// snapshotApprovalMode 读取 Run 快照中固化的助手工具审批模式。
// 共享群聊、缺失字段或非法取值一律按需要审批处理，保证失败关闭。
func snapshotApprovalMode(run Run) AgentApprovalMode {
	if isFeishuSharedGroup(run) {
		return AgentApprovalRequired
	}
	if snapshotApprovalModeValue(run.ConfigSnapshot) == string(AgentApprovalAuto) {
		return AgentApprovalAuto
	}
	return AgentApprovalRequired
}

func snapshotApprovalModeValue(snapshot map[string]any) string {
	if snapshot == nil {
		return ""
	}
	if nested, ok := snapshot["published_snapshot"].(map[string]any); ok {
		if mode := readApprovalModeFromMap(nested); mode != "" {
			return mode
		}
	}
	return readApprovalModeFromMap(snapshot)
}

func readApprovalModeFromMap(root map[string]any) string {
	if root == nil {
		return ""
	}
	if mode := approvalModeString(root["approval_mode"]); mode != "" {
		return mode
	}
	if agent, ok := root["agent"].(map[string]any); ok {
		return approvalModeString(agent["approval_mode"])
	}
	return ""
}

func approvalModeString(raw any) string {
	switch value := raw.(type) {
	case string:
		return value
	case AgentApprovalMode:
		return string(value)
	default:
		return ""
	}
}

// approvalRequiredForRun 结合助手的审批模式与工具风险等级判断是否必须人工审批。
// 全自动模式（auto）下所有工具免审批自动执行；其余情况按风险等级失败关闭。
func approvalRequiredForRun(run Run, riskLevel string) bool {
	if snapshotApprovalMode(run) == AgentApprovalAuto {
		return false
	}
	return approvalRequired(riskLevel)
}
