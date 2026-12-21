// Package model 提供 OpenAI-compatible 模型适配器与路由所需的类型定义。
package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// 模型调用错误分类，供上层决定重试或故障切换。
var (
	// ErrContextExceeded 请求超出模型上下文窗口，禁止重试。
	ErrContextExceeded = errors.New("model context window exceeded")
	// ErrCapability 模型缺少所需能力（流式、工具或结构化输出）。
	ErrCapability = errors.New("model capability mismatch")
	// ErrRateLimited 供应商限流或配额耗尽，可按 Retry-After 等待。
	ErrRateLimited = errors.New("model rate limited")
	// ErrRetryable 连接错误、超时或可重试 5xx。
	ErrRetryable = errors.New("model call retryable")
	// ErrAuthentication 供应商返回 401/403，当前 Endpoint 凭证失效。
	ErrAuthentication = errors.New("model authentication failed")
	// ErrPermanent 400、内容审核拒绝等不可重试错误。
	ErrPermanent = errors.New("model call failed permanently")
)

// ResponseError 是供应商响应中的结构化错误，保留状态码与 Retry-After 供路由层决策。
// 通过 Unwrap 暴露底层分类，调用方仍可使用 errors.Is 判断错误类别。
type ResponseError struct {
	// StatusCode 供应商 HTTP 状态码。
	StatusCode int
	// RetryAfter 供应商建议的等待时长，仅 429 等场景携带。
	RetryAfter time.Duration
	// Class 错误分类，供路由层决定是否重试或切换模型。
	Class error
	// Message 已脱敏的响应摘要，禁止包含凭证或用户正文。
	Message string
}

// Error 返回稳定且可读的错误文本；429 时附带 Retry-After 秒数便于排障。
func (e *ResponseError) Error() string {
	suffix := ""
	if e.RetryAfter > 0 {
		suffix = fmt.Sprintf(" (retry after %d seconds)", int(e.RetryAfter.Seconds()))
	}
	if e.Message == "" {
		return fmt.Sprintf("provider status %d%s", e.StatusCode, suffix)
	}
	return fmt.Sprintf("%s: provider status %d: %s%s", e.Class.Error(), e.StatusCode, e.Message, suffix)
}

// Unwrap 暴露底层分类，使 errors.Is 能识别重试与切换规则。
func (e *ResponseError) Unwrap() error { return e.Class }

// ModelRef 是调用所需的模型元数据快照，Run 创建时固化，运行中不受目录变更影响。
type ModelRef struct {
	// ProviderID 供应商 ID，用于熔断与配额隔离。
	ProviderID string
	// ModelID 模型 ID。
	ModelID string
	// RemoteModelName 供应商侧模型名。
	RemoteModelName string
	// ContextWindowTokens 上下文窗口；零表示策略未声明，此时不做事前硬性拒绝。
	ContextWindowTokens int64
	// MaxOutputTokens 最大输出 Token 数。
	MaxOutputTokens int
	// Stream 是否要求流式能力。
	Stream bool
	// Tools 是否要求工具调用能力。
	Tools bool
	// StructuredOutput 是否要求结构化输出能力。
	StructuredOutput bool
	// DisableThinking 是否在请求体关闭供应商思考模式，用于不支持回传推理内容的工具循环。
	DisableThinking bool
}

// ChatToolCall 是协议层的工具调用表示。
type ChatToolCall struct {
	// ID 调用 ID。
	ID string `json:"id,omitempty"`
	// Type 调用类型，固定 function。
	Type string `json:"type,omitempty"`
	// Function 函数名与参数。
	Function ChatFunction `json:"function"`
}

// ChatFunction 是工具调用的函数名与 JSON 参数。
type ChatFunction struct {
	// Name 函数名。
	Name string `json:"name"`
	// Arguments JSON 参数字符串。
	Arguments string `json:"arguments"`
}

// ChatMessage 是发往模型的单条消息，仅包含协议字段。
type ChatMessage struct {
	// Role 角色：system/user/assistant/tool。
	Role string `json:"role"`
	// Name 可选消息名称（如 tool 角色的工具名）。
	Name string `json:"name,omitempty"`
	// Content 文本内容。
	Content string `json:"content,omitempty"`
	// ToolCallID 工具消息对应的调用 ID。
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ToolCalls 助手消息携带的工具调用。
	ToolCalls []ChatToolCall `json:"tool_calls,omitempty"`
}

// MarshalJSON 确保 role=tool 始终携带显式 content 字段（即使为空字符串），兼容严格 OpenAI/DeepSeek/Anthropic 网关。
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	if m.Role == "tool" {
		type toolMessage struct {
			Role       string `json:"role"`
			Name       string `json:"name,omitempty"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id,omitempty"`
		}
		return json.Marshal(toolMessage{
			Role:       m.Role,
			Name:       m.Name,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
		})
	}
	type alias ChatMessage
	return json.Marshal(alias(m))
}

// ToolDefinition 是暴露给模型的 JSON Schema 工具定义。
type ToolDefinition struct {
	// Name 工具名。
	Name string
	// Description 工具用途说明。
	Description string
	// Parameters JSON Schema。
	Parameters json.RawMessage
}

// ChatRequest 是一次模型调用的入参。
type ChatRequest struct {
	// Model 模型元数据快照。
	Model ModelRef
	// Messages 规范上下文消息。
	Messages []ChatMessage
	// Tools 暴露给模型的工具定义。
	Tools []ToolDefinition
	// Temperature 采样温度。
	Temperature float64
	// MaxOutputTokens 本请求的输出上限，受模型上限约束。
	MaxOutputTokens int
}

// ToolCall 是模型返回的工具调用。
type ToolCall struct {
	// ID 工具调用 ID。
	ID string `json:"id"`
	// Name 工具名。
	Name string `json:"name"`
	// Arguments JSON 参数原文，由执行层严格校验。
	Arguments string `json:"arguments"`
}

// ChatResponse 是模型调用结果。
// ReasoningContent 仅用于判定“只推理无回答”的异常响应，不进入上下文也不持久化。
type ChatResponse struct {
	// Content 最终文本。
	Content string
	// ReasoningContent 供应商返回的推理内容，仅在内存中用于空回答判定。
	ReasoningContent string
	// ToolCalls 工具调用列表。
	ToolCalls []ToolCall
	// FinishReason 结束原因。
	FinishReason string
	// InputTokens 输入 Token 数。
	InputTokens int
	// OutputTokens 输出 Token 数。
	OutputTokens int
	// ProviderRequestID 供应商请求 ID，用于排障与对账。
	ProviderRequestID string
}

// Client 调用 OpenAI-compatible Chat Completions 接口。
type Client struct {
	baseURL    string
	apiKey     string
	timeout    time.Duration
	http       *http.Client
	streamHTTP *http.Client
}

var modelAWSIPv6IMDS = func() *net.IPNet {
	_, network, _ := net.ParseCIDR("fd00:ec2::/32")
	return network
}()

// blockedModelAddress 拦截云元数据、链路本地、组播与未指定地址，防止 LLM Provider 配置触发云元数据 SSRF。
func blockedModelAddress(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
		return true
	}
	if ip.Equal(net.ParseIP("100.100.100.200")) {
		return true
	}
	return modelAWSIPv6IMDS != nil && modelAWSIPv6IMDS.Contains(ip)
}

func isBlockedModelHostname(host string) bool {
	trimmed := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if trimmed == "" || trimmed == "metadata.google.internal" || trimmed == "metadata" {
		return true
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		return blockedModelAddress(ip)
	}
	return false
}

// safeModelDialContext 在拨号阶段解析目标 IP 并拦截云元数据与链路本地地址，保留本地/内网自建模型服务兼容。
func safeModelDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if isBlockedModelHostname(host) {
		return nil, fmt.Errorf("%w: disallowed model host %s", ErrPermanent, host)
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, resolved := range addresses {
		if blockedModelAddress(resolved.IP) {
			return nil, fmt.Errorf("%w: model endpoint resolves to disallowed address %s", ErrPermanent, resolved.IP)
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: model endpoint resolved no addresses", ErrRetryable)
	}
	return nil, lastErr
}

// safeModelProxy 在读取环境代理前拦截元数据目标，防止经由企业代理绕过 DialContext 的 SSRF 校验。
func safeModelProxy(req *http.Request) (*url.URL, error) {
	if req != nil && req.URL != nil {
		host := req.URL.Hostname()
		if isBlockedModelHostname(host) {
			return nil, fmt.Errorf("%w: disallowed model host %s", ErrPermanent, host)
		}
		proxyURL, err := http.ProxyFromEnvironment(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}
		// 经由代理连接时 DialContext 只连接代理地址，因此需在代理前解析目标域名拦截元数据/链路本地地址。
		if host != "" && net.ParseIP(host) == nil {
			resolveCtx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
			addrs, lookupErr := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
			cancel()
			if lookupErr == nil {
				for _, resolved := range addrs {
					if blockedModelAddress(resolved.IP) {
						return nil, fmt.Errorf("%w: model endpoint resolves to disallowed address %s", ErrPermanent, resolved.IP)
					}
				}
			}
		}
		return proxyURL, nil
	}
	return http.ProxyFromEnvironment(req)
}

// defaultModelTransport 在多个短生命周期 Client 间复用连接池，并附加元数据 SSRF 拨号与代理校验。
var defaultModelTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = safeModelProxy
	transport.DialContext = safeModelDialContext
	if transport.MaxIdleConnsPerHost < 32 {
		transport.MaxIdleConnsPerHost = 32
	}
	return transport
}()

// NewClient 构造适配器；HTTP 客户端禁用重定向且设置总超时，避免凭证被转发到其他主机。
func NewClient(baseURL, apiKey string, timeout time.Duration) (*Client, error) {
	if strings.TrimSpace(baseURL) == "" || apiKey == "" {
		return nil, errors.New("model base URL and API key are required")
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		timeout: timeout,
		http: &http.Client{
			Timeout:       timeout,
			Transport:     defaultModelTransport,
			CheckRedirect: noRedirect,
		},
		// 流式请求不设整体 Client.Timeout，改用响应头超时 + 逐帧空闲超时，
		// 避免长思考/长输出模型在持续吐 token 时被总时长硬截断。
		streamHTTP: &http.Client{
			Transport:     defaultModelTransport,
			CheckRedirect: noRedirect,
		},
	}, nil
}

// RemoteModel 是供应商 /models 接口返回的可用模型条目。
type RemoteModel struct {
	// ID 供应商侧模型名，登记模型时必须完全一致。
	ID string `json:"id"`
	// OwnedBy 供应商返回的归属方，仅用于展示。
	OwnedBy string `json:"owned_by"`
}

// Models 查询 OpenAI-compatible /models 接口，只读取模型标识与归属方。
func (c *Client) Models(ctx context.Context) ([]RemoteModel, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/models", nil)
	if err != nil {
		return nil, fmt.Errorf("create models request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	request.Header.Set("Accept", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, ErrPermanent) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: list provider models: %v", ErrRetryable, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: read provider models: %v", ErrRetryable, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		class := ErrPermanent
		switch {
		case response.StatusCode == http.StatusTooManyRequests:
			class = ErrRateLimited
		case response.StatusCode >= 500:
			class = ErrRetryable
		case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
			class = ErrAuthentication
		}
		return nil, &ResponseError{
			StatusCode: response.StatusCode,
			RetryAfter: RetryAfter(response.Header.Get("Retry-After"), 0),
			Class:      class,
			Message:    "provider model list failed",
		}
	}
	var payload struct {
		Data []RemoteModel `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("%w: decode provider models response", ErrPermanent)
	}
	models := make([]RemoteModel, 0, len(payload.Data))
	for _, item := range payload.Data {
		if strings.TrimSpace(item.ID) == "" {
			continue
		}
		models = append(models, RemoteModel{ID: strings.TrimSpace(item.ID), OwnedBy: strings.TrimSpace(item.OwnedBy)})
	}
	return models, nil
}

// EstimateTextTokens 以保守口径估算文本 Token：ASCII 字符约 4 字符/Token，
// 非 ASCII（如中文）按 1 字符/Token 计算，避免按字节估算时低估中文输入。
func EstimateTextTokens(text string) int64 {
	var estimate textTokenEstimate
	estimate.add(text)
	return estimate.tokens()
}

// textTokenEstimate 累积字符计数，避免逐帧取整或保留隐藏推理原文。
type textTokenEstimate struct {
	ascii, nonASCII int64
}

func (e *textTokenEstimate) add(text string) {
	for _, r := range text {
		if r < 128 {
			e.ascii++
		} else {
			e.nonASCII++
		}
	}
}

func (e textTokenEstimate) tokens() int64 {
	return (e.ascii+3)/4 + e.nonASCII
}

// EstimateTokens 估算消息 Token（不含工具定义）；usage 缺失时的回退口径。
func EstimateTokens(messages []ChatMessage) int64 {
	return EstimateRequestTokens(messages, nil)
}

// EstimateRequestTokens 估算完整请求的输入 Token，包含消息、工具调用参数与工具定义，
// 用于调用前的上下文窗口校验与候选模型筛选。
func EstimateRequestTokens(messages []ChatMessage, tools []ToolDefinition) int64 {
	total := int64(len(messages) * 4)
	for _, message := range messages {
		total += EstimateTextTokens(message.Content) + EstimateTextTokens(message.ToolCallID) + EstimateTextTokens(message.Role)
		for _, call := range message.ToolCalls {
			total += EstimateTextTokens(call.Function.Name) + EstimateTextTokens(call.Function.Arguments)
		}
	}
	for _, tool := range tools {
		parameters := string(tool.Parameters)
		total += 4 + EstimateTextTokens(tool.Name) + EstimateTextTokens(tool.Description) + EstimateTextTokens(parameters)
	}
	return total
}

// EstimateToolTokens 估算工具定义占用的输入 Token，用于从 Prompt 预算中扣除。
func EstimateToolTokens(tools []react.ToolSpec) int64 {
	return EstimateRequestTokens(nil, toToolDefinitions(tools))
}

// Chat 执行一次非流式调用；调用前校验上下文与能力，错误按可重试性分类且不泄露凭证。
func (c *Client) Chat(ctx context.Context, request ChatRequest) (ChatResponse, error) {
	return c.doChat(ctx, request, nil)
}

// ChatStream 执行一次 SSE 流式调用，并在每个文本增量到达时回调 onDelta。
// 回调为空时退化为非流式调用。
func (c *Client) ChatStream(ctx context.Context, request ChatRequest, onDelta func(string)) (ChatResponse, error) {
	if onDelta == nil {
		return c.doChat(ctx, request, nil)
	}
	return c.doChat(ctx, request, onDelta)
}

type disableThinkingContextKey struct{}

// WithDisableThinking 返回在本次模型请求中强制关闭思考模式的上下文。
// 用于 ReAct 或文本补全遇到仅返回思考过程（ErrReasoningOnly）时的自动恢复重试。
func WithDisableThinking(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disableThinkingContextKey{}, true)
}

type maxOutputTokensContextKey struct{}

// WithMaxOutputTokens 为单次模型请求设置更小的输出 Token 上限（例如上下文压缩调用）。
// 仅在大于 0 且小于路由默认预算时生效，绝不放宽模型或策略上限。
func WithMaxOutputTokens(ctx context.Context, maxTokens int) context.Context {
	if maxTokens <= 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, maxOutputTokensContextKey{}, maxTokens)
}

func maxOutputTokensFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(maxOutputTokensContextKey{}).(int)
	return v
}

func withoutForcedDisableThinking(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disableThinkingContextKey{}, false)
}

func disableThinkingForced(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	forced, _ := ctx.Value(disableThinkingContextKey{}).(bool)
	return forced
}

// doChat 是流式与非流式调用的共享实现；onDelta 非空时启用 SSE。
func (c *Client) doChat(ctx context.Context, request ChatRequest, onDelta func(string)) (ChatResponse, error) {
	if len(request.Tools) > 0 && !request.Model.Tools {
		// 工具调用能力是硬准入条件，缺少能力时必须在路由阶段切换到其他候选。
		return ChatResponse{}, fmt.Errorf("%w: model does not support tool calls", ErrCapability)
	}
	inputTokens := EstimateRequestTokens(request.Messages, request.Tools)
	outputBudget := request.MaxOutputTokens
	if outputBudget <= 0 {
		outputBudget = request.Model.MaxOutputTokens
	}
	if request.Model.MaxOutputTokens > 0 && outputBudget > request.Model.MaxOutputTokens {
		outputBudget = request.Model.MaxOutputTokens
	}
	// 上下文窗口为零表示策略未声明窗口，此时不做硬性拒绝；非零时仍按保守估算校验。
	if window := request.Model.ContextWindowTokens; window > 0 && inputTokens+int64(outputBudget) > window {
		return ChatResponse{}, fmt.Errorf("%w: estimated %d input + %d output exceeds %d", ErrContextExceeded, inputTokens, outputBudget, window)
	}

	body := map[string]any{
		"model":       request.Model.RemoteModelName,
		"messages":    request.Messages,
		"max_tokens":  outputBudget,
		"temperature": request.Temperature,
	}
	// 思考模型携带 tools 时必须回传历史 reasoning_content；本系统不持久化推理内容，
	// 因此对声明了该能力的模型或恢复重试上下文显式关闭思考模式，避免工具循环被拒绝或输出配额被思考链耗尽。
	forcedDisableThinking := !request.Model.DisableThinking && disableThinkingForced(ctx)
	if request.Model.DisableThinking || forcedDisableThinking {
		body["thinking"] = map[string]any{"type": "disabled"}
	}
	if len(request.Tools) > 0 {
		tools := make([]map[string]any, 0, len(request.Tools))
		for _, tool := range request.Tools {
			parameters := tool.Parameters
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{
				"type":     "function",
				"function": map[string]any{"name": tool.Name, "description": tool.Description, "parameters": parameters},
			})
		}
		body["tools"] = tools
		body["tool_choice"] = "auto"
	}
	if onDelta != nil {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("%w: encode request: %v", ErrPermanent, err)
	}
	reqCtx := ctx
	var reqCancel context.CancelFunc
	var headerTimedOut atomic.Bool
	var headerTimer *time.Timer
	httpClient := c.http
	if onDelta != nil && c.streamHTTP != nil {
		reqCtx, reqCancel = context.WithCancel(ctx)
		defer reqCancel()
		httpClient = c.streamHTTP
		if c.timeout > 0 {
			headerTimer = time.AfterFunc(c.timeout, func() {
				headerTimedOut.Store(true)
				reqCancel()
			})
		}
	}
	httpRequest, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(encoded))
	if err != nil {
		if headerTimer != nil {
			headerTimer.Stop()
		}
		return ChatResponse{}, fmt.Errorf("%w: build request: %v", ErrPermanent, err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
	if onDelta != nil {
		httpRequest.Header.Set("Accept", "text/event-stream")
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(httpRequest.Header))

	response, err := httpClient.Do(httpRequest)
	if err != nil {
		if headerTimer != nil {
			headerTimer.Stop()
		}
		// 用户取消与 Run Deadline 属于控制流错误，必须原样上抛，不能误判为可重试故障。
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ChatResponse{}, ctxErr
		}
		if headerTimedOut.Load() {
			return ChatResponse{}, fmt.Errorf("%w: stream response header timeout", ErrRetryable)
		}
		if errors.Is(err, ErrPermanent) {
			return ChatResponse{}, err
		}
		return ChatResponse{}, fmt.Errorf("%w: transport error: %w", ErrRetryable, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		// 保持 headerTimer 覆盖 4xx/5xx 错误体读取，防止流式客户端读慢错误体无限阻塞。
		statusErr := c.statusError(response)
		if headerTimer != nil {
			headerTimer.Stop()
		}
		// 仅在由上下文动态注入 thinking=disabled 且上游返回非超窗 400/422 时兼容回退：
		// 部分网关不识别 thinking 字段，去掉该字段重发一次仍可保留提示词级恢复重试。
		if forcedDisableThinking &&
			(response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnprocessableEntity) &&
			!errors.Is(statusErr, ErrContextExceeded) {
			_ = response.Body.Close()
			return c.doChat(withoutForcedDisableThinking(ctx), request, onDelta)
		}
		return ChatResponse{}, statusErr
	}
	if onDelta != nil {
		// 供应商可能忽略 stream 参数并直接返回 JSON；此时回退为非流式解析，
		// 仍把完整文本作为一次增量回调，避免静默丢失回答。
		if strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
			// SSE 读取阶段改由 decodeStream 内的逐帧空闲计时器接管。
			if headerTimer != nil {
				headerTimer.Stop()
			}
			return c.decodeStream(ctx, response, onDelta, inputTokens)
		}
		// 非 SSE 回退响应体继续受 headerTimer 保护，避免慢/挂起响应体永久阻塞。
		result, err := c.decodeResponse(response, request)
		if headerTimer != nil {
			headerTimer.Stop()
		}
		if err != nil && headerTimedOut.Load() && ctx.Err() == nil {
			return ChatResponse{}, fmt.Errorf("%w: non-stream fallback body timeout", ErrRetryable)
		}
		if err == nil && result.Content != "" {
			onDelta(result.Content)
		}
		return result, err
	}
	if headerTimer != nil {
		headerTimer.Stop()
	}
	return c.decodeResponse(response, request)
}

// statusError 把供应商非 2xx 响应转换为可路由的结构化错误。
// 真实 OpenAI 兼容网关常以 HTTP 400 返回 context_length_exceeded 等业务错误码，
// 因此在 4xx 路径同样解析 JSON 错误体，保证路由切换、摘要缩块与失败码分类一致生效。
func (c *Client) statusError(response *http.Response) error {
	if response.StatusCode == http.StatusTooManyRequests {
		// 保留 Retry-After 供路由层判断等待是否在可接受预算内。
		return &ResponseError{
			StatusCode: response.StatusCode,
			RetryAfter: RetryAfter(response.Header.Get("Retry-After"), 0),
			Class:      ErrRateLimited,
			Message:    "rate limited",
		}
	}
	if response.StatusCode >= 500 || response.StatusCode == http.StatusRequestTimeout {
		return &ResponseError{StatusCode: response.StatusCode, Class: ErrRetryable, Message: "provider server error"}
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
	message := c.redactRawError(raw, readErr)
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		// 鉴权失败表示当前 Endpoint 凭证不可用，路由层应熔断该 Endpoint 并切换其他合规供应商。
		return &ResponseError{
			StatusCode: response.StatusCode, Class: ErrAuthentication, Message: message,
		}
	}
	class := classifyStatusErrorBody(response.StatusCode, raw)
	result := &ResponseError{
		StatusCode: response.StatusCode, Class: class, Message: message,
	}
	if class == ErrRateLimited {
		result.RetryAfter = RetryAfter(response.Header.Get("Retry-After"), 0)
	}
	return result
}

// flexibleErrorCode 兼容字符串与数字类型的 JSON error.code（如 OpenAI 字符串码或部分网关整型码）。
type flexibleErrorCode string

func (f *flexibleErrorCode) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""
		return nil
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		*f = flexibleErrorCode(s)
		return nil
	}
	var num json.Number
	if json.Unmarshal(trimmed, &num) == nil {
		*f = flexibleErrorCode(num.String())
		return nil
	}
	*f = flexibleErrorCode(strings.Trim(string(trimmed), `"`))
	return nil
}

// classifyStatusErrorBody 从非 2xx 错误响应体提取可路由分类，默认归类为不可重试的 ErrPermanent。
func classifyStatusErrorBody(statusCode int, raw []byte) error {
	if statusCode == http.StatusRequestEntityTooLarge {
		return ErrContextExceeded
	}
	var envelope struct {
		Error *struct {
			Code    flexibleErrorCode `json:"code"`
			Type    string            `json:"type"`
			Message string            `json:"message"`
		} `json:"error"`
		Code    flexibleErrorCode `json:"code"`
		Type    string            `json:"type"`
		Message string            `json:"message"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		code, errType, msg := string(envelope.Code), envelope.Type, envelope.Message
		if envelope.Error != nil {
			if string(envelope.Error.Code) != "" {
				code = string(envelope.Error.Code)
			}
			if envelope.Error.Type != "" {
				errType = envelope.Error.Type
			}
			if envelope.Error.Message != "" {
				msg = envelope.Error.Message
			}
		}
		if class := providerBodyErrorClass(code); class != nil {
			return class
		}
		if looksLikeContextExceededMessage(msg) {
			return ErrContextExceeded
		}
		if class := providerBodyErrorClass(errType); class != nil {
			return class
		}
	} else if looksLikeContextExceededMessage(string(raw)) {
		return ErrContextExceeded
	}
	return ErrPermanent
}

// looksLikeContextExceededMessage 兼容未填写 error.code、仅在 message 中声明上下文超限的网关。
func looksLikeContextExceededMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "maximum context length") ||
		strings.Contains(lower, "context length exceeded") ||
		strings.Contains(lower, "context window exceeded") ||
		strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "input is too long")
}

func hasProviderBodyError(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// providerBodyError 对 HTTP 成功响应中的错误分类。供应商原文可能回显请求内容或凭证。
func providerBodyError(response *http.Response, raw json.RawMessage) error {
	var details struct {
		Code    flexibleErrorCode `json:"code"`
		Type    string            `json:"type"`
		Message string            `json:"message"`
	}
	_ = json.Unmarshal(raw, &details)
	class := providerBodyErrorClass(string(details.Code))
	if class == nil && looksLikeContextExceededMessage(details.Message) {
		class = ErrContextExceeded
	}
	if class == nil {
		class = providerBodyErrorClass(details.Type)
	}
	if class == nil {
		class = ErrRetryable
	}
	result := &ResponseError{
		StatusCode: response.StatusCode, Class: class, Message: "provider reported an error",
	}
	if class == ErrRateLimited {
		result.RetryAfter = RetryAfter(response.Header.Get("Retry-After"), 0)
	}
	return result
}

func providerBodyErrorClass(code string) error {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "context_length_exceeded", "context_window_exceeded":
		return ErrContextExceeded
	case "rate_limit_exceeded", "rate_limit_error", "insufficient_quota", "tokens_limit_reached":
		return ErrRateLimited
	case "invalid_api_key", "authentication_error", "permission_denied", "permission_error":
		return ErrAuthentication
	case "invalid_request_error", "content_filter", "content_policy_violation":
		return ErrPermanent
	case "server_error", "internal_server_error", "overloaded_error", "service_unavailable":
		return ErrRetryable
	default:
		return nil
	}
}

// decodeResponse 解析非流式响应体。
func (c *Client) decodeResponse(response *http.Response, request ChatRequest) (ChatResponse, error) {
	var payload struct {
		ID      string          `json:"id"`
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&payload)
	result := ChatResponse{
		InputTokens:       payload.Usage.PromptTokens,
		OutputTokens:      payload.Usage.CompletionTokens,
		ProviderRequestID: payload.ID,
	}
	if hasProviderBodyError(payload.Error) {
		return result, providerBodyError(response, payload.Error)
	}
	if decodeErr != nil {
		return ChatResponse{}, fmt.Errorf("%w: decode response: %v", ErrRetryable, decodeErr)
	}
	if len(payload.Choices) == 0 {
		return ChatResponse{}, fmt.Errorf("%w: provider returned no choices", ErrRetryable)
	}
	choice := payload.Choices[0]
	result.Content = choice.Message.Content
	result.ReasoningContent = choice.Message.ReasoningContent
	result.FinishReason = choice.FinishReason
	result.ToolCalls = make([]ToolCall, 0, len(choice.Message.ToolCalls))
	for _, call := range choice.Message.ToolCalls {
		result.ToolCalls = append(result.ToolCalls, ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments})
	}
	if result.InputTokens == 0 {
		// 非流式供应商也可能省略 usage，不能因此让预算与成本统计恒为零。
		result.InputTokens = int(EstimateRequestTokens(request.Messages, request.Tools))
	}
	if result.OutputTokens == 0 {
		result.OutputTokens = estimateChatResponseOutput(result, EstimateTextTokens(choice.Message.ReasoningContent))
	}
	return result, nil
}

// estimateChatResponseOutput 在供应商未返回 usage 时估算正文、工具调用与推理 Token。
func estimateChatResponseOutput(response ChatResponse, reasoningTokens int64) int {
	if response.Content == "" && len(response.ToolCalls) == 0 {
		return int(reasoningTokens)
	}
	message := ChatMessage{Role: "assistant", Content: response.Content}
	for _, call := range response.ToolCalls {
		message.ToolCalls = append(message.ToolCalls, ChatToolCall{
			ID: call.ID, Type: "function", Function: ChatFunction{Name: call.Name, Arguments: call.Arguments},
		})
	}
	return int(EstimateTokens([]ChatMessage{message}) + reasoningTokens)
}

// streamToolCall 累积流式响应中逐步下发的工具调用片段。
type streamToolCall struct {
	ID        string
	Name      string
	Arguments strings.Builder
}

// decodeStream 解析 OpenAI SSE 流，累计文本、工具调用与用量。
// 读取中断或单帧空闲超时时返回已收到的部分结果与错误，调用方据此避免把半截回答当作成功。
func (c *Client) decodeStream(ctx context.Context, response *http.Response, onDelta func(string), fallbackInputTokens int64) (ChatResponse, error) {
	const maxEventBytes = 1 << 20
	var idleTimedOut atomic.Bool
	var idleTimer *time.Timer
	if c.timeout > 0 {
		idleTimer = time.AfterFunc(c.timeout, func() {
			idleTimedOut.Store(true)
			_ = response.Body.Close()
		})
		defer idleTimer.Stop()
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64<<10), maxEventBytes)
	var event bytes.Buffer
	var content strings.Builder
	var reasoningText strings.Builder
	var reasoning textTokenEstimate
	calls := map[int]*streamToolCall{}
	result := ChatResponse{}
	var readErr error
	done := false
	errorEvent := false
	for scanner.Scan() {
		if idleTimer != nil {
			idleTimer.Reset(c.timeout)
		}
		line := scanner.Bytes()
		if len(line) != 0 {
			field, data, _ := bytes.Cut(line, []byte(":"))
			data, _ = bytes.CutPrefix(data, []byte(" "))
			if bytes.Equal(field, []byte("event")) {
				errorEvent = bytes.Equal(data, []byte("error"))
			} else if bytes.Equal(field, []byte("data")) {
				if event.Len()+len(data)+1 > maxEventBytes {
					readErr = fmt.Errorf("%w: stream event exceeds size limit", ErrRetryable)
					break
				}
				event.Write(data)
				event.WriteByte('\n')
			}
			continue
		}
		// 空行结束一个 SSE 事件；EOF 时尚未结束的事件不能提供完成信号。
		data := bytes.TrimSpace(event.Bytes())
		event.Reset()
		namedError := errorEvent
		errorEvent = false
		if !namedError && len(data) == 0 {
			continue
		}
		if !namedError && bytes.Equal(data, []byte("[DONE]")) {
			done = true
			break
		}
		var chunk struct {
			ID      string          `json:"id"`
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		decodeErr := json.Unmarshal(data, &chunk)
		bodyError := hasProviderBodyError(chunk.Error)
		if decodeErr != nil && !namedError && !bodyError {
			// 损坏帧可能已经丢失正文或工具参数片段，必须显式失败；
			// 静默继续会把不完整回答或工具调用当作成功结果执行。
			readErr = fmt.Errorf("%w: decode stream event: %v", ErrRetryable, decodeErr)
			break
		}
		if chunk.ID != "" {
			result.ProviderRequestID = chunk.ID
		}
		if chunk.Usage != nil {
			result.InputTokens = chunk.Usage.PromptTokens
			result.OutputTokens = chunk.Usage.CompletionTokens
		}
		if bodyError {
			readErr = providerBodyError(response, chunk.Error)
			break
		}
		if namedError {
			readErr = providerBodyError(response, data)
			break
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		reasoning.add(choice.Delta.ReasoningContent)
		reasoningText.WriteString(choice.Delta.ReasoningContent)
		if choice.Delta.Content != "" {
			content.WriteString(choice.Delta.Content)
			onDelta(choice.Delta.Content)
		}
		for _, call := range choice.Delta.ToolCalls {
			item, exists := calls[call.Index]
			if !exists {
				item = &streamToolCall{}
				calls[call.Index] = item
			}
			if call.ID != "" {
				item.ID = call.ID
			}
			if call.Function.Name != "" {
				item.Name = call.Function.Name
			}
			if call.Function.Arguments != "" {
				item.Arguments.WriteString(call.Function.Arguments)
			}
		}
		if finishReason := strings.TrimSpace(choice.FinishReason); finishReason != "" {
			result.FinishReason = finishReason
		}
	}
	if err := scanner.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			readErr = ctxErr
		} else if idleTimedOut.Load() {
			readErr = fmt.Errorf("%w: stream idle timeout", ErrRetryable)
		} else {
			readErr = fmt.Errorf("%w: stream read failed: %v", ErrRetryable, err)
		}
	} else if idleTimedOut.Load() && ctx.Err() == nil {
		readErr = fmt.Errorf("%w: stream idle timeout", ErrRetryable)
	} else if readErr == nil && errorEvent {
		readErr = providerBodyError(response, nil)
	}
	result.Content = content.String()
	result.ReasoningContent = reasoningText.String()
	hasOutput := result.OutputTokens > 0 || len(result.Content) > 0 || len(result.ReasoningContent) > 0 || len(calls) > 0
	// 仅在调用成功或确实产生了部分输出时才回填输入 Token 估算；
	// 零输出的 SSE 报错/空闲超时保持 InputTokens=0，确保路由层 unbilledRejection 正确退还预算预留。
	if result.InputTokens == 0 && fallbackInputTokens > 0 && (readErr == nil || hasOutput) {
		result.InputTokens = int(fallbackInputTokens)
	}
	if len(calls) > 0 {
		indexes := make([]int, 0, len(calls))
		for index := range calls {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		result.ToolCalls = make([]ToolCall, 0, len(calls))
		for _, index := range indexes {
			item := calls[index]
			result.ToolCalls = append(result.ToolCalls, ToolCall{ID: item.ID, Name: item.Name, Arguments: item.Arguments.String()})
		}
	}
	if result.OutputTokens == 0 {
		result.OutputTokens = estimateChatResponseOutput(result, reasoning.tokens())
	}
	if readErr == nil {
		switch strings.ToLower(result.FinishReason) {
		case "length":
			if len(result.ToolCalls) > 0 {
				readErr = fmt.Errorf("%w: stream truncated tool calls (%s)", ErrRetryable, result.FinishReason)
			}
		case "content_filter":
			if len(result.ToolCalls) > 0 {
				readErr = fmt.Errorf("%w: stream filtered tool calls (%s)", react.ErrContentFiltered, result.FinishReason)
			}
		case "stop", "tool_calls", "function_call":
			// 兼容发送明确结束原因后直接关闭流的供应商。
		default:
			if !done {
				readErr = fmt.Errorf("%w: stream ended before completion", ErrRetryable)
			}
		}
	}
	if readErr != nil {
		result.ToolCalls = nil
	}
	return result, readErr
}

// redactedError 读取并截断供应商错误体，防止超长内容或回显敏感信息进入日志。
func (c *Client) redactedError(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, 4096))
	return c.redactRawError(raw, err)
}

// redactRawError 对已读取的错误体先脱敏再截断，避免密钥跨过截断边界时残留明文前缀。
func (c *Client) redactRawError(raw []byte, readErr error) string {
	if readErr != nil {
		return "unreadable error body"
	}
	message := strings.TrimSpace(string(raw))
	if c.apiKey != "" {
		message = strings.ReplaceAll(message, c.apiKey, "[REDACTED]")
		if trimmedKey := strings.TrimSpace(c.apiKey); trimmedKey != "" && trimmedKey != c.apiKey {
			message = strings.ReplaceAll(message, trimmedKey, "[REDACTED]")
		}
	}
	if len(message) > 512 {
		message = strings.ToValidUTF8(message[:512], "")
	}
	return message
}

// RetryAfter 解析 Retry-After 响应头（支持秒数与 HTTP-Date），非法或缺失时返回默认退避时间。
// 当上游建议等待超过 300 秒时：若调用方传入正值 fallback 则返回 fallback（兼容上限兜底语义），
// 若 fallback<=0（如状态码解析路径）则返回 300s 而非 0，保证路由层 wait > MaxRetryAfter 立即触发故障切换。
func RetryAfter(header string, fallback time.Duration) time.Duration {
	const maxRetryAfter = 300 * time.Second
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return fallback
	}
	capExceed := func() time.Duration {
		if fallback > 0 {
			return fallback
		}
		return maxRetryAfter
	}
	if seconds, err := strconv.Atoi(trimmed); err == nil {
		if seconds <= 0 {
			return fallback
		}
		// 先按秒数比较上限再乘 time.Second，避免大整数（如毫秒时间戳 > 9223372036）溢出 int64 变成负数。
		if seconds > int(maxRetryAfter/time.Second) {
			return capExceed()
		}
		return time.Duration(seconds) * time.Second
	}
	if targetTime, err := http.ParseTime(trimmed); err == nil {
		delta := time.Until(targetTime)
		if delta <= 0 {
			return fallback
		}
		if delta > maxRetryAfter {
			return capExceed()
		}
		return delta
	}
	return fallback
}
