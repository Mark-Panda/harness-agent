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

// WithoutEmitter 清除上下文中的事件发射器，用于只读子代理隔离中间消息事件。
func WithoutEmitter(ctx context.Context) context.Context {
	return context.WithValue(ctx, emitterContextKey{}, Emitter(nil))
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

// LoopGuardSnapshot 是可持久化到 Redis 的工具循环守卫快照。
type LoopGuardSnapshot struct {
	Window      []string       `json:"window"`
	WarnedRound map[string]int `json:"warned_round,omitempty"`
	Round       int            `json:"round"`
}

// LoopGuardStore 定义按 (user_id, session_id, run_id) 持久化的工具调用去重存储端口（Redis）。
type LoopGuardStore interface {
	Load(ctx context.Context) (LoopGuardSnapshot, bool, error)
	Save(ctx context.Context, snapshot LoopGuardSnapshot) error
}

// LoopGuard 记录本次 Run 滑动窗口内相同工具调用的累计次数，防止模型跨轮或同批次原地循环。
// 采用跨轮滑动窗口 + 规范化参数哈希：连续重复与 A/B 交替重复都会被识别；
// 配置 LoopGuardStore（Redis）后，审批暂停恢复与崩溃接管均保留历史计数，不会归零。
type LoopGuard struct {
	mu          sync.Mutex
	window      []string
	windowLimit int
	counts      map[string]int
	warnedRound map[string]int
	round       int
	threshold   int
	store       LoopGuardStore
	loaded      bool
}

// repeatedToolCallContent 是首次达到重复阈值时回填模型的纠偏提示。
const repeatedToolCallContent = `{"error":"repeated_tool_call","hint":"相同工具调用已重复多次，工具未再执行；请总结已有结果、补充缺失信息或改用其他参数或工具。"}`

// NewLoopGuard 构造工具循环守卫；窗口大小按阈值自适应，兼顾 A/B 交替检测与正常多步复用。
func NewLoopGuard(threshold int) *LoopGuard {
	return NewLoopGuardWithStore(threshold, nil)
}

// NewLoopGuardWithStore 构造支持持久化存储（如 Redis）的工具循环守卫。
func NewLoopGuardWithStore(threshold int, store LoopGuardStore) *LoopGuard {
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
		store:       store,
	}
}

func (g *LoopGuard) hydrateLocked(ctx context.Context) {
	if g.loaded || g.store == nil {
		return
	}
	g.loaded = true
	snapshot, found, err := g.store.Load(ctx)
	if err != nil || !found {
		return
	}
	if len(snapshot.Window) > g.windowLimit {
		snapshot.Window = snapshot.Window[len(snapshot.Window)-g.windowLimit:]
	}
	g.window = append(g.window[:0], snapshot.Window...)
	g.counts = make(map[string]int, len(g.window))
	for _, h := range g.window {
		g.counts[h]++
	}
	g.warnedRound = make(map[string]int, len(snapshot.WarnedRound))
	for k, v := range snapshot.WarnedRound {
		if g.counts[k] > 0 {
			g.warnedRound[k] = v
		}
	}
	if snapshot.Round > g.round {
		g.round = snapshot.Round
	}
}

func (g *LoopGuard) persistLocked(ctx context.Context) {
	if g.store == nil {
		return
	}
	warned := make(map[string]int, len(g.warnedRound))
	for k, v := range g.warnedRound {
		warned[k] = v
	}
	windowCopy := append([]string(nil), g.window...)
	_ = g.store.Save(ctx, LoopGuardSnapshot{
		Window:      windowCopy,
		WarnedRound: warned,
		Round:       g.round,
	})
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

// isPollingTool 判断是否为长程后台轮询工具；该类工具在等待耗时命令产生新输出期间合法重复相同参数，
// 停滞检测交由 StallGuard（剔除动态耗时字段后的观测哈希）统一管控，不由 3 次阈值循环守卫误杀。
func isPollingTool(name string) bool {
	return name == "shell_bg_poll"
}

// checkToolCall 统计滑动窗口内的工具调用指纹并决定是否放行。
// 首次达到阈值返回纠偏提示，给模型至少一轮自我修正机会；下一轮仍重复则返回 ErrToolLoop 终止 Run。
func (g *LoopGuard) checkToolCall(ctx context.Context, name, arguments string) (string, error) {
	if g == nil || isPollingTool(name) {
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
	g.hydrateLocked(ctx)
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
		g.persistLocked(ctx)
		return "", nil
	}
	warnedAt, alreadyWarned := g.warnedRound[hash]
	if count == g.threshold && !alreadyWarned {
		g.warnedRound[hash] = g.round
		g.persistLocked(ctx)
		return repeatedToolCallContent, nil
	}
	// 同一模型轮次内并行发出多条相同重复调用时，仍先返回纠偏提示，确保模型有机会在下一轮修正。
	if alreadyWarned && g.round > 0 && warnedAt == g.round {
		g.persistLocked(ctx)
		return repeatedToolCallContent, nil
	}
	g.persistLocked(ctx)
	return "", fmt.Errorf("%w: %s repeated %d times", react.ErrToolLoop, name, count)
}

// Repeated 判断工具调用是否达到重复阈值；保留给不关心终止语义的调用方。
func (g *LoopGuard) Repeated(name, arguments string) bool {
	content, err := g.checkToolCall(context.Background(), name, arguments)
	return err != nil || content != ""
}

// AdvanceRound 推进模型轮次计数，保留滑动窗口以检测跨轮与 A/B 交替死循环。
func (g *LoopGuard) AdvanceRound() {
	g.AdvanceRoundContext(context.Background())
}

// AdvanceRoundContext 使用调用方上下文推进模型轮次计数，及时响应取消与截止时间。
func (g *LoopGuard) AdvanceRoundContext(ctx context.Context) {
	if g == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	g.hydrateLocked(ctx)
	g.round++
	g.persistLocked(ctx)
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
		guard.AdvanceRoundContext(ctx)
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
