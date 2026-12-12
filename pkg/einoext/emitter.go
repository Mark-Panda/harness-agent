package einoext

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

// Emitter 将 Eino 模型/工具执行事实转换为现有 RunEvent。
type Emitter interface {
	// Emit 追加一个执行事件。
	Emit(eventType string, payload map[string]any)
	// NextMessageIndex 分配会话消息序号。
	NextMessageIndex() int
	// NextStep 分配 ReAct 步序号。
	NextStep() int
}

type emitterContextKey struct{}

// WithEmitter 把事件发射器注入 Eino 调用上下文。
func WithEmitter(ctx context.Context, emitter Emitter) context.Context {
	if emitter == nil {
		return ctx
	}
	return context.WithValue(ctx, emitterContextKey{}, emitter)
}

// EmitterFromContext 读取当前事件发射器。
func EmitterFromContext(ctx context.Context) (Emitter, bool) {
	emitter, ok := ctx.Value(emitterContextKey{}).(Emitter)
	return emitter, ok
}

// EmitMessage 从上下文读取发射器并追加一条消息创建事件。
func EmitMessage(ctx context.Context, index int, role, content, toolCallID, name string, toolCalls []map[string]any) {
	emitter, ok := EmitterFromContext(ctx)
	if !ok || emitter == nil {
		return
	}
	payload := map[string]any{"index": index, "role": role, "content": content}
	if toolCallID != "" {
		payload["tool_call_id"] = toolCallID
	}
	if name != "" {
		payload["name"] = name
	}
	if len(toolCalls) > 0 {
		payload["tool_calls"] = toolCalls
	}
	emitter.Emit("message.created", payload)
}

// ToolCallPayload 转换工具调用为事件载荷。
func ToolCallPayload(calls []ToolCall) []map[string]any {
	result := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		result = append(result, map[string]any{
			"id": call.ID, "name": call.Name, "arguments": call.Arguments,
		})
	}
	return result
}

// ToolCall 是 Eino 适配层使用的工具调用元数据。
type ToolCall struct {
	// ID 调用 ID。
	ID string
	// Name 工具名。
	Name string
	// Arguments JSON 参数。
	Arguments string
}

// LoopGuard 记录本次 Run 滑动窗口内相同工具调用的累计次数，防止模型跨轮或同批次原地循环。
// 采用跨轮滑动窗口 + 规范化参数哈希：连续重复与 A/B 交替重复都会被识别；
// 当旧调用滑出窗口后，经过有效进展的合法再次查询不会被误判。
type LoopGuard struct {
	mu          sync.Mutex
	window      []string
	windowLimit int
	counts      map[string]int
	warnedRound map[string]int
	round       int
	threshold   int
}

// repeatedToolCallContent 是首次达到重复阈值时回填模型的纠偏提示。
const repeatedToolCallContent = `{"error":"repeated_tool_call","hint":"相同工具调用已重复多次，工具未再执行；请总结已有结果、补充缺失信息或改用其他参数或工具。"}`

// NewLoopGuard 构造工具循环守卫；窗口大小按阈值自适应，兼顾 A/B 交替检测与正常多步复用。
func NewLoopGuard(threshold int) *LoopGuard {
	if threshold <= 0 {
		threshold = 3
	}
	windowLimit := threshold * 4
	if windowLimit < 12 {
		windowLimit = 12
	}
	return &LoopGuard{
		window:      make([]string, 0, windowLimit),
		windowLimit: windowLimit,
		counts:      make(map[string]int),
		warnedRound: make(map[string]int),
		threshold:   threshold,
	}
}

// canonicalToolArguments 对合法 JSON 参数做规范序列化，避免空白或键顺序差异绕过重复检测。
func canonicalToolArguments(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return ""
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return trimmed
	}
	canonical, err := json.Marshal(decoded)
	if err != nil {
		return trimmed
	}
	return string(canonical)
}

// checkToolCall 统计滑动窗口内的工具调用指纹并决定是否放行。
// 首次达到阈值返回纠偏提示，给模型至少一轮自我修正机会；下一轮仍重复则返回 ErrToolLoop 终止 Run。
func (g *LoopGuard) checkToolCall(_ context.Context, name, arguments string) (string, error) {
	if g == nil {
		return "", nil
	}
	sum := sha256.Sum256([]byte(name + "\x00" + canonicalToolArguments(arguments)))
	hash := hex.EncodeToString(sum[:])
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.counts == nil {
		g.counts = make(map[string]int)
	}
	if g.warnedRound == nil {
		g.warnedRound = make(map[string]int)
	}
	if g.windowLimit <= 0 {
		g.windowLimit = max(g.threshold*4, 12)
	}
	// 先淘汰滑出窗口的最旧记录，再把当前调用压入窗口。
	if len(g.window) >= g.windowLimit {
		evicted := g.window[0]
		copy(g.window, g.window[1:])
		g.window = g.window[:len(g.window)-1]
		if g.counts[evicted] <= 1 {
			delete(g.counts, evicted)
			delete(g.warnedRound, evicted)
		} else {
			g.counts[evicted]--
		}
	}
	g.window = append(g.window, hash)
	g.counts[hash]++
	count := g.counts[hash]
	if count < g.threshold {
		return "", nil
	}
	warnedAt, alreadyWarned := g.warnedRound[hash]
	if count == g.threshold && !alreadyWarned {
		g.warnedRound[hash] = g.round
		return repeatedToolCallContent, nil
	}
	// 同一模型轮次内并行发出多条相同重复调用时，仍先返回纠偏提示，确保模型有机会在下一轮修正。
	if alreadyWarned && g.round > 0 && warnedAt == g.round {
		return repeatedToolCallContent, nil
	}
	return "", fmt.Errorf("%w: %s repeated %d times", react.ErrToolLoop, name, count)
}

// Repeated 判断工具调用是否达到重复阈值；保留给不关心终止语义的调用方。
func (g *LoopGuard) Repeated(name, arguments string) bool {
	content, err := g.checkToolCall(context.Background(), name, arguments)
	return err != nil || content != ""
}

// AdvanceRound 推进模型轮次计数，保留滑动窗口以检测跨轮与 A/B 交替死循环。
func (g *LoopGuard) AdvanceRound() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.round++
	g.mu.Unlock()
}

// ResetRound 显式清空滑动窗口与轮次计数，仅用于测试或显式重置场景。
func (g *LoopGuard) ResetRound() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.window = g.window[:0]
	g.counts = make(map[string]int)
	g.warnedRound = make(map[string]int)
	g.round = 0
	g.mu.Unlock()
}

// advanceLoopGuardRound 推进当前上下文中的循环守卫轮次。
func advanceLoopGuardRound(ctx context.Context) {
	if guard := LoopGuardFromContext(ctx); guard != nil {
		guard.AdvanceRound()
	}
}

type loopGuardContextKey struct{}

// WithLoopGuard 注入本次 Run 的工具循环守卫。
func WithLoopGuard(ctx context.Context, guard *LoopGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, loopGuardContextKey{}, guard)
}

// LoopGuardFromContext 读取工具循环守卫。
func LoopGuardFromContext(ctx context.Context) *LoopGuard {
	guard, _ := ctx.Value(loopGuardContextKey{}).(*LoopGuard)
	return guard
}
