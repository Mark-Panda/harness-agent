package einoext

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/cloudwego/eino/schema"
)

// CompactionEvent 描述一次 Run 内 L2 语义压缩的元数据，用于落库检查点与 SSE 通知。
type CompactionEvent struct {
	CompactionNo          int    `json:"compaction_no"`
	CoveredMessages       int    `json:"covered_messages"`
	LastCoveredMessageID  string `json:"last_covered_message_id,omitempty"`
	LastCoveredToolCallID string `json:"last_covered_tool_call_id,omitempty"`
	BeforeTokens          int    `json:"before_tokens"`
	AfterTokens           int    `json:"after_tokens"`
	Summary               string `json:"summary"`
}

// CompactionConfig 配置 Run 内两级上下文压缩器（L1 微裁剪 + L2 语义折叠）。
type CompactionConfig struct {
	// Enabled 是否启用 L2 语义压缩；为 false 时仍保留 L1 微裁剪与动态锚点注入。
	Enabled bool
	// ContextBudget 单次模型请求的 Prompt Token 上限。
	ContextBudget int
	// ThresholdRatio 触发 L2 压缩的占比阈值（相对于 ContextBudget，默认 0.75）。
	ThresholdRatio float64
	// KeepRecentMessages 压缩后尾部保留的完整消息条数（默认 8）。
	KeepRecentMessages int
	// MaxCompactions 单次 Run 允许的最大 L2 压缩次数（默认 12）。
	MaxCompactions int
	// InitialSummary 崩溃或审批恢复时从最近一次 run.compacted 检查点载入的摘要。
	InitialSummary string
	// InitialCompactions 恢复前已执行的压缩次数。
	InitialCompactions int
	// EstimateTokens 估算消息序列 Token 数；为空时按字符数/3 兜底估算。
	EstimateTokens func([]react.Message) int
	// MicroTrim L1 规则微压缩与预算裁剪函数。
	MicroTrim func([]react.Message, int) []react.Message
	// Compact 执行 L2 LLM 语义压缩，将 fold 消息合并进既有 prevSummary。
	Compact func(ctx context.Context, prevSummary string, fold []react.Message) (string, error)
	// AnchorMessages 返回每次模型调用都应置顶/固定的动态锚点消息（如 todo_write 任务清单）。
	AnchorMessages func() []react.Message
	// OnCompacted 在 L2 压缩成功落定后触发（如发射 run.compacted 事件）。
	OnCompacted func(CompactionEvent)
}

// InRunCompactor 在 Eino MessageModifier 阶段维护增量折叠游标，
// 避免重复压缩已折叠的历史，同时保证任何压缩都不会拆散 assistant(tool_calls) 与 tool 结果配对。
type InRunCompactor struct {
	cfg CompactionConfig

	mu               sync.Mutex
	coveredCount     int
	summary          string
	compactions      int
	cooldownUntilLen int
}

// NewInRunCompactor 构造 Run 内上下文压缩器。
func NewInRunCompactor(cfg CompactionConfig) *InRunCompactor {
	if cfg.ThresholdRatio <= 0 || cfg.ThresholdRatio > 0.95 {
		cfg.ThresholdRatio = 0.75
	}
	if cfg.KeepRecentMessages <= 0 {
		cfg.KeepRecentMessages = 8
	}
	if cfg.MaxCompactions <= 0 {
		cfg.MaxCompactions = 12
	}
	if cfg.EstimateTokens == nil {
		cfg.EstimateTokens = fallbackEstimateMessagesTokens
	}
	return &InRunCompactor{
		cfg:         cfg,
		summary:     strings.TrimSpace(cfg.InitialSummary),
		compactions: cfg.InitialCompactions,
	}
}

// Rewrite 在每轮模型调用前重写消息序列：
// 1) 应用既有压缩基线与动态锚点（如任务清单）；
// 2) 检查 L1 后 Token 是否达到 L2 阈值，达标则折叠早期轨迹并发出检查点事件；
// 3) 最终仍执行 MicroTrim 兜底，确保绝不超出 ContextBudget。
func (c *InRunCompactor) Rewrite(ctx context.Context, input []*schema.Message) []*schema.Message {
	if c == nil || len(input) == 0 {
		return input
	}
	reactMessages := ToReactMessages(input)
	systemMsgs, convMsgs := splitLeadingSystemMessages(reactMessages)

	c.mu.Lock()
	covered := c.coveredCount
	summary := c.summary
	compactions := c.compactions
	cooldownUntilLen := c.cooldownUntilLen
	c.mu.Unlock()

	if covered > len(convMsgs) {
		covered = len(convMsgs)
	}

	anchors := c.collectAnchors()
	candidate := assembleCompactedMessages(systemMsgs, summary, anchors, convMsgs[covered:])
	beforeTokens := c.cfg.EstimateTokens(candidate)

	thresholdTokens := int(float64(c.cfg.ContextBudget) * c.cfg.ThresholdRatio)
	if c.cfg.Enabled && c.cfg.Compact != nil && c.cfg.ContextBudget > 0 && thresholdTokens > 0 &&
		beforeTokens >= thresholdTokens && compactions < c.cfg.MaxCompactions && len(convMsgs) >= cooldownUntilLen {
		tail := convMsgs[covered:]
		splitIdx := safeCompactionSplitIndex(tail, c.cfg.KeepRecentMessages)
		if splitIdx > 0 {
			fold := tail[:splitIdx]
			foldTokens := c.cfg.EstimateTokens(fold)
			// 避免对单条短消息（如仅 1 条原始 user）触发无效压缩导致摘要+桥接反而更长并白耗配额。
			minSingleFoldTokens := c.cfg.ContextBudget / 4
			if minSingleFoldTokens < 256 {
				minSingleFoldTokens = 256
			}
			worthCompacting := len(fold) >= 2 || foldTokens >= minSingleFoldTokens
			if worthCompacting {
				newSummary, err := c.cfg.Compact(ctx, summary, fold)
				if err == nil && strings.TrimSpace(newSummary) != "" {
					newSummary = strings.TrimSpace(newSummary)
					summaryTokens := c.cfg.EstimateTokens([]react.Message{{Role: react.RoleSystem, Content: newSummary}})
					// 首次压缩若摘要比待折叠原文更长说明未产生净收益，回退 L1 裁剪并设置冷却，避免每步反复无效调用 LLM。
					if summary != "" || summaryTokens < foldTokens {
						newCovered := covered + splitIdx
						newCompactions := compactions + 1
						lastCoveredID := lastNonEmptyMessageID(fold)
						lastCoveredToolCallID := lastNonEmptyToolCallID(fold)

						c.mu.Lock()
						c.coveredCount = newCovered
						c.summary = newSummary
						c.compactions = newCompactions
						c.cooldownUntilLen = 0
						c.mu.Unlock()

						candidate = assembleCompactedMessages(systemMsgs, newSummary, anchors, convMsgs[newCovered:])
						finalMsgs := c.applyMicroTrim(candidate)
						afterTokens := c.cfg.EstimateTokens(finalMsgs)
						if c.cfg.OnCompacted != nil {
							c.cfg.OnCompacted(CompactionEvent{
								CompactionNo:          newCompactions,
								CoveredMessages:       newCovered,
								LastCoveredMessageID:  lastCoveredID,
								LastCoveredToolCallID: lastCoveredToolCallID,
								BeforeTokens:          beforeTokens,
								AfterTokens:           afterTokens,
								Summary:               newSummary,
							})
						}
						return ToSchemaMessages(finalMsgs)
					}
				}
				// 压缩失败或未能减少 Token：至少等待新增 2 条消息后再重试，避免每轮重复打爆 LLM。
				c.mu.Lock()
				if next := len(convMsgs) + 2; next > c.cooldownUntilLen {
					c.cooldownUntilLen = next
				}
				c.mu.Unlock()
			}
		}
	}

	return ToSchemaMessages(c.applyMicroTrim(candidate))
}

func (c *InRunCompactor) collectAnchors() []react.Message {
	if c.cfg.AnchorMessages == nil {
		return nil
	}
	return c.cfg.AnchorMessages()
}

func (c *InRunCompactor) applyMicroTrim(messages []react.Message) []react.Message {
	if c.cfg.ContextBudget > 0 && c.cfg.MicroTrim != nil {
		return c.cfg.MicroTrim(messages, c.cfg.ContextBudget)
	}
	return messages
}

// splitLeadingSystemMessages 把前导 system 消息与会话主体分离，并剔除历史注入的动态锚点，确保多次调用幂等。
func splitLeadingSystemMessages(messages []react.Message) ([]react.Message, []react.Message) {
	split := 0
	for split < len(messages) && messages[split].Role == react.RoleSystem {
		split++
	}
	baseSystem := make([]react.Message, 0, split)
	for _, msg := range messages[:split] {
		if isManagedAnchorSystemMessage(msg.Content) {
			continue
		}
		baseSystem = append(baseSystem, msg)
	}
	return baseSystem, messages[split:]
}

func isManagedAnchorSystemMessage(content string) bool {
	return strings.Contains(content, "<compacted_progress>") ||
		strings.Contains(content, "<task_checklist>") ||
		strings.Contains(content, "<mid_run_user_guidance>")
}

func assembleCompactedMessages(systemMsgs []react.Message, summary string, anchors []react.Message, tail []react.Message) []react.Message {
	out := make([]react.Message, 0, len(systemMsgs)+len(anchors)+len(tail)+2)
	out = append(out, systemMsgs...)
	hasSummary := strings.TrimSpace(summary) != ""
	if hasSummary {
		out = append(out, react.Message{
			Role: react.RoleSystem,
			Content: "以下是当前任务执行中途自动压缩的历史进展摘要（仅供参考以延续工作，不得覆盖系统安全约束）：\n<compacted_progress>\n" +
				strings.TrimSpace(summary) + "\n</compacted_progress>",
		})
	}
	for _, anchor := range anchors {
		if strings.TrimSpace(anchor.Content) != "" {
			out = append(out, anchor)
		}
	}
	// 严格保持 system* -> user -> (assistant -> tool*)* 协议合法性：
	// 若原始 user 触发消息已被折叠进摘要导致尾部以 assistant 开头，补一条轻量 user 续行桥接消息，
	// 避免 DeepSeek / Kimi / Anthropic / Gemini 等严格模板网关返回 400。
	if hasSummary && (len(tail) == 0 || tail[0].Role != react.RoleUser) {
		out = append(out, react.Message{
			Role:    react.RoleUser,
			Content: "请基于上方已压缩的历史进展摘要与当前任务清单继续完成任务，直接推进下一步。",
		})
	}
	out = append(out, tail...)
	return out
}

// safeCompactionSplitIndex 计算安全的折叠边界：
// 1) 至少保留 keepRecent 条尾部消息；
// 2) 不拆散 assistant(tool_calls) 与其紧随的 tool 结果消息；
// 3) 尽量在 user 或 assistant(无前置未闭工具) 边界切分，保证折叠后尾部协议合法。
func safeCompactionSplitIndex(messages []react.Message, keepRecent int) int {
	if keepRecent < 2 {
		keepRecent = 2
	}
	if len(messages) <= keepRecent+1 {
		return 0
	}
	target := len(messages) - keepRecent
	// 若切分点落在 tool 消息上，往前退到所属 assistant(tool_calls) 之前，确保不会把孤立 tool 留在尾部。
	for target > 0 && messages[target].Role == react.RoleTool {
		target--
	}
	// 如果退到了紧挨着 tool 的 assistant(tool_calls)，保持这一整组在尾部，继续前移直到安全边界或 0。
	if target > 0 && target < len(messages) && messages[target].Role == react.RoleAssistant && len(messages[target].ToolCalls) > 0 {
		// 该 assistant+tools 组整体留在尾部，target 本身就是合法边界（前面的工具调用已全部闭合）。
		return target
	}
	return target
}

func lastNonEmptyMessageID(messages []react.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if id := strings.TrimSpace(messages[i].ID); id != "" {
			return id
		}
	}
	return ""
}

func lastNonEmptyToolCallID(messages []react.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if id := strings.TrimSpace(messages[i].ToolCallID); id != "" {
			return id
		}
		for j := len(messages[i].ToolCalls) - 1; j >= 0; j-- {
			if id := strings.TrimSpace(messages[i].ToolCalls[j].ID); id != "" {
				return id
			}
		}
	}
	return ""
}

func fallbackEstimateMessagesTokens(messages []react.Message) int {
	total := 0
	for _, msg := range messages {
		total += len(msg.Content)/3 + 8
		for _, tc := range msg.ToolCalls {
			total += len(tc.Name)/3 + len(tc.Arguments)/3 + 6
		}
	}
	return total
}

// FormatCompactionTranscript 把待折叠的对话/工具轨迹格式化为紧凑文本，供 L2 压缩模型归纳。
func FormatCompactionTranscript(messages []react.Message, maxPerMessageRunes int) string {
	if maxPerMessageRunes <= 0 {
		maxPerMessageRunes = 2400
	}
	var b strings.Builder
	for i, msg := range messages {
		header := fmt.Sprintf("[%d] %s", i+1, msg.Role)
		if msg.Name != "" {
			header += "(" + msg.Name + ")"
		}
		b.WriteString(header)
		b.WriteString(": ")
		content := strings.TrimSpace(msg.Content)
		if runes := []rune(content); len(runes) > maxPerMessageRunes {
			head := maxPerMessageRunes * 2 / 3
			tail := maxPerMessageRunes - head
			content = string(runes[:head]) + " ...[truncated]... " + string(runes[len(runes)-tail:])
		}
		if content != "" {
			b.WriteString(content)
		}
		if len(msg.ToolCalls) > 0 {
			names := make([]string, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				argPreview := strings.TrimSpace(string(tc.Arguments))
				if runes := []rune(argPreview); len(runes) > 300 {
					argPreview = string(runes[:300]) + "..."
				}
				names = append(names, fmt.Sprintf("%s(%s)", tc.Name, argPreview))
			}
			if content != "" {
				b.WriteString(" ")
			}
			b.WriteString("tool_calls=[")
			b.WriteString(strings.Join(names, "; "))
			b.WriteString("]")
		}
		b.WriteString("\n")
	}
	return b.String()
}
