package model

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

// 路由层错误，供 Worker 映射稳定的失败码。
var (
	// ErrNoCandidates 表示没有任何候选通过硬过滤或全部处于熔断状态。
	ErrNoCandidates = errors.New("no model candidate available")
	// ErrAttemptLimit 表示 Run 的总 Attempt 预算已耗尽。
	ErrAttemptLimit = errors.New("model attempt limit exceeded")
	// ErrSwitchLimit 表示模型切换次数已达到策略上限。
	ErrSwitchLimit = errors.New("model switch limit exceeded")
)

// Candidate 是 Run 固化快照中的单个可路由模型及其连接信息。
// BaseURL 与 APIKey 仅在 Worker 内存中短暂存在，禁止写入事件、日志或数据库。
type Candidate struct {
	// Priority 策略中的显式优先级，数值越小越优先，调用方须先按升序排序。
	Priority int
	// Ref 模型元数据快照，用于能力、窗口与熔断隔离。
	Ref ModelRef
	// BaseURL 供应商 OpenAI-compatible 基础地址。
	BaseURL string
	// APIKey 解密后的供应商密钥，仅用于构造 HTTP 客户端。
	APIKey string
	// InputPricePerMillion 每百万输入 Token 价格。
	InputPricePerMillion float64
	// OutputPricePerMillion 每百万输出 Token 价格。
	OutputPricePerMillion float64
	// DataRegion 数据区域，用于合规审计展示。
	DataRegion string
}

// HealthStore 是跨副本共享的熔断与半开探测状态存储。
// 实现方通常使用 Redis；读取失败时调用方按静态候选顺序降级，但绝不放宽硬准入。
type HealthStore interface {
	// Allow 判断当前是否允许向该模型发起调用；半开状态下仅放行有限探测。
	Allow(ctx context.Context, providerID, modelID string) (bool, error)
	// RecordSuccess 记录一次成功，关闭熔断并清理失败计数。
	RecordSuccess(ctx context.Context, providerID, modelID string) error
	// RecordFailure 记录一次失败，达到阈值后打开熔断。
	RecordFailure(ctx context.Context, providerID, modelID string) error
}

// HealthProber 提供只读熔断探测，供上下文窗口预判等非派发路径使用，
// 避免提前占用半开探测令牌导致紧随其后的真实选路失败。
type HealthProber interface {
	CanAllow(ctx context.Context, providerID, modelID string) (bool, error)
}

// AttemptRecord 是一次模型调用的持久化事实，对应 model_calls 表。
type AttemptRecord struct {
	// AttemptNo Run 内单调递增的尝试序号，从 1 开始。
	AttemptNo int
	// ModelID 本次尝试使用的模型。
	ModelID string
	// ProviderID 供应商 ID，熔断按供应商与模型组合隔离。
	ProviderID string
	// RemoteModelName 供应商侧模型名，仅用于排障展示。
	RemoteModelName string
	// StartedAt 调用开始时间（UTC）。
	StartedAt time.Time
	// Duration 调用耗时，用于延迟监控。
	Duration time.Duration
	// Status 尝试状态：succeeded/failed/cancelled。
	Status string
	// FinishReason 模型结束原因。
	FinishReason string
	// ProviderRequestID 供应商请求 ID，用于对账与排障。
	ProviderRequestID string
	// InputTokens 输入 Token 数。
	InputTokens int
	// OutputTokens 输出 Token 数。
	OutputTokens int
	// EstimatedCost 估算费用，单位与价格配置一致。
	EstimatedCost float64
	// RequestHash 规范化请求的 SHA-256 指纹，用于检测重复请求。
	RequestHash []byte
	// MessageCount 本次请求的上下文消息数，用于脱敏请求清单。
	MessageCount int
	// ToolCount 本次请求暴露的工具数。
	ToolCount int
	// ToolNames 本次请求暴露的工具名列表，仅用于脱敏请求清单重建。
	ToolNames []string
	// ResponseText 成功响应的文本，供按策略脱敏后持久化。
	ResponseText string
	// ErrorClass 错误分类，成功时为空。
	ErrorClass string
	// ErrorMessage 脱敏后的错误摘要，禁止包含凭证或用户正文。
	ErrorMessage string
	// SwitchReason 切换到下一候选的受控原因，仅由路由层填写。
	SwitchReason string
}

// SwitchRecord 描述一次受控模型切换，供执行树与审计展示原模型和目标模型。
type SwitchRecord struct {
	// FromModelID 原模型 ID。
	FromModelID string
	// ToModelID 目标模型 ID。
	ToModelID string
	// FromRemoteName 原模型供应商侧名称。
	FromRemoteName string
	// ToRemoteName 目标模型供应商侧名称。
	ToRemoteName string
	// Reason 脱敏后的切换原因，如 retryable_failure、rate_limited、auth_failed、context_window。
	Reason string
}

// AttemptObserver 接收 Attempt 生命周期与切换事实；实现方负责数据库持久化与事件追加。
type AttemptObserver interface {
	// AttemptStarted 在调用前持久化请求清单与请求指纹；返回错误时不得发起模型调用。
	AttemptStarted(ctx context.Context, record AttemptRecord) error
	// AttemptFinished 在调用结束后持久化结果、Token、费用与错误分类。
	AttemptFinished(ctx context.Context, record AttemptRecord) error
	// ModelSwitched 在候选切换时记录原因并追加 model.switched 事件。
	ModelSwitched(ctx context.Context, record SwitchRecord) error
}

// AttemptBudget reserves budget before a provider request, including each retry.
// The returned cap must be positive. Settle receives nil if the attempt never
// started, or the final record when the provider has been called.
type AttemptBudget interface {
	ReserveAttempt(ctx context.Context, candidate Candidate, inputTokens int64, maxOutputTokens int) (cap int, settle func(*AttemptRecord) error, err error)
}

// RouterConfig 是单 Run 的路由上限与退避参数，来源为 YAML 配置。
type RouterConfig struct {
	// MinContextTokens 生成类模型的上下文硬准入下限，必须大于等于 1M。
	MinContextTokens int64
	// MaxAttemptsPerModel 同一模型的最大连续尝试次数。
	MaxAttemptsPerModel int
	// MaxAttemptsPerRun 单 Run 的总尝试上限，包含历史已落库尝试。
	MaxAttemptsPerRun int
	// MaxSwitchesPerRun 单 Run 的最大模型切换次数。
	MaxSwitchesPerRun int
	// InitialAttemptNo 本次执行开始前已落库的尝试序号，用于崩溃恢复后继续单调递增。
	InitialAttemptNo int
	// MaxOutputTokens 单次调用输出上限；为零时使用候选模型的上限。
	MaxOutputTokens int
	// RequestTimeout 单次模型调用的 HTTP 超时。
	RequestTimeout time.Duration
	// BackoffBase 可重试错误的基础退避时长。
	BackoffBase time.Duration
	// MaxBackoff 指数退避上限。
	MaxBackoff time.Duration
	// MaxRetryAfter 可接受的供应商 Retry-After 上限；超过则直接切换或失败。
	MaxRetryAfter time.Duration
	// Temperature 采样温度。
	Temperature float64
	// Limiter 供应商级并发舱壁，可为空表示不限制并发。
	Limiter ConcurrencyLimiter
	// AttemptBudget optionally coordinates provider calls across routers in a run.
	AttemptBudget AttemptBudget
}

// normalize 补齐零值默认，避免错误配置导致无界重试或零超时。
func (c RouterConfig) normalize() RouterConfig {
	if c.MinContextTokens < 1_000_000 {
		c.MinContextTokens = 1_000_000
	}
	if c.MaxAttemptsPerModel <= 0 {
		c.MaxAttemptsPerModel = 2
	}
	if c.MaxAttemptsPerRun < c.MaxAttemptsPerModel {
		c.MaxAttemptsPerRun = 6
	}
	if c.MaxSwitchesPerRun < 0 {
		c.MaxSwitchesPerRun = 2
	}
	if c.InitialAttemptNo < 0 {
		c.InitialAttemptNo = 0
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 120 * time.Second
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = 200 * time.Millisecond
	}
	if c.MaxBackoff < c.BackoffBase {
		c.MaxBackoff = 2 * time.Second
	}
	if c.MaxRetryAfter <= 0 {
		c.MaxRetryAfter = 30 * time.Second
	}
	return c
}

// RouterOption 用于注入测试友好的时间与退避实现。
type RouterOption func(*Router)

// WithSleep 覆写等待实现，测试可立即返回以验证重试与切换规则。
func WithSleep(sleep func(context.Context, time.Duration) error) RouterOption {
	return func(r *Router) {
		if sleep != nil {
			r.sleep = sleep
		}
	}
}

// WithJitter 覆写抖动实现，测试可注入确定性函数。
func WithJitter(jitter func(time.Duration) time.Duration) RouterOption {
	return func(r *Router) {
		if jitter != nil {
			r.jitter = jitter
		}
	}
}

// Router 在一次 ReAct 执行内保持模型粘性，并按确定性规则重试与切换。
// 同一个 Router 实例不跨 Run 复用，但可能在同一 Run 内被多个并发子代理（如并行 subagent_research）同时调用，
// 因此所有内部可变状态均受 mu 保护且不在持有锁时发起网络或存储调用。
type Router struct {
	mu                sync.Mutex
	candidates        []Candidate
	health            HealthStore
	config            RouterConfig
	observer          AttemptObserver
	clients           map[string]*Client
	current           int
	attempts          int
	candidateAttempts map[int]int
	total             int
	attemptSeq        *atomic.Int64
	switches          int
	excluded          map[int]string
	sleep             func(context.Context, time.Duration) error
	jitter            func(time.Duration) time.Duration
}

// NewRouter 构造路由模型；候选按显式优先级排序，至少需要一个候选。
func NewRouter(candidates []Candidate, health HealthStore, config RouterConfig, observer AttemptObserver, options ...RouterOption) (*Router, error) {
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: candidates are required", ErrNoCandidates)
	}
	for _, candidate := range candidates {
		if candidate.Ref.ProviderID == "" || candidate.Ref.ModelID == "" || candidate.BaseURL == "" || candidate.APIKey == "" {
			return nil, errors.New("router candidate requires provider, model, base URL and API key")
		}
	}
	normalized := config.normalize()
	seq := &atomic.Int64{}
	seq.Store(int64(normalized.InitialAttemptNo))
	router := &Router{
		candidates: candidates, health: health, config: normalized, observer: observer,
		clients: make(map[string]*Client, len(candidates)), current: -1,
		candidateAttempts: make(map[int]int), attemptSeq: seq, excluded: make(map[int]string),
		sleep:  func(ctx context.Context, duration time.Duration) error { return sleepWithContext(ctx, duration) },
		jitter: defaultJitter,
	}
	for _, option := range options {
		option(router)
	}
	return router, nil
}

// CloneForSubagent 克隆独立路由状态供子代理或辅助任务（如上下文压缩）使用：
// 共享候选集、健康追踪、客户端缓存、限流器、Run 级共享预算、AttemptObserver 与单调 attemptSeq，
// 确保子调用同样受每日预算校验、落库 model_calls/usage_counters 计费审计并上报指标；
// 同时隔离 MaxAttemptsPerRun、当前候选切换与排除列表，避免并发子代理挤占父 Run 尝试上限。
func (r *Router) CloneForSubagent(maxAttempts int) *Router {
	if r == nil {
		return nil
	}
	cfg := r.config
	cfg.InitialAttemptNo = 0
	if maxAttempts > 0 {
		cfg.MaxAttemptsPerRun = maxAttempts
	}
	candidatesCopy := append([]Candidate(nil), r.candidates...)
	r.mu.Lock()
	clientsCopy := make(map[string]*Client, len(r.clients))
	for k, v := range r.clients {
		clientsCopy[k] = v
	}
	r.mu.Unlock()
	return &Router{
		candidates:        candidatesCopy,
		health:            r.health,
		config:            cfg,
		observer:          r.observer,
		clients:           clientsCopy,
		current:           -1,
		candidateAttempts: make(map[int]int),
		attemptSeq:        r.attemptSeq,
		excluded:          make(map[int]string),
		sleep:             r.sleep,
		jitter:            r.jitter,
	}
}

// hasToolCandidateLocked 判断候选集中是否存在支持工具调用的模型（调用方需持有 r.mu）。
func (r *Router) hasToolCandidateLocked() bool {
	for _, c := range r.candidates {
		if c.Ref.Tools {
			return true
		}
	}
	return false
}

// MinContextWindow 返回候选集中声明的最小上下文窗口；全部未声明时返回 0。
func (r *Router) MinContextWindow() int64 {
	if r == nil {
		return 0
	}
	var minimum int64
	for _, candidate := range r.candidates {
		window := candidate.Ref.ContextWindowTokens
		if window <= 0 {
			continue
		}
		if minimum == 0 || window < minimum {
			minimum = window
		}
	}
	return minimum
}

// Complete 执行一次带重试与受控切换的非流式模型调用。
func (r *Router) Complete(ctx context.Context, messages []react.Message, tools []react.ToolSpec) (react.Completion, error) {
	return r.complete(ctx, messages, tools, nil)
}

// CompleteStream 以 SSE 流式执行并在增量到达时回调 onDelta。
// 一旦已经向调用方输出过增量，失败后不再重试或切换候选，避免重复文本与工具调用。
func (r *Router) CompleteStream(ctx context.Context, messages []react.Message, tools []react.ToolSpec, onDelta func(string)) (react.Completion, error) {
	if onDelta == nil {
		return r.complete(ctx, messages, tools, nil)
	}
	return r.complete(ctx, messages, tools, onDelta)
}

// complete 是流式与非流式调用的共享路由实现。
func (r *Router) complete(ctx context.Context, messages []react.Message, tools []react.ToolSpec, onDelta func(string)) (result react.Completion, returnErr error) {
	var totalUsage react.Usage
	totalCost := 0.0
	defer func() {
		// 每次 Complete 只向调用方返回一次累计用量，包含失败与重试 Attempt；
		// Eino 在调用返回后统一 recordUsage，无需也无法按 Attempt 重复累加。
		result.Usage = totalUsage
		result.EstimatedCost = totalCost
	}()
	chatMessages := toChatMessages(messages)
	definitions := toToolDefinitions(tools)
	inputTokens := EstimateRequestTokens(chatMessages, definitions)
	requiresTools := len(definitions) > 0
	requestHash := hashRequest(chatMessages, definitions)
	var lastErr error

	for {
		if err := ctx.Err(); err != nil {
			return react.Completion{}, err
		}
		// 检查总尝试上限并确定当前候选；锁内只做状态读取，不执行网络/存储调用。
		r.mu.Lock()
		if r.config.InitialAttemptNo+r.total >= r.config.MaxAttemptsPerRun {
			r.mu.Unlock()
			return react.Completion{}, newAttemptLimitError(lastErr)
		}
		currentIdx := r.current
		wasSticky := currentIdx >= 0
		r.mu.Unlock()

		if currentIdx < 0 {
			index := r.pick(ctx, inputTokens, requiresTools, -1)
			if index < 0 {
				return react.Completion{}, r.noCandidateError(lastErr)
			}
			r.mu.Lock()
			// 若候选集中存在支持工具的模型，无工具调用选到无工具模型时不覆写共享 r.current，避免干扰并发工具调用。
			if r.current < 0 && (requiresTools || r.candidates[index].Ref.Tools || !r.hasToolCandidateLocked()) {
				r.current, r.attempts = index, 0
				currentIdx = r.current
				wasSticky = true
			} else if r.current >= 0 {
				currentIdx = r.current
				wasSticky = true
			} else {
				currentIdx = index
				wasSticky = false
			}
			r.mu.Unlock()
		} else if requiresTools && !r.candidates[currentIdx].Ref.Tools {
			// 并发无工具调用选中的候选不支持工具时，按能力重选本地候选，不误报 ErrCapability 排除模型。
			index := r.pick(ctx, inputTokens, true, -1)
			if index < 0 {
				return react.Completion{}, r.noCandidateError(lastErr)
			}
			currentIdx = index
			wasSticky = false
		}
		candidate := r.candidates[currentIdx]
		baseBudget := r.outputBudget(candidate)
		if ctxCap := maxOutputTokensFromContext(ctx); ctxCap > 0 && ctxCap < baseBudget {
			baseBudget = ctxCap
		}
		outputBudget := r.budgetWithinWindowForCandidate(ctx, currentIdx, candidate, inputTokens, requiresTools, baseBudget)

		client, err := r.client(candidate)
		if err != nil {
			return react.Completion{}, err
		}
		// Acquire the provider slot before reserving the run budget.
		release := func() {}
		if r.config.Limiter != nil {
			acquired, acquireErr := r.config.Limiter.Acquire(ctx, "provider:"+candidate.Ref.ProviderID)
			if acquireErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return react.Completion{}, ctxErr
				}
				// Redis 故障时允许降级放行，避免并发控制在缓存故障时阻断全部请求。
			} else if acquired != nil {
				release = acquired
			}
		}
		settle := func(*AttemptRecord) error { return nil }
		if r.config.AttemptBudget != nil {
			outputBudget, settle, err = r.config.AttemptBudget.ReserveAttempt(ctx, candidate, inputTokens, outputBudget)
			if err != nil {
				release()
				return react.Completion{}, err
			}
		}
		// 在调用 observer.AttemptStarted 前原子分配唯一 AttemptNo，确保父 Run、并行子代理与压缩调用绝不撞号。
		r.mu.Lock()
		if r.config.InitialAttemptNo+r.total >= r.config.MaxAttemptsPerRun {
			r.mu.Unlock()
			_ = settle(nil)
			release()
			return react.Completion{}, newAttemptLimitError(lastErr)
		}
		r.total++
		var attemptNo int
		if r.attemptSeq != nil {
			attemptNo = int(r.attemptSeq.Add(1))
		} else {
			attemptNo = r.config.InitialAttemptNo + r.total
		}
		r.mu.Unlock()

		started := time.Now()
		record := AttemptRecord{
			AttemptNo: attemptNo,
			ModelID:   candidate.Ref.ModelID, ProviderID: candidate.Ref.ProviderID,
			RemoteModelName: candidate.Ref.RemoteModelName, StartedAt: started,
			Status: "running", RequestHash: requestHash, InputTokens: int(inputTokens),
			MessageCount: len(chatMessages), ToolCount: len(definitions), ToolNames: toolNames(definitions),
		}
		if r.config.AttemptBudget != nil {
			// Until the provider reports usage, keep the full reservation recoverable.
			record.OutputTokens = outputBudget
			record.EstimatedCost = estimateCost(candidate, record.InputTokens, outputBudget)
		}
		// 调用前先落库请求清单；持久化失败时禁止发起调用，避免出现无审计的模型请求。
		if err := r.started(ctx, record); err != nil {
			_ = settle(nil)
			release()
			return react.Completion{}, err
		}
		chatRequest := ChatRequest{
			Model: candidate.Ref, Messages: chatMessages, Tools: definitions,
			Temperature: r.config.Temperature, MaxOutputTokens: outputBudget,
		}
		streamed := false
		var response ChatResponse
		var callErr error
		if onDelta != nil {
			response, callErr = client.ChatStream(ctx, chatRequest, func(delta string) {
				if delta == "" {
					return
				}
				streamed = true
				onDelta(delta)
			})
		} else {
			response, callErr = client.Chat(ctx, chatRequest)
		}
		release()
		record.Duration = time.Since(started)

		if callErr == nil {
			record.Status = "succeeded"
			record.FinishReason = response.FinishReason
			record.ProviderRequestID = response.ProviderRequestID
			// 部分 OpenAI 兼容网关不返回 usage；缺失时保留请求侧估算并按响应文本估算输出，
			// 避免预算与计费全部归零，使单 Run Token/费用上限失效。
			if response.InputTokens > 0 {
				record.InputTokens = response.InputTokens
			}
			if response.OutputTokens > 0 {
				record.OutputTokens = response.OutputTokens
			} else {
				record.OutputTokens = int(EstimateTextTokens(response.Content))
				if response.ReasoningContent != "" {
					record.OutputTokens += int(EstimateTextTokens(response.ReasoningContent))
				}
			}
			record.ResponseText = response.Content
			record.EstimatedCost = estimateCost(candidate, record.InputTokens, record.OutputTokens)
			totalUsage.InputTokens += record.InputTokens
			totalUsage.OutputTokens += record.OutputTokens
			totalCost += record.EstimatedCost
			budgetErr := settle(&record)
			// attempts 只统计当前模型连续失败的尝试次数；成功即结束本轮失败序列，
			// 否则 ReAct 多轮调用会把历史成功次数累加，导致一次瞬时 429 被误判为重试超限。
			r.mu.Lock()
			r.candidateAttempts[currentIdx] = 0
			if r.current == currentIdx {
				r.attempts = 0
			}
			r.mu.Unlock()
			// 健康状态写入失败不应抹掉已成功的模型结果，仅影响后续熔断统计。
			r.recordSuccess(ctx, candidate)
			if err := r.finished(ctx, record); err != nil {
				return react.Completion{}, err
			}
			if budgetErr != nil {
				return react.Completion{}, budgetErr
			}
			return react.Completion{
				Content: response.Content, ReasoningContent: response.ReasoningContent,
				FinishReason:  response.FinishReason,
				Usage:         react.Usage{InputTokens: record.InputTokens, OutputTokens: record.OutputTokens},
				EstimatedCost: record.EstimatedCost,
				ToolCalls:     toReactToolCalls(response.ToolCalls),
			}, nil
		}

		r.mu.Lock()
		r.candidateAttempts[currentIdx]++
		failedAttempts := r.candidateAttempts[currentIdx]
		if r.current == currentIdx {
			r.attempts = failedAttempts
		}
		r.mu.Unlock()

		if response.InputTokens > 0 || response.OutputTokens > 0 {
			// An interrupted stream can still have billable input and partial output.
			if response.InputTokens > 0 {
				record.InputTokens = response.InputTokens
			}
			record.OutputTokens = response.OutputTokens
			record.ProviderRequestID = response.ProviderRequestID
		} else {
			// 调用失败且供应商未返回用量时清空预填的 outputBudget，避免失败尝试把整段预留输出算作已消费。
			record.OutputTokens = 0
		}
		record.EstimatedCost = estimateCost(candidate, record.InputTokens, record.OutputTokens)
		ctxErr := ctx.Err()
		// 429/503/401/能力或上下文前置拒绝，以及未产生任何输出前的取消，均属于未计费拒绝，
		// 结算时退还单 Run 预算预留并清零本轮记账，保证 totalUsage、model_calls 与 AttemptBudget 口径一致。
		unbilledCancel := ctxErr != nil && !streamed && response.InputTokens == 0 && response.OutputTokens == 0
		unbilledRejection := unbilledCancel || (!streamed && response.InputTokens == 0 && response.OutputTokens == 0 &&
			(errors.Is(callErr, ErrRateLimited) || errors.Is(callErr, ErrAuthentication) ||
				errors.Is(callErr, ErrRetryable) || errors.Is(callErr, ErrCapability) ||
				errors.Is(callErr, ErrContextExceeded)))
		if unbilledRejection {
			record.InputTokens = 0
			record.OutputTokens = 0
			record.EstimatedCost = 0
		}
		settleAttempt := func() {
			if unbilledRejection {
				_ = settle(nil)
				return
			}
			_ = settle(&record)
		}
		// 与 Attempt/settle 共用同一份最终明细；未计费拒绝与零输出取消均已清零。
		totalUsage.InputTokens += record.InputTokens
		totalUsage.OutputTokens += record.OutputTokens
		totalCost += record.EstimatedCost
		// 用户取消与 Deadline 是控制流错误，不进入重试/切换决策。
		if ctxErr != nil {
			record.Status = "cancelled"
			record.ErrorClass = classOf(ctxErr)
			record.ErrorMessage = sanitizedMessage(ctxErr)
			settleAttempt()
			_ = r.finished(context.WithoutCancel(ctx), record)
			return react.Completion{}, ctxErr
		}
		record.Status = "failed"
		record.ErrorClass = ClassifyError(callErr)
		record.ErrorMessage = sanitizedMessage(callErr)
		settleAttempt()
		// 仅健康类故障计入熔断；400、内容审核与上下文超限属于请求问题，不能污染模型健康状态。
		// 即使中途已吐出增量（无法重试/切换），流式断连与超时仍必须计入熔断，避免持续路由到故障供应商。
		if record.ErrorClass == "retryable_failure" || record.ErrorClass == "rate_limited" ||
			record.ErrorClass == "authentication_failed" || record.ErrorClass == "timeout" || record.ErrorClass == "unknown" {
			r.recordFailure(ctx, candidate)
		}
		// 已经向用户输出过增量后不能再重试或切换：重放会产生重复文本，
		// 工具调用增量也可能已被上游消费。此处直接失败，由 Run 终态明确告知用户。
		if streamed {
			if err := r.finished(ctx, record); err != nil {
				return react.Completion{}, err
			}
			return react.Completion{}, callErr
		}
		action, wait, reason := r.decideForCandidate(ctx, callErr, currentIdx, candidate, inputTokens, requiresTools, failedAttempts)
		// 切换原因随 Attempt 事实一并落库，执行树无需从后续事件反推。
		if action == routeSwitch {
			record.SwitchReason = reason
		}
		if err := r.finished(ctx, record); err != nil {
			return react.Completion{}, err
		}
		lastErr = callErr

		switch action {
		case routeFail:
			return react.Completion{}, callErr
		case routeRetry:
			if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
				return react.Completion{}, callErr
			}
			if err := r.sleep(ctx, wait); err != nil {
				return react.Completion{}, err
			}
		case routeSwitch:
			r.mu.Lock()
			if wasSticky && r.current >= 0 && r.current != currentIdx {
				// 并发调用期间其他协程已完成对同一粘性候选的切换，直接改用新候选继续执行，避免重复消耗 switches 配额。
				r.mu.Unlock()
				continue
			}
			if r.switches >= r.config.MaxSwitchesPerRun {
				r.mu.Unlock()
				return react.Completion{}, newSwitchLimitError(lastErr)
			}
			r.mu.Unlock()

			index := r.pick(ctx, inputTokens, requiresTools, currentIdx)
			if index < 0 {
				// 没有可切换候选时区分两种原因：总尝试预算耗尽，或候选已被硬过滤/熔断排除。
				r.mu.Lock()
				exhausted := r.config.InitialAttemptNo+r.total >= r.config.MaxAttemptsPerRun
				r.mu.Unlock()
				if exhausted {
					return react.Completion{}, newAttemptLimitError(lastErr)
				}
				return react.Completion{}, r.noCandidateError(lastErr)
			}
			r.mu.Lock()
			if wasSticky && r.current != currentIdx {
				r.mu.Unlock()
				continue
			}
			if r.switches >= r.config.MaxSwitchesPerRun {
				r.mu.Unlock()
				return react.Completion{}, newSwitchLimitError(lastErr)
			}
			r.excluded[currentIdx] = reason
			r.switches++
			r.candidateAttempts[index] = 0
			if wasSticky || (r.current < 0 && (requiresTools || r.candidates[index].Ref.Tools || !r.hasToolCandidateLocked())) {
				r.current, r.attempts = index, 0
			}
			r.mu.Unlock()
			if err := r.notifySwitch(ctx, candidate, r.candidates[index], reason); err != nil {
				return react.Completion{}, err
			}
		}
	}
}

// 路由动作枚举，决定失败后是终止、等待重试还是切换候选。
type routeAction int

const (
	// routeFail 终止执行并保留原始错误。
	routeFail routeAction = iota
	// routeRetry 在同一模型上等待后重试。
	routeRetry
	// routeSwitch 切换到下一个健康候选。
	routeSwitch
)

// decide 根据错误分类、尝试次数与上下文适配返回确定性路由动作。
func (r *Router) decide(ctx context.Context, err error, candidate Candidate, inputTokens int64, requiresTools bool) (routeAction, time.Duration, string) {
	r.mu.Lock()
	attempts := r.attempts
	current := r.current
	r.mu.Unlock()
	return r.decideForCandidate(ctx, err, current, candidate, inputTokens, requiresTools, attempts)
}

// decideForCandidate 使用调用方快照的候选序号与连续失败次数做确定性路由决策。
func (r *Router) decideForCandidate(ctx context.Context, err error, currentIdx int, candidate Candidate, inputTokens int64, requiresTools bool, attempts int) (routeAction, time.Duration, string) {
	var responseErr *ResponseError
	_ = errors.As(err, &responseErr)
	switch {
	case errors.Is(err, ErrContextExceeded):
		if r.hasSwitchableLargerCandidateFor(ctx, currentIdx, inputTokens, requiresTools) {
			return routeSwitch, 0, "context_window"
		}
		return routeFail, 0, ""
	case errors.Is(err, ErrRateLimited):
		wait := r.config.BackoffBase
		if responseErr != nil && responseErr.RetryAfter > 0 {
			wait = responseErr.RetryAfter
		}
		// Retry-After 超出可接受预算时不再等待，直接切换健康候选。
		if wait > r.config.MaxRetryAfter {
			return routeSwitch, 0, "rate_limited"
		}
		if attempts >= r.config.MaxAttemptsPerModel {
			return routeSwitch, 0, "rate_limited"
		}
		return routeRetry, wait, "rate_limited"
	case errors.Is(err, ErrRetryable):
		if attempts >= r.config.MaxAttemptsPerModel {
			return routeSwitch, 0, "retryable_failure"
		}
		return routeRetry, r.backoff(attempts), "retryable_failure"
	case errors.Is(err, ErrAuthentication):
		// 当前 Endpoint 凭证失效：熔断由失败计数完成，随后立即切换其他合规供应商。
		return routeSwitch, 0, "auth_failed"
	case errors.Is(err, ErrCapability):
		return routeSwitch, 0, "capability_mismatch"
	case errors.Is(err, ErrPermanent):
		// 400、内容审核拒绝等错误禁止通过切换模型绕过安全与格式校验。
		return routeFail, 0, ""
	default:
		return routeFail, 0, ""
	}
}

// isExcluded 检查候选是否已被临时排除。
func (r *Router) isExcluded(index int) bool {
	r.mu.Lock()
	_, excluded := r.excluded[index]
	r.mu.Unlock()
	return excluded
}

func (r *Router) markExcluded(index int, reason string) {
	r.mu.Lock()
	r.excluded[index] = reason
	r.mu.Unlock()
}

// pick 按优先级选择首个通过硬过滤且未熔断的候选；after 用于切换时跳过当前项。
func (r *Router) pick(ctx context.Context, inputTokens int64, requiresTools bool, after int) int {
	for index, candidate := range r.candidates {
		if index == after {
			continue
		}
		if r.isExcluded(index) {
			continue
		}
		if !r.fits(candidate, inputTokens, requiresTools) {
			continue
		}
		if r.health != nil {
			allowed, err := r.health.Allow(ctx, candidate.Ref.ProviderID, candidate.Ref.ModelID)
			// 健康缓存不可用时退化为静态候选顺序，但仍保留 1M+ 与能力硬过滤。
			if err == nil && !allowed {
				r.markExcluded(index, "circuit_open")
				continue
			}
		}
		return index
	}
	return -1
}

// fits 判断候选是否满足 1M+、能力与输入适配；excluded 仅表示临时熔断，不影响硬准入。
func (r *Router) fits(candidate Candidate, inputTokens int64, requiresTools bool) bool {
	if candidate.Ref.ContextWindowTokens < r.config.MinContextTokens {
		return false
	}
	if requiresTools && !candidate.Ref.Tools {
		return false
	}
	return inputTokens+int64(r.outputBudget(candidate)) <= candidate.Ref.ContextWindowTokens
}

// hasLargerCandidate 判断除当前候选外是否还有能容纳完整请求的候选，避免以切换绕过上下文限制。
func (r *Router) hasLargerCandidate(inputTokens int64, requiresTools bool) bool {
	r.mu.Lock()
	current := r.current
	r.mu.Unlock()
	return r.hasSwitchableLargerCandidateFor(context.Background(), current, inputTokens, requiresTools)
}

// hasSwitchableLargerCandidate 同时校验切换配额与健康熔断（优先使用无副作用只读探测，避免双重消耗半开探测令牌）。
func (r *Router) hasSwitchableLargerCandidate(ctx context.Context, inputTokens int64, requiresTools bool) bool {
	r.mu.Lock()
	current := r.current
	r.mu.Unlock()
	return r.hasSwitchableLargerCandidateFor(ctx, current, inputTokens, requiresTools)
}

func (r *Router) hasSwitchableLargerCandidateFor(ctx context.Context, excludeIdx int, inputTokens int64, requiresTools bool) bool {
	r.mu.Lock()
	switches := r.switches
	r.mu.Unlock()
	if switches >= r.config.MaxSwitchesPerRun {
		return false
	}
	prober, hasProber := r.health.(HealthProber)
	for index, candidate := range r.candidates {
		if index == excludeIdx {
			continue
		}
		if r.isExcluded(index) {
			continue
		}
		if !r.fits(candidate, inputTokens, requiresTools) {
			continue
		}
		if r.health != nil {
			var (
				allowed bool
				err     error
			)
			if hasProber {
				allowed, err = prober.CanAllow(ctx, candidate.Ref.ProviderID, candidate.Ref.ModelID)
			} else {
				allowed, err = r.health.Allow(ctx, candidate.Ref.ProviderID, candidate.Ref.ModelID)
			}
			if err == nil && !allowed {
				continue
			}
		}
		return true
	}
	return false
}

// outputBudget 计算本候选的单次输出预算，受模型上限与策略上限双重约束。
func (r *Router) outputBudget(candidate Candidate) int {
	budget := candidate.Ref.MaxOutputTokens
	if budget <= 0 {
		budget = 4096
	}
	if r.config.MaxOutputTokens > 0 && r.config.MaxOutputTokens < budget {
		budget = r.config.MaxOutputTokens
	}
	return budget
}

// budgetWithinWindow 在没有更大窗口候选可切换时，把输出预算收紧到剩余上下文。
// 续写会追加完整半截回答，输入随之增长；沿用完整预算会让续写请求必然超过窗口。
func (r *Router) budgetWithinWindow(candidate Candidate, inputTokens int64, requiresTools bool, budget int) int {
	return r.budgetWithinWindowWithContext(context.Background(), candidate, inputTokens, requiresTools, budget)
}

func (r *Router) budgetWithinWindowWithContext(ctx context.Context, candidate Candidate, inputTokens int64, requiresTools bool, budget int) int {
	r.mu.Lock()
	current := r.current
	r.mu.Unlock()
	return r.budgetWithinWindowForCandidate(ctx, current, candidate, inputTokens, requiresTools, budget)
}

func (r *Router) budgetWithinWindowForCandidate(ctx context.Context, currentIdx int, candidate Candidate, inputTokens int64, requiresTools bool, budget int) int {
	window := candidate.Ref.ContextWindowTokens
	if window <= 0 || inputTokens+int64(budget) <= window || r.hasSwitchableLargerCandidateFor(ctx, currentIdx, inputTokens, requiresTools) {
		return budget
	}
	if remaining := int(window - inputTokens); remaining > 0 {
		return remaining
	}
	return budget
}

// client 懒加载并缓存供应商客户端；同一 Run 内复用连接避免重复凭证解密。
func (r *Router) client(candidate Candidate) (*Client, error) {
	r.mu.Lock()
	if client, exists := r.clients[candidate.Ref.ModelID]; exists {
		r.mu.Unlock()
		return client, nil
	}
	r.mu.Unlock()
	client, err := NewClient(candidate.BaseURL, candidate.APIKey, r.config.RequestTimeout)
	if err != nil {
		return nil, fmt.Errorf("build model client for %s: %w", candidate.Ref.ModelID, err)
	}
	r.mu.Lock()
	if existing, exists := r.clients[candidate.Ref.ModelID]; exists {
		r.mu.Unlock()
		return existing, nil
	}
	r.clients[candidate.Ref.ModelID] = client
	r.mu.Unlock()
	return client, nil
}

// started 通知观察者 Attempt 开始，观察者为空时视为无需持久化。
func (r *Router) started(ctx context.Context, record AttemptRecord) error {
	if r.observer == nil {
		return nil
	}
	if err := r.observer.AttemptStarted(ctx, record); err != nil {
		return fmt.Errorf("persist model attempt %d: %w", record.AttemptNo, err)
	}
	return nil
}

// finished 通知观察者 Attempt 结束。
func (r *Router) finished(ctx context.Context, record AttemptRecord) error {
	if r.observer == nil {
		return nil
	}
	if err := r.observer.AttemptFinished(ctx, record); err != nil {
		return fmt.Errorf("persist model attempt %d result: %w", record.AttemptNo, err)
	}
	return nil
}

// notifySwitch 记录切换事实并追加 model.switched 事件。
func (r *Router) notifySwitch(ctx context.Context, from, to Candidate, reason string) error {
	if r.observer == nil {
		return nil
	}
	record := SwitchRecord{
		FromModelID: from.Ref.ModelID, ToModelID: to.Ref.ModelID,
		FromRemoteName: from.Ref.RemoteModelName, ToRemoteName: to.Ref.RemoteModelName, Reason: reason,
	}
	if err := r.observer.ModelSwitched(ctx, record); err != nil {
		return fmt.Errorf("persist model switch: %w", err)
	}
	return nil
}

// recordSuccess 关闭熔断状态；存储故障只影响统计，不影响调用结果。
func (r *Router) recordSuccess(ctx context.Context, candidate Candidate) {
	if r.health != nil {
		_ = r.health.RecordSuccess(ctx, candidate.Ref.ProviderID, candidate.Ref.ModelID)
	}
}

// recordFailure 累加失败计数，达到阈值后由 HealthStore 打开熔断。
func (r *Router) recordFailure(ctx context.Context, candidate Candidate) {
	if r.health != nil {
		_ = r.health.RecordFailure(ctx, candidate.Ref.ProviderID, candidate.Ref.ModelID)
	}
}

// noCandidateError 构造带诊断原因的无候选错误，保留最后一次模型失败供排障。
func (r *Router) noCandidateError(lastErr error) error {
	if lastErr != nil {
		return fmt.Errorf("%w: candidates exhausted after %v", ErrNoCandidates, lastErr)
	}
	return fmt.Errorf("%w: no candidate satisfies 1M+, capability, context or circuit rules", ErrNoCandidates)
}

// attemptLimitError 是总尝试预算耗尽的结构化错误，保留底层分类供失败码映射。
type attemptLimitError struct {
	// last 最后一次模型调用错误，可能为空。
	last error
}

// Error 返回预算耗尽与底层原因。
func (e *attemptLimitError) Error() string {
	if e.last == nil {
		return ErrAttemptLimit.Error()
	}
	return fmt.Sprintf("%s: %v", ErrAttemptLimit, e.last)
}

// Unwrap 暴露最后一次模型错误。
func (e *attemptLimitError) Unwrap() error { return e.last }

// Is 允许调用方使用 errors.Is 判断预算耗尽。
func (e *attemptLimitError) Is(target error) bool { return target == ErrAttemptLimit }

// newAttemptLimitError 构造尝试预算耗尽错误。
func newAttemptLimitError(last error) error { return &attemptLimitError{last: last} }

// switchLimitError 是切换预算耗尽的结构化错误。
type switchLimitError struct {
	// last 最后一次模型调用错误。
	last error
}

// Error 返回切换上限与底层原因。
func (e *switchLimitError) Error() string {
	if e.last == nil {
		return ErrSwitchLimit.Error()
	}
	return fmt.Sprintf("%s: %v", ErrSwitchLimit, e.last)
}

// Unwrap 暴露最后一次模型错误。
func (e *switchLimitError) Unwrap() error { return e.last }

// Is 允许调用方使用 errors.Is 判断切换上限。
func (e *switchLimitError) Is(target error) bool { return target == ErrSwitchLimit }

// newSwitchLimitError 构造切换预算耗尽错误。
func newSwitchLimitError(last error) error { return &switchLimitError{last: last} }

// ClassifyError 返回稳定的错误分类字符串，供 model_calls 与失败码使用。
func ClassifyError(err error) string {
	var netErr net.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	// http.Client.Timeout 触发的是 net.Error 超时，而不是 context.DeadlineExceeded；
	// 单独识别可让慢供应商在指标与执行树中显示为 timeout。
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, ErrContextExceeded):
		return "context_exceeded"
	case errors.Is(err, ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, ErrAuthentication):
		return "authentication_failed"
	case errors.Is(err, ErrCapability):
		return "capability_mismatch"
	case errors.Is(err, ErrRetryable):
		return "retryable_failure"
	case errors.Is(err, ErrPermanent):
		return "request_rejected"
	case errors.Is(err, react.ErrContentFiltered):
		return "content_filtered"
	case errors.Is(err, ErrNoCandidates), errors.Is(err, ErrAttemptLimit), errors.Is(err, ErrSwitchLimit):
		return "routing_exhausted"
	default:
		return "unknown"
	}
}

// classOf 返回控制流错误的分类，用于取消场景的 Attempt 记录。
func classOf(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "cancelled"
}

// sanitizedMessage 截断错误文本并移除可能的换行注入，避免事件载荷污染。
func sanitizedMessage(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) > 512 {
		message = strings.ToValidUTF8(message[:512], "")
	}
	return message
}

// estimateCost 按模型价格估算单次调用费用。
func estimateCost(candidate Candidate, inputTokens, outputTokens int) float64 {
	return float64(inputTokens)*candidate.InputPricePerMillion/1_000_000 +
		float64(outputTokens)*candidate.OutputPricePerMillion/1_000_000
}

// hashRequest 计算规范化请求的 SHA-256 指纹，用于重复请求检测与审计对账。
func hashRequest(messages []ChatMessage, tools []ToolDefinition) []byte {
	payload := struct {
		Messages []ChatMessage    `json:"messages"`
		Tools    []ToolDefinition `json:"tools"`
	}{Messages: messages, Tools: tools}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	digest := sha256.Sum256(encoded)
	return digest[:]
}

// toChatMessages 把执行器消息转换为协议消息，工具调用与工具名原样回放。
func toChatMessages(messages []react.Message) []ChatMessage {
	converted := make([]ChatMessage, 0, len(messages))
	for _, message := range messages {
		item := ChatMessage{Role: string(message.Role), Name: message.Name, Content: message.Content, ToolCallID: message.ToolCallID}
		for _, call := range message.ToolCalls {
			item.ToolCalls = append(item.ToolCalls, ChatToolCall{
				ID: call.ID, Type: "function", Function: ChatFunction{Name: call.Name, Arguments: string(call.Arguments)},
			})
		}
		converted = append(converted, item)
	}
	return converted
}

// toToolDefinitions 把执行器工具定义转换为协议定义，空 Schema 使用合法对象占位。
func toToolDefinitions(tools []react.ToolSpec) []ToolDefinition {
	converted := make([]ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		parameters := tool.Parameters
		if len(parameters) == 0 {
			parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		converted = append(converted, ToolDefinition{Name: tool.Name, Description: tool.Description, Parameters: parameters})
	}
	return converted
}

// toolNames 提取请求暴露的工具名，用于脱敏请求清单重建，不包含参数与描述。
func toolNames(definitions []ToolDefinition) []string {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		names = append(names, definition.Name)
	}
	return names
}

// toReactToolCalls 把协议工具调用转换为执行器表示，空参数归一为 JSON 对象。
func toReactToolCalls(calls []ToolCall) []react.ToolCall {
	converted := make([]react.ToolCall, 0, len(calls))
	for _, call := range calls {
		arguments := json.RawMessage(call.Arguments)
		if len(arguments) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		converted = append(converted, react.ToolCall{ID: call.ID, Name: call.Name, Arguments: arguments})
	}
	return converted
}

// backoff 计算指数退避并叠加抖动，避免多副本同时重试造成风暴。
func (r *Router) backoff(attempt int) time.Duration {
	duration := r.config.BackoffBase
	for i := 1; i < attempt; i++ {
		duration *= 2
		if duration >= r.config.MaxBackoff {
			duration = r.config.MaxBackoff
			break
		}
	}
	if r.jitter == nil {
		return duration
	}
	return r.jitter(duration)
}

// defaultJitter 在基准时长上下浮动 20%，降低同步重试概率。
func defaultJitter(duration time.Duration) time.Duration {
	if duration <= 0 {
		return 0
	}
	delta := float64(duration) * 0.2
	return duration + time.Duration((rand.Float64()*2-1)*delta) // #nosec G404 -- 仅用于重试退避抖动，不用于安全随机
}

// sleepWithContext 在可取消等待中执行退避，取消时立即返回。
func sleepWithContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
