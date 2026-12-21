package einoext

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// usageState 在 WithTools 产生的副本之间共享调用用量。
type usageState struct {
	calls        atomic.Int64
	inputTokens  atomic.Int64
	outputTokens atomic.Int64
	costBits     atomic.Uint64
	lastMu       sync.Mutex
	last         string
}

// ChatModel 把现有模型路由适配为 Eino ToolCallingChatModel。
// 路由层继续负责候选切换、重试、熔断、Attempt 持久化与预算。
type ChatModel struct {
	router        *model.Router
	specs         []react.ToolSpec
	emitter       Emitter
	state         *usageState
	maxCalls      int
	maxTokens     int
	maxCost       float64
	contextBudget int
	trim          func([]react.Message, int) []react.Message
	softDeadline  time.Time
	clock         func() time.Time
	steerPoll     func(context.Context) []string
}

// NewChatModel 构造 Eino 模型适配器；maxCalls、maxTokens、maxCost 为零时对应限制关闭。
func NewChatModel(router *model.Router, emitter Emitter, maxCalls, maxTokens int, maxCost float64) *ChatModel {
	return &ChatModel{
		router: router, emitter: emitter, state: &usageState{},
		maxCalls: maxCalls, maxTokens: maxTokens, maxCost: maxCost,
	}
}

// SeedUsage 注入审批恢复或崩溃恢复前已落库的步数、Token 与费用累计值。
func (m *ChatModel) SeedUsage(calls, inputTokens, outputTokens int, cost float64) {
	if m == nil || m.state == nil {
		return
	}
	if calls > 0 {
		m.state.calls.Add(int64(calls))
	}
	if inputTokens > 0 {
		m.state.inputTokens.Add(int64(inputTokens))
	}
	if outputTokens > 0 {
		m.state.outputTokens.Add(int64(outputTokens))
	}
	if cost > 0 {
		addCost(m.state, cost)
	}
}

// SetContextTrim 注入上下文预算裁剪器，供续写与收尾调用在追加指令前控制 Prompt 大小。
func (m *ChatModel) SetContextTrim(budget int, trim func([]react.Message, int) []react.Message) {
	if m == nil {
		return
	}
	m.contextBudget = budget
	m.trim = trim
}

// SetSoftDeadline 配置接近截止前的优雅收尾时刻；到点后禁止继续调工具并输出结构化阶段交付报告。
func (m *ChatModel) SetSoftDeadline(deadline time.Time, clock func() time.Time) {
	if m == nil {
		return
	}
	m.softDeadline = deadline
	m.clock = clock
}

// SetSteerPoller 注入运行中人工引导拉取函数，每轮模型调用前增量检查用户新追加的指令。
func (m *ChatModel) SetSteerPoller(poll func(context.Context) []string) {
	if m == nil {
		return
	}
	m.steerPoll = poll
}

func (m *ChatModel) now() time.Time {
	if m != nil && m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

func (m *ChatModel) softDeadlineReached() bool {
	return m != nil && !m.softDeadline.IsZero() && !m.now().Before(m.softDeadline)
}

func (m *ChatModel) applyPendingSteers(ctx context.Context, input []*schema.Message) []*schema.Message {
	if m == nil || m.steerPoll == nil {
		return input
	}
	instructions := m.steerPoll(ctx)
	if len(instructions) == 0 {
		return input
	}
	if m.emitter != nil {
		m.emitter.Emit("run.steer_applied", map[string]any{
			"instructions": instructions,
			"count":        len(instructions),
		})
	}
	var b strings.Builder
	b.WriteString("用户在任务运行中途补充了新的执行指示，请立即按以下最新要求调整后续步骤：\n")
	for i, item := range instructions {
		b.WriteString(fmt.Sprintf("%d. %s\n", i+1, item))
	}
	return m.appendSchemaUserInstruction(input, strings.TrimSpace(b.String()))
}

// appendSchemaUserInstruction 在预算内向消息末尾追加或合并一条 user 引导指令，
// 避免连续两条 user 消息被严格对话模板网关（DeepSeek/Kimi/Anthropic/Gemini）以 400 拒绝。
func (m *ChatModel) appendSchemaUserInstruction(input []*schema.Message, instruction string) []*schema.Message {
	trimmed := strings.TrimSpace(instruction)
	if trimmed == "" {
		return input
	}
	msgs := m.appendReactUserInstruction(ToReactMessages(input), trimmed)
	return ToSchemaMessages(msgs)
}

func (m *ChatModel) appendReactUserInstruction(messages []react.Message, instruction string) []react.Message {
	trimmed := strings.TrimSpace(instruction)
	if trimmed == "" {
		return messages
	}
	base := m.trimWithReserve(messages, react.EstimateTextTokens(trimmed)+12)
	return mergeOrAppendUserMessage(base, trimmed)
}

// mergeOrAppendUserMessage 将新增 user 提示合并到末尾已有 user 消息或作为新 user 消息追加，保证不会出现连续 user 角色。
func mergeOrAppendUserMessage(messages []react.Message, instruction string) []react.Message {
	out := make([]react.Message, len(messages), len(messages)+1)
	copy(out, messages)
	if n := len(out); n > 0 && out[n-1].Role == react.RoleUser {
		prev := strings.TrimSpace(out[n-1].Content)
		if prev == "" {
			out[n-1].Content = instruction
		} else {
			out[n-1].Content = prev + "\n\n" + instruction
		}
		return out
	}
	return append(out, react.Message{Role: react.RoleUser, Content: instruction})
}

// WithTools 返回绑定工具定义的不可变副本，符合 Eino 并发安全约定。
func (m *ChatModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	specs := make([]react.ToolSpec, 0, len(tools))
	for _, info := range tools {
		spec, err := ToolInfoToSpec(info)
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	return &ChatModel{
		router: m.router, specs: specs, emitter: m.emitter, state: m.state,
		maxCalls: m.maxCalls, maxTokens: m.maxTokens, maxCost: m.maxCost,
		contextBudget: m.contextBudget, trim: m.trim,
		softDeadline: m.softDeadline, clock: m.clock, steerPoll: m.steerPoll,
	}, nil
}

// stepLimitInstruction 指导模型在步数耗尽后基于已有观测给出最终结论。
// 收尾调用不携带工具定义，避免模型继续请求无法执行的工具。
const stepLimitInstruction = "已达到工具调用步数上限。请不要再调用任何工具，直接基于上面已获得的信息给出最终结论；若关键信息缺失，请明确说明缺少什么。"

// deadlineLimitInstruction 指导模型在临近时间预算上限时优雅收尾，输出可续接的阶段交付报告。
const deadlineLimitInstruction = "本次长任务即将达到时间预算上限。请不要再调用任何工具，立即整理并输出结构化的阶段交付报告：1) 已完成事项与验证结果；2) 已修改或生成的关键文件/产物；3) 尚未完成项与阻塞原因；4) 下一步建议操作（便于用户一键续跑）。"

// reasoningOnlyRetryWithToolsInstruction 在 ReAct 轮次仅返回思考过程（如输出预算全被思考链耗尽）时引导模型直接行动或作答。
const reasoningOnlyRetryWithToolsInstruction = "上一次输出只包含思考过程，没有给出工具调用或最终答案。请不要再输出冗长思考过程，直接输出下一步所需的工具调用，或基于已有信息直接给出最终答案。"

// reasoningOnlyRetryFinalInstruction 在收尾轮次仅返回思考过程时引导模型直接给出最终结论。
const reasoningOnlyRetryFinalInstruction = "上一次输出只包含思考过程，没有给出最终答案。请不要再输出思考过程，直接给出最终答案。"

// streamSender 统一处理 StreamWriter 写入错误：
// 一旦读取端关闭就停止后续发送，避免向已关闭的流重复写入并放大事件。
type streamSender struct {
	writer *schema.StreamWriter[*schema.Message]
	err    error
}

// send 写入一帧；Send 返回 closed=true 表示读取端已关闭，后续写入全部跳过。
func (s *streamSender) send(message *schema.Message, err error) bool {
	if s == nil || s.writer == nil || s.err != nil {
		return false
	}
	if s.writer.Send(message, err) {
		s.err = errors.New("stream reader closed")
		return false
	}
	return true
}

// Err 返回首次写入错误。
func (s *streamSender) Err() error {
	if s == nil {
		return nil
	}
	return s.err
}

// Generate 执行一次非流式模型调用并记录 Attempt 用量与消息事件。
func (m *ChatModel) Generate(ctx context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	// 发起新一轮模型调用前若累计预算已耗尽（如恢复后历史用量已超限），立即拒绝。
	if budgetErr := m.budgetExceededError(); budgetErr != nil {
		return nil, budgetErr
	}
	if m.stepLimitReached() {
		return m.summarizeWithInstruction(ctx, input, stepLimitInstruction)
	}
	if m.softDeadlineReached() {
		if m.emitter != nil {
			m.emitter.Emit("run.deadline_wrapup", map[string]any{"soft_deadline": m.softDeadline.UTC().Format(time.RFC3339)})
		}
		return m.summarizeWithInstruction(ctx, input, deadlineLimitInstruction)
	}
	input = m.applyPendingSteers(ctx, input)
	if guard := StallGuardFromContext(ctx); guard != nil {
		warning, shouldStop, stalled := guard.OnBeforeModelCallContext(ctx)
		if shouldStop {
			if m.emitter != nil {
				m.emitter.Emit("run.stall_stopped", map[string]any{"stalled_rounds": stalled})
			}
			return m.summarizeWithInstruction(ctx, input, stallStopInstruction)
		}
		if warning != "" {
			if m.emitter != nil {
				m.emitter.Emit("run.stall_warning", map[string]any{"stalled_rounds": stalled})
			}
			input = m.appendSchemaUserInstruction(input, warning)
		}
	}
	step := m.beginStep(ctx)
	callCtx, llmSpan := startLLMSpan(ctx, step, false)
	defer llmSpan.End()
	completion, err := m.router.Complete(callCtx, ToReactMessages(input), m.specs)
	// 每次实际模型调用都立即计入用量，错误与截断路径也不会漏记 Token。
	m.recordUsage(completion)
	if err != nil {
		finishLLMSpan(llmSpan, completion, err)
		m.finishStep(ctx, step, completion, err)
		return nil, err
	}
	if reasonErr := completionResponseError(completion); reasonErr != nil {
		if errors.Is(reasonErr, react.ErrReasoningOnly) && m.budgetExceededError() == nil {
			retryMessages := m.reasoningOnlyMessages(ToReactMessages(input), len(m.specs) > 0)
			retried, retryErr := m.router.Complete(model.WithDisableThinking(callCtx), retryMessages, m.specs)
			m.recordUsage(retried)
			completion = mergeReasoningRetry(completion, retried)
			if retryErr != nil {
				finishLLMSpan(llmSpan, completion, retryErr)
				m.finishStep(ctx, step, completion, retryErr)
				return nil, retryErr
			}
			reasonErr = completionResponseError(completion)
		}
		if reasonErr != nil {
			finishLLMSpan(llmSpan, completion, reasonErr)
			m.finishStep(ctx, step, completion, reasonErr)
			return nil, reasonErr
		}
	}
	// 输出被长度截断时先请求一次续写，避免把半截答案直接返回用户。
	if isLengthFinish(completion) && len(completion.ToolCalls) == 0 {
		completion, err = m.continueCompletion(callCtx, ToReactMessages(input), completion)
		if err != nil {
			finishLLMSpan(llmSpan, completion, err)
			m.finishStep(ctx, step, completion, err)
			return nil, err
		}
		if emptyErr := completionResponseError(completion); emptyErr != nil {
			finishLLMSpan(llmSpan, completion, emptyErr)
			m.finishStep(ctx, step, completion, emptyErr)
			return nil, emptyErr
		}
	}
	// 步骤完成事件在续写合并后发出，Token 口径包含两次真实调用。
	normalizeToolCallIDs(&completion)
	finishLLMSpan(llmSpan, completion, nil)
	m.finishStep(ctx, step, completion, nil)
	m.setLastContent(completion.Content)
	msgID, budgetErr := m.emitAssistant(ctx, completion)
	if budgetErr != nil {
		return nil, budgetErr
	}
	return completionToMessageWithID(completion, msgID), nil
}

// Stream 执行一次流式模型调用；文本增量通过 StreamReader 交给 Eino，
// 完整助手消息在流结束后以 message.created 事件持久化。
func (m *ChatModel) Stream(ctx context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	// 发起新一轮模型调用前若累计预算已耗尽（如恢复后历史用量已超限），立即拒绝。
	if budgetErr := m.budgetExceededError(); budgetErr != nil {
		return nil, budgetErr
	}
	if m.stepLimitReached() {
		return m.summarizeStreamWithInstruction(ctx, input, stepLimitInstruction), nil
	}
	if m.softDeadlineReached() {
		if m.emitter != nil {
			m.emitter.Emit("run.deadline_wrapup", map[string]any{"soft_deadline": m.softDeadline.UTC().Format(time.RFC3339)})
		}
		return m.summarizeStreamWithInstruction(ctx, input, deadlineLimitInstruction), nil
	}
	input = m.applyPendingSteers(ctx, input)
	if guard := StallGuardFromContext(ctx); guard != nil {
		warning, shouldStop, stalled := guard.OnBeforeModelCallContext(ctx)
		if shouldStop {
			if m.emitter != nil {
				m.emitter.Emit("run.stall_stopped", map[string]any{"stalled_rounds": stalled})
			}
			return m.summarizeStreamWithInstruction(ctx, input, stallStopInstruction), nil
		}
		if warning != "" {
			if m.emitter != nil {
				m.emitter.Emit("run.stall_warning", map[string]any{"stalled_rounds": stalled})
			}
			input = m.appendSchemaUserInstruction(input, warning)
		}
	}
	step := m.beginStep(ctx)
	reader, writer := schema.Pipe[*schema.Message](16)
	go func() {
		defer writer.Close()
		callCtx, llmSpan := startLLMSpan(ctx, step, false)
		defer llmSpan.End()
		streamCtx, cancelStream := context.WithCancel(callCtx)
		defer cancelStream()
		sender := &streamSender{writer: writer}
		messages := ToReactMessages(input)
		markupFilter := newStreamMarkupHoldFilter()
		emitCleanDelta := func(delta string) {
			if delta == "" {
				return
			}
			// 客户端已断开或读取端关闭时立即取消上游流，避免继续消费并误写助手消息。
			if !sender.send(&schema.Message{Role: schema.Assistant, Content: delta}, nil) {
				cancelStream()
				return
			}
			if m.emitter != nil {
				m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": delta})
			}
		}
		emitDelta := func(delta string) {
			if safe := markupFilter.Push(delta); safe != "" {
				emitCleanDelta(safe)
			}
		}
		completion, err := m.router.CompleteStream(streamCtx, messages, m.specs, emitDelta)
		m.recordUsage(completion)
		if err != nil {
			finishLLMSpan(llmSpan, completion, err)
			m.finishStep(ctx, step, completion, err)
			sender.send(nil, err)
			return
		}
		if streamErr := sender.Err(); streamErr != nil {
			finishLLMSpan(llmSpan, completion, streamErr)
			m.finishStep(ctx, step, completion, streamErr)
			return
		}
		// 内容审核、工具调用截断与空回答必须在执行工具前终止，避免产生非预期副作用；
		// 仅当模型把全部输出预算耗在思考过程（ErrReasoningOnly）时，关闭思考模式并提示模型直接行动或作答重试一次。
		if reasonErr := completionResponseError(completion); reasonErr != nil {
			if errors.Is(reasonErr, react.ErrReasoningOnly) && m.budgetExceededError() == nil {
				markupFilter = newStreamMarkupHoldFilter()
				retryMessages := m.reasoningOnlyMessages(messages, len(m.specs) > 0)
				retried, retryErr := m.router.CompleteStream(model.WithDisableThinking(streamCtx), retryMessages, m.specs, emitDelta)
				m.recordUsage(retried)
				completion = mergeReasoningRetry(completion, retried)
				if retryErr != nil {
					finishLLMSpan(llmSpan, completion, retryErr)
					m.finishStep(ctx, step, completion, retryErr)
					sender.send(nil, retryErr)
					return
				}
				if streamErr := sender.Err(); streamErr != nil {
					finishLLMSpan(llmSpan, completion, streamErr)
					m.finishStep(ctx, step, completion, streamErr)
					return
				}
				reasonErr = completionResponseError(completion)
			}
			if reasonErr != nil {
				finishLLMSpan(llmSpan, completion, reasonErr)
				m.finishStep(ctx, step, completion, reasonErr)
				sender.send(nil, reasonErr)
				return
			}
		}
		// 校验通过后再把末尾暂存的安全字符（例如普通 "<" 比较符）刷给下游；未解析工具标记已被校验拦截不会下发。
		if tail := markupFilter.Flush(); tail != "" {
			emitCleanDelta(tail)
			if streamErr := sender.Err(); streamErr != nil {
				finishLLMSpan(llmSpan, completion, streamErr)
				m.finishStep(ctx, step, completion, streamErr)
				return
			}
		}
		// 输出被长度截断时续写一次，把两段文本合并成同一条助手消息。
		if isLengthFinish(completion) && len(completion.ToolCalls) == 0 {
			continued, contErr := m.continueStream(streamCtx, messages, step, completion, sender, cancelStream)
			if contErr != nil {
				finishLLMSpan(llmSpan, continued, contErr)
				m.finishStep(ctx, step, continued, contErr)
				sender.send(nil, contErr)
				return
			}
			completion = continued
			if emptyErr := completionResponseError(completion); emptyErr != nil {
				finishLLMSpan(llmSpan, completion, emptyErr)
				m.finishStep(ctx, step, completion, emptyErr)
				sender.send(nil, emptyErr)
				return
			}
		}
		// 步骤事件在续写合并后发出，Token 口径与真实调用一致。
		normalizeToolCallIDs(&completion)
		finishLLMSpan(llmSpan, completion, nil)
		m.finishStep(ctx, step, completion, nil)
		// 预算耗尽必须在发送工具调用帧之前终止，避免 Eino 继续执行工具产生副作用。
		m.setLastContent(completion.Content)
		msgID, budgetErr := m.emitAssistant(ctx, completion)
		if budgetErr != nil {
			sender.send(nil, budgetErr)
			return
		}
		// 最后一帧只携带工具调用、结束原因与持久化消息 ID，正文已通过增量帧发送，避免重复拼接。
		final := completionToMessageWithID(completion, msgID)
		final.Content = ""
		sender.send(final, nil)
	}()
	return reader, nil
}

// RecordExternalUsage 将辅助调用（如 Run 内上下文压缩）产生的 Token 与费用计入本次 Run 实时预算，不消耗 ReAct 步数。
func (m *ChatModel) RecordExternalUsage(inputTokens, outputTokens int, estimatedCost float64) {
	if m == nil || m.state == nil {
		return
	}
	if inputTokens > 0 {
		m.state.inputTokens.Add(int64(inputTokens))
	}
	if outputTokens > 0 {
		m.state.outputTokens.Add(int64(outputTokens))
	}
	if estimatedCost > 0 {
		addCost(m.state, estimatedCost)
	}
}

// Usage 返回模型调用累计用量。
func (m *ChatModel) Usage() (calls int, inputTokens, outputTokens int, estimatedCost float64) {
	if m == nil || m.state == nil {
		return 0, 0, 0, 0
	}
	return int(m.state.calls.Load()), int(m.state.inputTokens.Load()),
		int(m.state.outputTokens.Load()), math.Float64frombits(m.state.costBits.Load())
}

// LastContent 返回最近一次模型响应的完整正文，供 Eino 流式输出为空时兜底。
func (m *ChatModel) LastContent() string {
	if m == nil || m.state == nil {
		return ""
	}
	m.state.lastMu.Lock()
	defer m.state.lastMu.Unlock()
	return m.state.last
}

// stepLimitReached 判断是否已用尽普通模型调用步数；达到上限后转为收尾调用。
func (m *ChatModel) stepLimitReached() bool {
	return m.maxCalls > 0 && int(m.state.calls.Load()) >= m.maxCalls
}

// summarize 在步数耗尽后执行一次不带工具的收尾调用，返回最终结论文本。
func summaryValidationError(completion react.Completion, err error) error {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, react.ErrBudgetExceeded) {
			return err
		}
		return fmt.Errorf("%w: final summary failed: %w", react.ErrStepLimit, err)
	}
	// 收尾答案被截断、审核拦截或为空时不能当作有效结论返回。
	if reasonErr := completionResponseError(completion); reasonErr != nil {
		return reasonErr
	}
	if len(completion.ToolCalls) > 0 {
		return fmt.Errorf("%w: final summary returned tool calls", react.ErrIncompleteToolCall)
	}
	if isLengthFinish(completion) {
		return fmt.Errorf("%w: final summary truncated", react.ErrStepLimit)
	}
	return nil
}

func (m *ChatModel) summarizeWithInstruction(ctx context.Context, input []*schema.Message, instruction string) (*schema.Message, error) {
	step := m.beginFinalStep(ctx)
	callCtx, llmSpan := startLLMSpan(ctx, step, true)
	defer llmSpan.End()
	summaryMsgs := m.summaryMessagesWithInstruction(input, instruction)
	completion, callErr := m.router.Complete(callCtx, summaryMsgs, nil)
	m.recordUsage(completion)
	finalErr := summaryValidationError(completion, callErr)
	if errors.Is(finalErr, react.ErrReasoningOnly) && m.budgetExceededError() == nil {
		retryMsgs := m.reasoningOnlyMessages(summaryMsgs, false)
		retried, retryErr := m.router.Complete(model.WithDisableThinking(callCtx), retryMsgs, nil)
		m.recordUsage(retried)
		completion = mergeReasoningRetry(completion, retried)
		callErr = retryErr
		finalErr = summaryValidationError(completion, retryErr)
	}
	// 长任务收尾报告（如 4 段式阶段交付报告）若被长度截断，允许续写一次，避免前功尽弃判失败。
	if callErr == nil && isLengthFinish(completion) && len(completion.ToolCalls) == 0 && strings.TrimSpace(completion.Content) != "" && m.budgetExceededError() == nil {
		continued, contErr := m.continueFinalCompletion(callCtx, summaryMsgs, completion)
		completion = continued
		finalErr = summaryValidationError(completion, contErr)
	}
	finishLLMSpan(llmSpan, completion, finalErr)
	m.finishStep(ctx, step, completion, finalErr)
	if finalErr != nil {
		return nil, finalErr
	}
	m.setLastContent(completion.Content)
	msgID, budgetErr := m.emitAssistant(ctx, completion)
	if budgetErr != nil {
		return nil, budgetErr
	}
	return completionToMessageWithID(completion, msgID), nil
}

// summarizeStreamWithInstruction 以流式方式执行步数耗尽、临近截止或停滞熔断后的收尾调用。
func (m *ChatModel) summarizeStreamWithInstruction(ctx context.Context, input []*schema.Message, instruction string) *schema.StreamReader[*schema.Message] {
	reader, writer := schema.Pipe[*schema.Message](16)
	go func() {
		defer writer.Close()
		sender := &streamSender{writer: writer}
		step := m.beginFinalStep(ctx)
		callCtx, llmSpan := startLLMSpan(ctx, step, true)
		defer llmSpan.End()
		streamCtx, cancelStream := context.WithCancel(callCtx)
		defer cancelStream()
		summaryMsgs := m.summaryMessagesWithInstruction(input, instruction)
		markupFilter := newStreamMarkupHoldFilter()
		emitCleanDelta := func(delta string) {
			if delta == "" {
				return
			}
			if !sender.send(&schema.Message{Role: schema.Assistant, Content: delta}, nil) {
				cancelStream()
				return
			}
			if m.emitter != nil {
				m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": delta, "final": true})
			}
		}
		emitDelta := func(delta string) {
			if safe := markupFilter.Push(delta); safe != "" {
				emitCleanDelta(safe)
			}
		}
		completion, callErr := m.router.CompleteStream(streamCtx, summaryMsgs, nil, emitDelta)
		m.recordUsage(completion)
		if streamErr := sender.Err(); streamErr != nil {
			finishLLMSpan(llmSpan, completion, streamErr)
			m.finishStep(ctx, step, completion, streamErr)
			return
		}
		finalErr := summaryValidationError(completion, callErr)
		if errors.Is(finalErr, react.ErrReasoningOnly) && m.budgetExceededError() == nil {
			markupFilter = newStreamMarkupHoldFilter()
			retryMsgs := m.reasoningOnlyMessages(summaryMsgs, false)
			retried, retryErr := m.router.CompleteStream(model.WithDisableThinking(streamCtx), retryMsgs, nil, emitDelta)
			m.recordUsage(retried)
			completion = mergeReasoningRetry(completion, retried)
			callErr = retryErr
			if streamErr := sender.Err(); streamErr != nil {
				finishLLMSpan(llmSpan, completion, streamErr)
				m.finishStep(ctx, step, completion, streamErr)
				return
			}
			finalErr = summaryValidationError(completion, retryErr)
		}
		if finalErr == nil {
			if tail := markupFilter.Flush(); tail != "" {
				emitCleanDelta(tail)
				if streamErr := sender.Err(); streamErr != nil {
					finishLLMSpan(llmSpan, completion, streamErr)
					m.finishStep(ctx, step, completion, streamErr)
					return
				}
			}
		}
		// 收尾报告被长度截断时续写一次，把完整交付报告合并落库。
		if callErr == nil && isLengthFinish(completion) && len(completion.ToolCalls) == 0 && strings.TrimSpace(completion.Content) != "" && m.budgetExceededError() == nil {
			continued, contErr := m.continueFinalStream(streamCtx, summaryMsgs, step, completion, sender, cancelStream)
			completion = continued
			if streamErr := sender.Err(); streamErr != nil {
				finishLLMSpan(llmSpan, completion, streamErr)
				m.finishStep(ctx, step, completion, streamErr)
				return
			}
			finalErr = summaryValidationError(completion, contErr)
		}
		finishLLMSpan(llmSpan, completion, finalErr)
		m.finishStep(ctx, step, completion, finalErr)
		if finalErr != nil {
			sender.send(nil, finalErr)
			return
		}
		m.setLastContent(completion.Content)
		msgID, budgetErr := m.emitAssistant(ctx, completion)
		if budgetErr != nil {
			sender.send(nil, budgetErr)
			return
		}
		final := completionToMessageWithID(completion, msgID)
		final.Content = ""
		sender.send(final, nil)
	}()
	return reader
}

func wrapContinuationError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, react.ErrBudgetExceeded) {
		return err
	}
	return fmt.Errorf("%w: continuation failed: %w", react.ErrStepLimit, err)
}

// continueFinalCompletion 在收尾调用被长度截断后执行一次非流式续写（不受常规 maxCalls 限制，但仍受 Token/费用预算约束）。
func (m *ChatModel) continueFinalCompletion(ctx context.Context, messages []react.Message, partial react.Completion) (react.Completion, error) {
	if strings.TrimSpace(partial.Content) == "" {
		return partial, fmt.Errorf("%w: final summary truncated", react.ErrStepLimit)
	}
	if budgetErr := m.budgetExceededError(); budgetErr != nil {
		return partial, budgetErr
	}
	continued, err := m.router.Complete(model.WithDisableThinking(ctx), m.continuationMessages(messages, partial), nil)
	m.recordUsage(continued)
	if err != nil {
		return partial, wrapContinuationError(err)
	}
	return m.mergeContinuation(partial, continued)
}

// continueFinalStream 在流式收尾调用被长度截断后执行一次续写，并在读取端关闭时立即取消上游流。
func (m *ChatModel) continueFinalStream(ctx context.Context, messages []react.Message, step int, partial react.Completion, sender *streamSender, cancelStream context.CancelFunc) (react.Completion, error) {
	if strings.TrimSpace(partial.Content) == "" {
		return partial, fmt.Errorf("%w: final summary truncated", react.ErrStepLimit)
	}
	if budgetErr := m.budgetExceededError(); budgetErr != nil {
		return partial, budgetErr
	}
	if m.emitter != nil {
		m.emitter.Emit("message.truncated", map[string]any{"step": step, "has_partial": true, "final": true})
	}
	filter := react.NewContinuationDeltaFilter(partial.Content)
	markupFilter := newStreamMarkupHoldFilter()
	emitContDelta := func(text string) bool {
		if text == "" {
			return true
		}
		if !sender.send(&schema.Message{Role: schema.Assistant, Content: text}, nil) {
			if cancelStream != nil {
				cancelStream()
			}
			return false
		}
		if m.emitter != nil {
			m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": text, "continuation": true, "final": true})
		}
		return true
	}
	continued, err := m.router.CompleteStream(model.WithDisableThinking(ctx), m.continuationMessages(messages, partial), nil, func(delta string) {
		if delta == "" {
			return
		}
		filtered := filter.Push(delta)
		if filtered == "" {
			return
		}
		if safe := markupFilter.Push(filtered); safe != "" {
			emitContDelta(safe)
		}
	})
	m.recordUsage(continued)
	if err != nil {
		return partial, wrapContinuationError(err)
	}
	if sendErr := sender.Err(); sendErr != nil {
		return partial, sendErr
	}
	merged, mergeErr := m.mergeContinuation(partial, continued)
	if mergeErr != nil {
		return merged, mergeErr
	}
	if filtered := filter.Flush(); filtered != "" {
		if safe := markupFilter.Push(filtered); safe != "" {
			if !emitContDelta(safe) {
				return partial, sender.Err()
			}
		}
	}
	if tail := markupFilter.Flush(); tail != "" {
		if !emitContDelta(tail) {
			return partial, sender.Err()
		}
	}
	return merged, nil
}

// reasoningOnlyMessages 裁剪历史并追加直接作答/调用工具的恢复指令（末尾已是 user 时合并，避免连续 user 400）。
func (m *ChatModel) reasoningOnlyMessages(messages []react.Message, allowTools bool) []react.Message {
	instruction := reasoningOnlyRetryFinalInstruction
	if allowTools {
		instruction = reasoningOnlyRetryWithToolsInstruction
	}
	return m.appendReactUserInstruction(messages, instruction)
}

// mergeReasoningRetry 以恢复重试后的响应为主体，同时保留两次真实调用的累计 Token 与费用。
func mergeReasoningRetry(first, retried react.Completion) react.Completion {
	retried.Usage.InputTokens += first.Usage.InputTokens
	retried.Usage.OutputTokens += first.Usage.OutputTokens
	retried.EstimatedCost += first.EstimatedCost
	return retried
}

// summaryMessagesWithInstruction 在原始上下文后追加禁止继续调用工具的收尾指令（末尾已是 user 时合并，避免连续 user 400）。
func (m *ChatModel) summaryMessagesWithInstruction(input []*schema.Message, instruction string) []react.Message {
	if strings.TrimSpace(instruction) == "" {
		instruction = stepLimitInstruction
	}
	return m.appendReactUserInstruction(ToReactMessages(input), instruction)
}

// beginFinalStep 为收尾调用分配独立步序号并标注 final，便于前端展示。
func (m *ChatModel) beginFinalStep(ctx context.Context) int {
	if m.emitter == nil {
		return 0
	}
	step := m.emitter.NextStep()
	m.emitter.Emit("step.started", map[string]any{"step": step, "final": true})
	return step
}

// continueCompletion 在输出被长度截断后请求一次非流式续写，并合并两次调用用量。
func (m *ChatModel) continueCompletion(ctx context.Context, messages []react.Message, partial react.Completion) (react.Completion, error) {
	if err := m.continuationAllowed(partial); err != nil {
		return partial, err
	}
	continued, err := m.router.Complete(model.WithDisableThinking(ctx), m.continuationMessages(messages, partial), nil)
	m.recordUsage(continued)
	if err != nil {
		return partial, wrapContinuationError(err)
	}
	return m.mergeContinuation(partial, continued)
}

// continueStream 以流式方式续写截断答案，去重后的增量写入同一个 StreamReader，并在读取端关闭时取消上游流。
func (m *ChatModel) continueStream(ctx context.Context, messages []react.Message, step int, partial react.Completion, sender *streamSender, cancelStream ...context.CancelFunc) (react.Completion, error) {
	if err := m.continuationAllowed(partial); err != nil {
		return partial, err
	}
	if m.emitter != nil {
		m.emitter.Emit("message.truncated", map[string]any{"step": step, "has_partial": true})
	}
	var cancelFn context.CancelFunc
	if len(cancelStream) > 0 {
		cancelFn = cancelStream[0]
	}
	filter := react.NewContinuationDeltaFilter(partial.Content)
	markupFilter := newStreamMarkupHoldFilter()
	emitContDelta := func(text string) bool {
		if text == "" {
			return true
		}
		if !sender.send(&schema.Message{Role: schema.Assistant, Content: text}, nil) {
			if cancelFn != nil {
				cancelFn()
			}
			return false
		}
		if m.emitter != nil {
			m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": text, "continuation": true})
		}
		return true
	}
	continued, err := m.router.CompleteStream(model.WithDisableThinking(ctx), m.continuationMessages(messages, partial), nil, func(delta string) {
		if delta == "" {
			return
		}
		filtered := filter.Push(delta)
		if filtered == "" {
			return
		}
		if safe := markupFilter.Push(filtered); safe != "" {
			emitContDelta(safe)
		}
	})
	m.recordUsage(continued)
	if err != nil {
		return partial, wrapContinuationError(err)
	}
	// 读取端已关闭时不再合并续写结果，避免把未送达的文本计入最终答案。
	if sendErr := sender.Err(); sendErr != nil {
		return partial, sendErr
	}
	merged, mergeErr := m.mergeContinuation(partial, continued)
	if mergeErr != nil {
		return merged, mergeErr
	}
	// 短续写只有在路由与最终响应校验都成功后才补发，失败路径不得额外输出。
	if filtered := filter.Flush(); filtered != "" {
		if safe := markupFilter.Push(filtered); safe != "" {
			if !emitContDelta(safe) {
				return partial, sender.Err()
			}
		}
	}
	if tail := markupFilter.Flush(); tail != "" {
		if !emitContDelta(tail) {
			return partial, sender.Err()
		}
	}
	return merged, nil
}

// continuationAllowed 校验续写不会突破步数与预算上限且存在可续写的半截内容。
func (m *ChatModel) continuationAllowed(partial react.Completion) error {
	if strings.TrimSpace(partial.Content) == "" {
		return fmt.Errorf("%w: output truncated", react.ErrStepLimit)
	}
	if budgetErr := m.budgetExceededError(); budgetErr != nil {
		return budgetErr
	}
	// 当前调用已计入 calls，续写是第 calls+1 次真实调用。
	if m.maxCalls > 0 && int(m.state.calls.Load())+1 > m.maxCalls {
		return fmt.Errorf("%w: continuation would exceed step limit", react.ErrStepLimit)
	}
	return nil
}

// continuationMessages 先为续写后缀预留预算再裁剪历史，最后追加半截回答与续写指令。
// 必须先裁剪原历史再追加，避免把半截回答当成旧轮次裁掉。
func (m *ChatModel) continuationMessages(messages []react.Message, partial react.Completion) []react.Message {
	reserve := react.EstimateTextTokens(partial.Content) + react.EstimateTextTokens(react.TextContinuationInstruction) + 16
	base := m.trimWithReserve(messages, reserve)
	return react.ContinuationMessages(base, partial)
}

// trimWithReserve 在追加续写或收尾指令前按剩余预算裁剪基础上下文。
func (m *ChatModel) trimWithReserve(messages []react.Message, reserve int) []react.Message {
	if m.trim == nil || m.contextBudget <= 0 || len(messages) == 0 {
		return messages
	}
	target := m.contextBudget - reserve
	if target < 1 {
		target = 1
	}
	return m.trim(messages, target)
}

// mergeContinuation 合并续写结果与用量；调用次数已在 recordUsage 中按真实调用累计。
func (m *ChatModel) mergeContinuation(partial, continued react.Completion) (react.Completion, error) {
	return react.MergeContinuation(partial, continued)
}

// isLengthFinish 判断供应商是否因输出长度截断而结束。
func isLengthFinish(completion react.Completion) bool {
	return react.IsLengthFinish(completion)
}

func (m *ChatModel) setLastContent(content string) {
	if m == nil || m.state == nil {
		return
	}
	m.state.lastMu.Lock()
	m.state.last = content
	m.state.lastMu.Unlock()
}

func (m *ChatModel) beginStep(ctx context.Context) int {
	// 推进循环守卫轮次，保留跨轮滑动窗口以拦截跨轮及 A/B 交替死循环。
	advanceLoopGuardRound(ctx)
	if m.emitter == nil {
		return 0
	}
	step := m.emitter.NextStep()
	m.emitter.Emit("step.started", map[string]any{"step": step})
	return step
}

func (m *ChatModel) finishStep(ctx context.Context, step int, completion react.Completion, err error) {
	if m.emitter == nil {
		return
	}
	if err != nil {
		m.emitter.Emit("step.failed", map[string]any{"step": step, "error": errorText(err)})
		return
	}
	m.emitter.Emit("step.completed", map[string]any{
		"step": step, "finish_reason": completion.FinishReason,
		"input_tokens": completion.Usage.InputTokens, "output_tokens": completion.Usage.OutputTokens,
	})
}

// recordUsage 在每次真实模型调用返回后立即累计调用次数、Token 与费用。
// 与 emitAssistant 解耦，确保错误、审核拦截与截断续写路径都不会漏记用量。
func (m *ChatModel) recordUsage(completion react.Completion) {
	if m == nil || m.state == nil {
		return
	}
	m.state.calls.Add(1)
	m.state.inputTokens.Add(int64(completion.Usage.InputTokens))
	m.state.outputTokens.Add(int64(completion.Usage.OutputTokens))
	addCost(m.state, completion.EstimatedCost)
}

// emitAssistant 检查 Token/费用预算并发出一条助手消息事件，返回本次落库消息 ID（若发射器提供）供上下文压缩锚定。
// 当本轮已经生成最终纯文本回答（无 ToolCalls）时，增量已推送给用户，必须保留并落库该回答，
// 仅在仍需继续调用工具时以预算超限终止，避免已完整展示给用户的答案被丢弃并报错。
func (m *ChatModel) emitAssistant(ctx context.Context, completion react.Completion) (string, error) {
	if len(completion.ToolCalls) > 0 {
		if budgetErr := m.budgetExceededError(); budgetErr != nil {
			return "", budgetErr
		}
	}
	emitter, ok := EmitterFromContext(ctx)
	if !ok || emitter == nil {
		return "", nil
	}
	calls := make([]ToolCall, 0, len(completion.ToolCalls))
	for _, call := range completion.ToolCalls {
		calls = append(calls, ToolCall{ID: call.ID, Name: call.Name, Arguments: string(call.Arguments)})
	}
	EmitMessage(ctx, emitter.NextMessageIndex(), string(react.RoleAssistant),
		completion.Content, "", "", ToolCallPayload(calls))
	if provider, ok := emitter.(interface{ LastMessageID() string }); ok {
		return provider.LastMessageID(), nil
	}
	return "", nil
}

// budgetExceededError 返回结构化预算超限错误；未超限时返回 nil。
func (m *ChatModel) budgetExceededError() error {
	if !m.budgetExceeded() {
		return nil
	}
	inputTokens, outputTokens, cost := m.state.inputTokens.Load(), m.state.outputTokens.Load(), math.Float64frombits(m.state.costBits.Load())
	return fmt.Errorf("%w: tokens=%d cost=%.4f", react.ErrBudgetExceeded, inputTokens+outputTokens, cost)
}

// budgetExceeded 判断累计 Token 或估算费用是否超过配置上限。
func (m *ChatModel) budgetExceeded() bool {
	if m == nil || m.state == nil {
		return false
	}
	if m.maxTokens > 0 && m.state.inputTokens.Load()+m.state.outputTokens.Load() > int64(m.maxTokens) {
		return true
	}
	if m.maxCost > 0 && math.Float64frombits(m.state.costBits.Load()) > m.maxCost {
		return true
	}
	return false
}

func completionToMessage(completion react.Completion) *schema.Message {
	return completionToMessageWithID(completion, "")
}

func completionToMessageWithID(completion react.Completion, messageID string) *schema.Message {
	message := &schema.Message{
		Role: schema.Assistant, Content: completion.Content,
		ResponseMeta: &schema.ResponseMeta{
			FinishReason: completion.FinishReason,
			Usage: &schema.TokenUsage{
				PromptTokens: completion.Usage.InputTokens, CompletionTokens: completion.Usage.OutputTokens,
			},
		},
	}
	if messageID != "" {
		message.Extra = map[string]any{extraMessageIDKey: messageID}
	}
	for index, call := range completion.ToolCalls {
		position := index
		message.ToolCalls = append(message.ToolCalls, schema.ToolCall{
			Index: &position, ID: call.ID, Type: "function",
			Function: schema.FunctionCall{Name: call.Name, Arguments: string(call.Arguments)},
		})
	}
	return message
}

// completionResponseError 把异常结束原因与空回答统一转换为执行错误。
// ReAct 轮次允许无正文的工具调用，其余校验与文本专用路径共享。
func completionResponseError(completion react.Completion) error {
	return react.ValidateCompletion(completion, true)
}

// errorSecretPatterns 用于在执行事件中脱敏凭证，避免供应商错误回显密钥。
var errorSecretPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)(bearer\s+)?[^\s,;]+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`), `Bearer [REDACTED]`},
	{regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|token|secret|password)\b\s*[:=]\s*[^\s,;&]+`), `${1}=[REDACTED]`},
	{regexp.MustCompile(`(?i)([?&](?:key|api_key|access_token)=)[^&\s]+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(https?://)[^/\s:@]+:[^/\s@]+@`), `${1}[REDACTED]@`},
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	for _, rule := range errorSecretPatterns {
		text = rule.pattern.ReplaceAllString(text, rule.replacement)
	}
	if len(text) > 256 {
		text = truncateUTF8(text, 256)
	}
	return text
}

// IsApprovalRequired 兼容 Eino 错误包装后仍能识别审批门禁。
func IsApprovalRequired(err error) bool {
	return errors.Is(err, react.ErrApprovalRequired)
}

// addCost 用 CAS 累加浮点费用，避免锁开销。
func addCost(state *usageState, value float64) {
	if state == nil || value == 0 {
		return
	}
	for {
		oldBits := state.costBits.Load()
		next := math.Float64frombits(oldBits) + value
		if state.costBits.CompareAndSwap(oldBits, math.Float64bits(next)) {
			return
		}
	}
}

// startLLMSpan 为单次 ReAct 模型步骤建立 OpenTelemetry 子 Span。
func startLLMSpan(ctx context.Context, step int, final bool) (context.Context, trace.Span) {
	return otel.Tracer("harness-agent/agent").Start(ctx, "agent.llm.call",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.Int("agent.step", step),
			attribute.Bool("agent.llm.final", final),
		),
	)
}

// finishLLMSpan 回填模型用量与结束原因并在失败时标记错误状态。
func finishLLMSpan(span trace.Span, completion react.Completion, err error) {
	if span == nil {
		return
	}
	span.SetAttributes(
		attribute.Int("agent.llm.input_tokens", completion.Usage.InputTokens),
		attribute.Int("agent.llm.output_tokens", completion.Usage.OutputTokens),
		attribute.String("agent.llm.finish_reason", completion.FinishReason),
		attribute.Int("agent.llm.tool_calls", len(completion.ToolCalls)),
	)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
}

// validateToolSpecs 保留给测试与后续图编排使用。
func validateToolSpecs(specs []react.ToolSpec) error {
	for _, spec := range specs {
		if strings.TrimSpace(spec.Name) == "" {
			return fmt.Errorf("tool spec name is empty")
		}
	}
	return nil
}

// streamToolMarkupMarkers 与 pkg/agent/react/completion_guard.go 的原生工具调用标记集合保持一致，
// 用于在流式推送阶段拦住未解析的工具调用标记（如 <｜｜dsml｜｜>、<tool_call>），避免污染前端并锁死重试。
var streamToolMarkupMarkers = []string{
	"<｜｜dsml｜｜",
	"<||dsml||",
	"<|dsml|",
	"<｜tool▁calls▁begin｜>",
	"<|tool▁calls▁begin|",
	"<tool_call>",
	"<function_call>",
}

type streamMarkupHoldFilter struct {
	pending string
	blocked bool
}

func newStreamMarkupHoldFilter() *streamMarkupHoldFilter {
	return &streamMarkupHoldFilter{}
}

// Push 在流式增量进入时过滤疑似未解析工具调用标记；常规文本零延迟直通，
// 仅当末尾可能构成标记前缀时暂存少量字符，确认命中完整标记后静默拦截后续增量等待响应守卫拒绝。
func (f *streamMarkupHoldFilter) Push(delta string) string {
	if f == nil || f.blocked || delta == "" {
		return ""
	}
	combined := f.pending + delta
	lower := strings.ToLower(combined)
	for _, marker := range streamToolMarkupMarkers {
		if idx := strings.Index(lower, marker); idx >= 0 {
			f.blocked = true
			f.pending = ""
			// 标记之前如有正常文本先截断不再推送，交由外层 ValidateCompletion 明确报错。
			return ""
		}
	}
	// 检查末尾是否匹配任一标记的真前缀（所有标记均以 '<' 起始）。
	holdFrom := len(combined)
	if lastLT := strings.LastIndexByte(combined, '<'); lastLT >= 0 {
		tail := strings.ToLower(combined[lastLT:])
		for _, marker := range streamToolMarkupMarkers {
			if strings.HasPrefix(marker, tail) {
				holdFrom = lastLT
				break
			}
		}
	}
	f.pending = combined[holdFrom:]
	return combined[:holdFrom]
}

// Flush 在响应校验通过后刷出末尾暂存的普通文本（例如单个 "<" 比较符号）。
func (f *streamMarkupHoldFilter) Flush() string {
	if f == nil || f.blocked || f.pending == "" {
		return ""
	}
	out := f.pending
	f.pending = ""
	return out
}
