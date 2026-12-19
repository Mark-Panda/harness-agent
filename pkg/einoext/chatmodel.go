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
	}, nil
}

// stepLimitInstruction 指导模型在步数耗尽后基于已有观测给出最终结论。
// 收尾调用不携带工具定义，避免模型继续请求无法执行的工具。
const stepLimitInstruction = "已达到工具调用步数上限。请不要再调用任何工具，直接基于上面已获得的信息给出最终结论；若关键信息缺失，请明确说明缺少什么。"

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
		return m.summarize(ctx, input)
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
	if budgetErr := m.emitAssistant(ctx, completion); budgetErr != nil {
		return nil, budgetErr
	}
	return completionToMessage(completion), nil
}

// Stream 执行一次流式模型调用；文本增量通过 StreamReader 交给 Eino，
// 完整助手消息在流结束后以 message.created 事件持久化。
func (m *ChatModel) Stream(ctx context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	// 发起新一轮模型调用前若累计预算已耗尽（如恢复后历史用量已超限），立即拒绝。
	if budgetErr := m.budgetExceededError(); budgetErr != nil {
		return nil, budgetErr
	}
	if m.stepLimitReached() {
		return m.summarizeStream(ctx, input), nil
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
		emitDelta := func(delta string) {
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
		// 输出被长度截断时续写一次，把两段文本合并成同一条助手消息。
		if isLengthFinish(completion) && len(completion.ToolCalls) == 0 {
			continued, contErr := m.continueStream(callCtx, messages, step, completion, sender)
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
		if budgetErr := m.emitAssistant(ctx, completion); budgetErr != nil {
			sender.send(nil, budgetErr)
			return
		}
		// 最后一帧只携带工具调用与结束原因，正文已通过增量帧发送，避免重复拼接。
		final := completionToMessage(completion)
		final.Content = ""
		sender.send(final, nil)
	}()
	return reader, nil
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

func (m *ChatModel) summarize(ctx context.Context, input []*schema.Message) (*schema.Message, error) {
	step := m.beginFinalStep(ctx)
	callCtx, llmSpan := startLLMSpan(ctx, step, true)
	defer llmSpan.End()
	summaryMsgs := m.summaryMessages(input)
	completion, err := m.router.Complete(callCtx, summaryMsgs, nil)
	m.recordUsage(completion)
	finalErr := summaryValidationError(completion, err)
	if errors.Is(finalErr, react.ErrReasoningOnly) && m.budgetExceededError() == nil {
		retryMsgs := m.reasoningOnlyMessages(summaryMsgs, false)
		retried, retryErr := m.router.Complete(model.WithDisableThinking(callCtx), retryMsgs, nil)
		m.recordUsage(retried)
		completion = mergeReasoningRetry(completion, retried)
		finalErr = summaryValidationError(completion, retryErr)
	}
	finishLLMSpan(llmSpan, completion, finalErr)
	m.finishStep(ctx, step, completion, finalErr)
	if finalErr != nil {
		return nil, finalErr
	}
	m.setLastContent(completion.Content)
	if budgetErr := m.emitAssistant(ctx, completion); budgetErr != nil {
		return nil, budgetErr
	}
	return completionToMessage(completion), nil
}

// summarizeStream 以流式方式执行步数耗尽后的收尾调用。
func (m *ChatModel) summarizeStream(ctx context.Context, input []*schema.Message) *schema.StreamReader[*schema.Message] {
	reader, writer := schema.Pipe[*schema.Message](16)
	go func() {
		defer writer.Close()
		sender := &streamSender{writer: writer}
		step := m.beginFinalStep(ctx)
		callCtx, llmSpan := startLLMSpan(ctx, step, true)
		defer llmSpan.End()
		summaryMsgs := m.summaryMessages(input)
		emitDelta := func(delta string) {
			if delta == "" {
				return
			}
			if !sender.send(&schema.Message{Role: schema.Assistant, Content: delta}, nil) {
				return
			}
			if m.emitter != nil {
				m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": delta, "final": true})
			}
		}
		completion, err := m.router.CompleteStream(callCtx, summaryMsgs, nil, emitDelta)
		m.recordUsage(completion)
		finalErr := summaryValidationError(completion, err)
		if errors.Is(finalErr, react.ErrReasoningOnly) && m.budgetExceededError() == nil {
			retryMsgs := m.reasoningOnlyMessages(summaryMsgs, false)
			retried, retryErr := m.router.CompleteStream(model.WithDisableThinking(callCtx), retryMsgs, nil, emitDelta)
			m.recordUsage(retried)
			completion = mergeReasoningRetry(completion, retried)
			finalErr = summaryValidationError(completion, retryErr)
		}
		finishLLMSpan(llmSpan, completion, finalErr)
		m.finishStep(ctx, step, completion, finalErr)
		if finalErr != nil {
			sender.send(nil, finalErr)
			return
		}
		m.setLastContent(completion.Content)
		if budgetErr := m.emitAssistant(ctx, completion); budgetErr != nil {
			sender.send(nil, budgetErr)
			return
		}
		final := completionToMessage(completion)
		final.Content = ""
		sender.send(final, nil)
	}()
	return reader
}

// reasoningOnlyMessages 裁剪历史并追加直接作答/调用工具的恢复指令。
func (m *ChatModel) reasoningOnlyMessages(messages []react.Message, allowTools bool) []react.Message {
	instruction := reasoningOnlyRetryFinalInstruction
	if allowTools {
		instruction = reasoningOnlyRetryWithToolsInstruction
	}
	suffix := react.Message{Role: react.RoleUser, Content: instruction}
	base := m.trimWithReserve(messages, react.EstimateTextTokens(suffix.Content)+8)
	return append(base, suffix)
}

// mergeReasoningRetry 以恢复重试后的响应为主体，同时保留两次真实调用的累计 Token 与费用。
func mergeReasoningRetry(first, retried react.Completion) react.Completion {
	retried.Usage.InputTokens += first.Usage.InputTokens
	retried.Usage.OutputTokens += first.Usage.OutputTokens
	retried.EstimatedCost += first.EstimatedCost
	return retried
}

// summaryMessages 在原始上下文后追加禁止继续调用工具的收尾指令。
func (m *ChatModel) summaryMessages(input []*schema.Message) []react.Message {
	messages := ToReactMessages(input)
	suffix := react.Message{Role: react.RoleUser, Content: stepLimitInstruction}
	messages = m.trimWithReserve(messages, react.EstimateTextTokens(suffix.Content)+8)
	return append(messages, suffix)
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
		return partial, fmt.Errorf("%w: continuation failed: %w", react.ErrStepLimit, err)
	}
	return m.mergeContinuation(partial, continued)
}

// continueStream 以流式方式续写截断答案，去重后的增量写入同一个 StreamReader。
func (m *ChatModel) continueStream(ctx context.Context, messages []react.Message, step int, partial react.Completion, sender *streamSender) (react.Completion, error) {
	if err := m.continuationAllowed(partial); err != nil {
		return partial, err
	}
	if m.emitter != nil {
		m.emitter.Emit("message.truncated", map[string]any{"step": step, "has_partial": true})
	}
	filter := react.NewContinuationDeltaFilter(partial.Content)
	continued, err := m.router.CompleteStream(model.WithDisableThinking(ctx), m.continuationMessages(messages, partial), nil, func(delta string) {
		if delta == "" {
			return
		}
		filtered := filter.Push(delta)
		if filtered == "" {
			return
		}
		if !sender.send(&schema.Message{Role: schema.Assistant, Content: filtered}, nil) {
			return
		}
		if m.emitter != nil {
			m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": filtered, "continuation": true})
		}
	})
	m.recordUsage(continued)
	if err != nil {
		return partial, fmt.Errorf("%w: continuation failed: %w", react.ErrStepLimit, err)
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
		if !sender.send(&schema.Message{Role: schema.Assistant, Content: filtered}, nil) {
			return partial, sender.Err()
		}
		if m.emitter != nil {
			m.emitter.Emit("message.delta", map[string]any{"step": step, "delta": filtered, "continuation": true})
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

// emitAssistant 检查 Token/费用预算并发出一条助手消息事件。
// 当本轮已经生成最终纯文本回答（无 ToolCalls）时，增量已推送给用户，必须保留并落库该回答，
// 仅在仍需继续调用工具时以预算超限终止，避免已完整展示给用户的答案被丢弃并报错。
func (m *ChatModel) emitAssistant(ctx context.Context, completion react.Completion) error {
	if len(completion.ToolCalls) > 0 {
		if budgetErr := m.budgetExceededError(); budgetErr != nil {
			return budgetErr
		}
	}
	emitter, ok := EmitterFromContext(ctx)
	if !ok || emitter == nil {
		return nil
	}
	calls := make([]ToolCall, 0, len(completion.ToolCalls))
	for _, call := range completion.ToolCalls {
		calls = append(calls, ToolCall{ID: call.ID, Name: call.Name, Arguments: string(call.Arguments)})
	}
	EmitMessage(ctx, emitter.NextMessageIndex(), string(react.RoleAssistant),
		completion.Content, "", "", ToolCallPayload(calls))
	return nil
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
	message := &schema.Message{
		Role: schema.Assistant, Content: completion.Content,
		ResponseMeta: &schema.ResponseMeta{
			FinishReason: completion.FinishReason,
			Usage: &schema.TokenUsage{
				PromptTokens: completion.Usage.InputTokens, CompletionTokens: completion.Usage.OutputTokens,
			},
		},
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
