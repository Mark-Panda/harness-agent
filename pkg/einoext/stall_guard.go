package einoext

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
)

const (
	// stallWarningInstruction 在检测到连续无进展时注入的反思引导提示。
	stallWarningInstruction = "【系统反思提示】检测到连续多轮工具调用失败或未产生新进展。请立即停止重复试错，重新审视根因并更换实现/排查路径；若确属外部环境或权限阻塞，请直接向用户清晰汇报已完成部分与具体阻塞点。"
	// stallStopInstruction 在反思提示后仍持续无进展时触发的无工具收尾指令。
	stallStopInstruction = "连续多轮工具调用仍未取得实质进展，系统已停止继续调用工具。请不要再请求工具，基于已获得的全部信息客观总结已完成的工作、遇到的具体阻塞以及建议的下一步。"
)

// StallGuardSnapshot 是可持久化到 Redis 的停滞守卫快照，用于跨审批暂停与崩溃恢复保留停滞计数。
type StallGuardSnapshot struct {
	StalledRounds    int      `json:"stalled_rounds"`
	WarnedInStreak   bool     `json:"warned_in_streak,omitempty"`
	WarningDelivered bool     `json:"warning_delivered,omitempty"`
	SeenOutputs      []string `json:"seen_outputs,omitempty"`
}

// StallGuardStore 定义按 (user_id, session_id, run_id) 持久化的停滞守卫存储端口。
type StallGuardStore interface {
	Load(ctx context.Context) (StallGuardSnapshot, bool, error)
	Save(ctx context.Context, snapshot StallGuardSnapshot) error
}

// StallGuardConfig 配置连续无进展检测与反思熔断参数。
type StallGuardConfig struct {
	Enabled   bool
	WarnSteps int
	StopSteps int
	Store     StallGuardStore
}

// StallGuard 监控长程任务每一轮的工具执行产出：
// - 任一工具成功产生新进展（写操作成功，或读/轮询产生未见过的有效输出）时清零停滞计数；
// - 整轮全部工具失败或仅产出与历史完全相同的重复观测时累加停滞计数；
// - 达到 WarnSteps 注入反思提示；再连续 StopSteps 无进展则优雅进入无工具收尾总结。
type StallGuard struct {
	mu               sync.Mutex
	enabled          bool
	warnSteps        int
	stopSteps        int
	stalledRounds    int
	warnedInStreak   bool
	warningDelivered bool
	roundHadTools    bool
	roundMadeProg    bool
	seenOutputs      map[string]struct{}
	seenOrder        []string
	maxSeenOutputs   int
	store            StallGuardStore
	loaded           bool
}

// NewStallGuard 构造停滞检测守卫。
func NewStallGuard(cfg StallGuardConfig) *StallGuard {
	if !cfg.Enabled {
		return nil
	}
	warn := cfg.WarnSteps
	if warn <= 0 {
		warn = 6
	}
	stop := cfg.StopSteps
	if stop <= 0 {
		stop = 3
	}
	return &StallGuard{
		enabled:        true,
		warnSteps:      warn,
		stopSteps:      stop,
		seenOutputs:    make(map[string]struct{}, 64),
		maxSeenOutputs: 128,
		store:          cfg.Store,
	}
}

type stallGuardContextKey struct{}

// WithStallGuard 将停滞守卫注入执行上下文。
func WithStallGuard(ctx context.Context, guard *StallGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, stallGuardContextKey{}, guard)
}

// StallGuardFromContext 从执行上下文读取停滞守卫。
func StallGuardFromContext(ctx context.Context) *StallGuard {
	guard, _ := ctx.Value(stallGuardContextKey{}).(*StallGuard)
	return guard
}

// RecordToolOutcome 记录本轮单次工具调用的结果，用于判断本轮是否取得实质进展。
func (g *StallGuard) RecordToolOutcome(toolName, status, output string) {
	g.RecordToolOutcomeContext(context.Background(), toolName, status, output)
}

// RecordToolOutcomeContext 在指定上下文中记录工具产出，并按需从持久化存储还原历史状态。
func (g *StallGuard) RecordToolOutcomeContext(ctx context.Context, toolName, status, output string) {
	if g == nil || !g.enabled {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hydrateLocked(ctx)
	g.roundHadTools = true
	if status != "completed" {
		return
	}
	if toolOutputHasError(output) {
		return
	}
	// 写/变更/计划类工具成功直接记为取得进展。
	if isMutatingOrProgressTool(toolName) {
		g.roundMadeProg = true
		return
	}
	// 读/查/轮询类工具产出未见过的新观测内容记为进展；完全相同的重复输出不计进展。
	digest := hashObservation(toolName, output)
	if _, seen := g.seenOutputs[digest]; !seen {
		g.recordSeenLocked(digest)
		g.roundMadeProg = true
	}
}

// OnBeforeModelCall 在新一轮模型调用前结算上一轮的工具进展状态：
// 返回 (warningText, shouldStop, stalledRounds)。
func (g *StallGuard) OnBeforeModelCall() (string, bool, int) {
	return g.OnBeforeModelCallContext(context.Background())
}

// OnBeforeModelCallContext 结算本轮停滞状态并将最新快照持久化至 Store（如 Redis）。
func (g *StallGuard) OnBeforeModelCallContext(ctx context.Context) (string, bool, int) {
	if g == nil || !g.enabled {
		return "", false, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hydrateLocked(ctx)
	changed := false
	if g.roundHadTools {
		if g.roundMadeProg {
			g.stalledRounds = 0
			g.warnedInStreak = false
			g.warningDelivered = false
		} else {
			g.stalledRounds++
		}
		g.roundHadTools = false
		g.roundMadeProg = false
		changed = true
	}
	if g.stalledRounds >= g.warnSteps+g.stopSteps {
		if changed {
			g.persistLocked(ctx)
		}
		return "", true, g.stalledRounds
	}
	if g.stalledRounds >= g.warnSteps && !g.warningDelivered {
		g.warnedInStreak = true
		g.warningDelivered = true
		g.persistLocked(ctx)
		return stallWarningInstruction, false, g.stalledRounds
	}
	if changed {
		g.persistLocked(ctx)
	}
	return "", false, g.stalledRounds
}

func (g *StallGuard) hydrateLocked(ctx context.Context) {
	if g.loaded || g.store == nil {
		return
	}
	g.loaded = true
	snap, found, err := g.store.Load(ctx)
	if err != nil || !found {
		return
	}
	g.stalledRounds = snap.StalledRounds
	g.warnedInStreak = snap.WarnedInStreak
	g.warningDelivered = snap.WarningDelivered
	for _, digest := range snap.SeenOutputs {
		if digest == "" {
			continue
		}
		if _, exists := g.seenOutputs[digest]; !exists {
			g.recordSeenLocked(digest)
		}
	}
}

func (g *StallGuard) persistLocked(ctx context.Context) {
	if g.store == nil {
		return
	}
	seenCopy := append([]string(nil), g.seenOrder...)
	_ = g.store.Save(ctx, StallGuardSnapshot{
		StalledRounds:    g.stalledRounds,
		WarnedInStreak:   g.warnedInStreak,
		WarningDelivered: g.warningDelivered,
		SeenOutputs:      seenCopy,
	})
}

func (g *StallGuard) recordSeenLocked(digest string) {
	if len(g.seenOrder) >= g.maxSeenOutputs {
		evicted := g.seenOrder[0]
		copy(g.seenOrder, g.seenOrder[1:])
		g.seenOrder = g.seenOrder[:len(g.seenOrder)-1]
		delete(g.seenOutputs, evicted)
	}
	g.seenOrder = append(g.seenOrder, digest)
	g.seenOutputs[digest] = struct{}{}
}

// isMutatingOrProgressTool 仅包含明确产生持久化文件/进程/脚本变更的写操作工具。
// shell_exec（可能是只读 ls/cat）与 todo_write（可能反复提交相同清单）走去重观测哈希判定，
// 产生新输出或新状态时才清零停滞计数，防止重复只读命令或原地改清单绕过停滞熔断。
func isMutatingOrProgressTool(name string) bool {
	switch name {
	case "fs_write_file", "fs_edit_file", "shell_bg_start", "shell_bg_kill", "skill_run_script":
		return true
	default:
		return false
	}
}

func toolOutputHasError(output string) bool {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return false
	}
	if rawErr, ok := payload["error"]; ok && rawErr != nil && strings.TrimSpace(asString(rawErr)) != "" {
		return true
	}
	if code, ok := payload["exit_code"].(float64); ok && int(code) != 0 {
		return true
	}
	return false
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func hashObservation(toolName, output string) string {
	normalized := normalizeObservationForHash(output)
	sum := sha256.Sum256([]byte(toolName + "\x00" + normalized))
	return hex.EncodeToString(sum[:16])
}

// normalizeObservationForHash 剔除工具响应中的易变计时/时间戳字段（如 shell_bg_poll 的 duration_ms），
// 避免挂死的轮询或重复读操作因毫秒耗时变化产生不同哈希而绕过停滞检测。
func normalizeObservationForHash(output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return trimmed
	}
	delete(payload, "duration_ms")
	delete(payload, "elapsed_ms")
	delete(payload, "timestamp")
	canonical, err := json.Marshal(payload)
	if err != nil {
		return trimmed
	}
	return string(canonical)
}
