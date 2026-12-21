// Package sandbox 调用独立受限 Sandbox Runner 执行高风险工具。
// 高风险工具禁止在应用进程内直接执行；客户端负责认证、超时、响应大小限制与错误分类。
package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// HeaderOutcome 由 Sandbox Runner 在明确“工具尚未派发/无副作用”的 5xx 错误上返回 "known"，
// 避免客户端把凭据失败、MCP 401/429/参数拒绝等确定未执行的错误误判为 ErrToolOutcomeUnknown。
const HeaderOutcome = "X-Harness-Outcome"

// 错误分类，供上层决定失败回填或人工对账。
var (
	// ErrInvalidConfig 配置缺失或不安全。
	ErrInvalidConfig = fmt.Errorf("sandbox configuration is invalid")
	// ErrSandboxUnavailable Sandbox Runner 不可达或返回非法响应。
	ErrSandboxUnavailable = fmt.Errorf("sandbox runner is unavailable")
	// ErrResponseTooLarge Sandbox 响应超过允许大小。
	ErrResponseTooLarge = fmt.Errorf("sandbox response exceeds the size limit")
	// ErrToolNotDispatched 表示工具在派发到目标前即被明确拒绝或失败，确定未产生副作用。
	ErrToolNotDispatched = fmt.Errorf("sandbox tool was not dispatched")
	// ErrToolOutcomeUnknown 表示 Runner 可能已经执行工具，但客户端没有拿到结果。
	ErrToolOutcomeUnknown = fmt.Errorf("sandbox tool outcome unknown")
)

// MCPTarget identifies a user-scoped MCP tool independently of its display alias.
type MCPTarget struct {
	UserID              uuid.UUID `json:"user_id"`
	ServerID            uuid.UUID `json:"server_id"`
	OriginalName        string    `json:"original_name"`
	EndpointFingerprint string    `json:"endpoint_fingerprint"`
}

// SkillFile 是上传到沙箱执行的单个技能包文件。
type SkillFile struct {
	// Path 相对技能包根目录的路径。
	Path string `json:"path"`
	// Content 文件字节内容。
	Content []byte `json:"content"`
	// Mode 可选 POSIX 权限位（例如 0700 或 0644）。
	Mode int `json:"mode,omitempty"`
}

// SkillScriptTarget 描述一次在独立沙箱内执行的技能包脚本任务。
type SkillScriptTarget struct {
	// SkillID 技能包唯一标识，用于在沙箱内隔离技能目录。
	SkillID uuid.UUID `json:"skill_id"`
	// SkillName 技能展示名称。
	SkillName string `json:"skill_name"`
	// ScriptPath 待执行的脚本相对路径。
	ScriptPath string `json:"script_path"`
	// Interpreter 服务端白名单映射后的解释器（如 sh/bash/python3/node）。
	Interpreter string `json:"interpreter"`
	// Args 透传给脚本的参数列表。
	Args []string `json:"args,omitempty"`
	// Files 技能包完整文件集合，执行前上传至沙箱隔离目录。
	Files []SkillFile `json:"files,omitempty"`
}

// Request 是一次 Sandbox 工具执行请求，通过工具名、技能脚本或 MCP 目标定位。
type Request struct {
	// Tool 工具名称。
	Tool string `json:"tool,omitempty"`
	// MCP requests use the identity-aware endpoint.
	MCP *MCPTarget `json:"mcp,omitempty"`
	// SkillScript 描述在沙箱内执行的技能包脚本；仅支持技能脚本的沙箱 Provider 可承接。
	SkillScript *SkillScriptTarget `json:"skill_script,omitempty"`
	// UserID 内置工具与技能脚本所属用户；Runner 必须据此隔离工作区与文件。
	// MCP 请求使用 MCPTarget.UserID，此字段为 nil。
	UserID *uuid.UUID `json:"user_id,omitempty"`
	// SessionID 所属会话 ID；有状态沙箱（如 OpenSandbox）按 (user_id, session_id) 复用隔离实例。
	SessionID *uuid.UUID `json:"session_id,omitempty"`
	// RunID 内置工具所属 Run，便于 Runner 审计与单次执行隔离。
	RunID *uuid.UUID `json:"run_id,omitempty"`
	// Arguments 工具参数 JSON。
	Arguments json.RawMessage `json:"arguments"`
	// RiskLevel 工具风险等级。
	RiskLevel string `json:"risk_level"`
	// TimeoutMS 单次执行超时毫秒。
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
	// IdempotencyKey 可选调用幂等键（经 HTTP Idempotency-Key 头透传至 /execute/mcp，不序列化到 JSON 体以兼容严格解码）。
	IdempotencyKey string `json:"-"`
}

// Response 是 Sandbox Runner 的执行结果。
type Response struct {
	// Output 工具输出 JSON。
	Output json.RawMessage `json:"output"`
	// ErrorCode 业务错误码；为空表示成功。
	ErrorCode string `json:"error_code,omitempty"`
	// Message 脱敏错误摘要。
	Message string `json:"message,omitempty"`
}

// Runner 是高风险工具执行端口。
type Runner interface {
	// Execute 在独立 Sandbox 中执行一次工具调用。
	Execute(ctx context.Context, request Request) (Response, error)
}

// LifecycleRunner 是支持有状态会话沙箱生命周期与技能脚本执行的可选扩展端口。
// OpenSandbox 与仓库内置的 sandbox-runner（HTTP Provider）均实现此接口。
type LifecycleRunner interface {
	Runner
	// SupportsSkillScripts 返回当前沙箱是否支持直接上传技能包并执行脚本。
	SupportsSkillScripts() bool
	// ReleaseSession 主动销毁指定用户与会话关联的沙箱实例。
	ReleaseSession(ctx context.Context, userID, sessionID uuid.UUID) error
	// ReleaseUser 主动销毁指定用户的全部沙箱实例（账号注销）。
	ReleaseUser(ctx context.Context, userID uuid.UUID) error
	// Close 优雅释放沙箱客户端连接与本地缓存。
	Close(ctx context.Context) error
}

// SessionRenewer 是可选的会话沙箱续期端口，供等待人工审批等长暂停期间保活工作区容器。
type SessionRenewer interface {
	// RenewSession 为已存在的会话沙箱续期 TTL；沙箱不存在时静默返回 nil，绝不新建容器。
	RenewSession(ctx context.Context, userID, sessionID uuid.UUID) error
}

// ReleaseRequest 是 Runner `/release` 接口请求体：省略 session_id 表示释放该用户的全部沙箱。
type ReleaseRequest struct {
	// UserID 待释放沙箱所属用户。
	UserID uuid.UUID `json:"user_id"`
	// SessionID 可选会话；为空时释放用户全部沙箱。
	SessionID *uuid.UUID `json:"session_id,omitempty"`
}

// CleanupBackgroundRequest 是 Runner `/cleanup-bg` 接口请求体：按 run_id 清理残留后台进程。
type CleanupBackgroundRequest struct {
	UserID    uuid.UUID  `json:"user_id"`
	SessionID *uuid.UUID `json:"session_id,omitempty"`
	RunID     uuid.UUID  `json:"run_id"`
}

// RenewRequest 是 Runner `/renew` 接口请求体：按 (user_id, session_id) 续期已有沙箱。
type RenewRequest struct {
	UserID    uuid.UUID `json:"user_id"`
	SessionID uuid.UUID `json:"session_id"`
}

// Config 是 Sandbox 客户端配置。
type Config struct {
	// Endpoint Sandbox Runner HTTP 端点。
	Endpoint string
	// Token 出口认证令牌，必须以 Bearer 方式发送。
	Token string
	// AllowInsecure 是否允许明文 HTTP，仅限内网调试。
	AllowInsecure bool
	// Timeout 单次调用超时。
	Timeout time.Duration
	// MaxResponseBytes 响应最大字节数。
	MaxResponseBytes int64
	// SkillScripts Runner 是否支持 skill_script 请求与 `/release` 生命周期接口（仓库内置 sandbox-runner 支持）。
	SkillScripts bool
	// AcquireGrace 工具超时之外为 Runner 侧沙箱冷启动预留的时间；小于等于 0 时使用 AcquireGrace 默认值。
	AcquireGrace time.Duration
}

// Client 是 Sandbox Runner 的 HTTP 客户端。
type Client struct {
	endpoint         string
	token            string
	timeout          time.Duration
	acquireGrace     time.Duration
	maxResponseBytes int64
	skillScripts     bool
	httpClient       *http.Client
}

// NewClient 构造 Sandbox 客户端并校验端点安全性与认证配置。
func NewClient(config Config) (*Client, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(config.Endpoint), "/")
	if endpoint == "" || strings.TrimSpace(config.Token) == "" {
		return nil, fmt.Errorf("%w: endpoint and token are required", ErrInvalidConfig)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("%w: endpoint must be a valid http(s) URL", ErrInvalidConfig)
	}
	if parsed.Scheme != "https" && !config.AllowInsecure {
		return nil, fmt.Errorf("%w: https is required unless allow_insecure is enabled", ErrInvalidConfig)
	}
	if config.Timeout <= 0 {
		config.Timeout = 30 * time.Second
	}
	if config.MaxResponseBytes <= 0 {
		config.MaxResponseBytes = 1024 * 1024
	}
	if config.AcquireGrace <= 0 {
		config.AcquireGrace = AcquireGrace
	}
	// 复用默认 Transport 的连接池参数，但显式禁用环境代理与重定向：
	// 环境代理会把携带 Bearer 的内部请求转发到不可信出口，重定向则可能把令牌带到其他主机。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	// 拨号期解析并校验目标地址，防止域名被解析到云元数据或链路本地地址后泄露令牌。
	transport.DialContext = safeDialContext
	return &Client{
		endpoint: endpoint, token: config.Token, timeout: config.Timeout, acquireGrace: config.AcquireGrace,
		maxResponseBytes: config.MaxResponseBytes, skillScripts: config.SkillScripts,
		httpClient: &http.Client{
			// 每次请求由独立的 callContext 精确控制超时，避免固定 Client.Timeout 截断长工具或冷启动宽限。
			Transport: transport,
			// 不跟随 3xx：返回原始响应，由状态码校验拒绝。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// safeDialContext 解析目标主机并拒绝元数据、链路本地等不应访问的地址。
// 内网 Runner 与回环地址仍允许，保持现有私有网络部署可用。
func safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, resolved := range addresses {
		if blockedSandboxAddress(resolved.IP) {
			return nil, fmt.Errorf("%w: sandbox endpoint resolves to disallowed address %s", ErrInvalidConfig, resolved.IP)
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: sandbox endpoint resolved no addresses", ErrInvalidConfig)
	}
	return nil, lastErr
}

var sandboxAWSIPv6IMDS = func() *net.IPNet {
	_, network, _ := net.ParseCIDR("fd00:ec2::/32")
	return network
}()

// blockedSandboxAddress 判断地址是否属于云元数据、链路本地、组播或未指定地址。
// 私网与回环地址允许，以支持内网/本地部署的 Sandbox Runner。
func blockedSandboxAddress(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	// 常见云厂商元数据地址（阿里云 100.100.100.200、AWS IPv6 IMDS fd00:ec2::/32）。
	if ip.Equal(net.ParseIP("100.100.100.200")) {
		return true
	}
	if sandboxAWSIPv6IMDS != nil && sandboxAWSIPv6IMDS.Contains(ip) {
		return true
	}
	return ip.Equal(net.IPv4bcast)
}

// Execute 调用 Sandbox Runner 并解析结果；响应体超过上限时拒绝解析。
func (c *Client) Execute(ctx context.Context, request Request) (Response, error) {
	if c == nil {
		return Response{}, fmt.Errorf("%w: client is nil", ErrInvalidConfig)
	}
	if !json.Valid(request.Arguments) {
		return Response{}, fmt.Errorf("%w: valid arguments are required", ErrInvalidConfig)
	}
	if request.SkillScript != nil && !c.skillScripts {
		return Response{}, fmt.Errorf("%w: skill script execution is unsupported by http sandbox client", ErrInvalidConfig)
	}
	path := "/execute"
	if target := request.MCP; target != nil {
		fingerprint, err := hex.DecodeString(target.EndpointFingerprint)
		if request.Tool != "" || request.SkillScript != nil || target.UserID == uuid.Nil || target.ServerID == uuid.Nil ||
			strings.TrimSpace(target.OriginalName) == "" || err != nil || len(fingerprint) != sha256.Size {
			return Response{}, fmt.Errorf("%w: a complete MCP target is required", ErrInvalidConfig)
		}
		path = "/execute/mcp"
	} else if strings.TrimSpace(request.Tool) == "" && request.SkillScript == nil {
		return Response{}, fmt.Errorf("%w: tool is required", ErrInvalidConfig)
	}
	maxTimeout := c.timeout + c.acquireGrace
	if maxTimeout < 10*time.Minute {
		maxTimeout = 10 * time.Minute
	}
	timeout := c.timeout + c.acquireGrace
	if request.TimeoutMS > 0 {
		// Runner 侧工具超时从沙箱就绪后计时，客户端额外预留冷启动宽限，不再被默认 60s 强行截断。
		requested := time.Duration(request.TimeoutMS)*time.Millisecond + c.acquireGrace
		if requested > 0 {
			timeout = requested
			if timeout > maxTimeout {
				timeout = maxTimeout
			}
		}
	}
	callContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var connected atomic.Bool
	callContext = httptrace.WithClientTrace(callContext, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	payload, err := json.Marshal(request)
	if err != nil {
		return Response{}, fmt.Errorf("%w: encode request", ErrInvalidConfig)
	}
	httpRequest, err := http.NewRequestWithContext(callContext, http.MethodPost, c.endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return Response{}, fmt.Errorf("%w: build request", ErrInvalidConfig)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+c.token)
	if key := strings.TrimSpace(request.IdempotencyKey); key != "" {
		httpRequest.Header.Set("Idempotency-Key", key)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(httpRequest.Header))
	// 只读后台轮询（shell_bg_poll）无外部副作用，网络超时或 5xx 不应触发人工对账。
	readOnlyPoll := request.MCP == nil && request.SkillScript == nil && strings.TrimSpace(request.Tool) == "shell_bg_poll"
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		if connected.Load() && !readOnlyPoll {
			return Response{}, fmt.Errorf("%w: %w: %v", ErrToolOutcomeUnknown, ErrSandboxUnavailable, err)
		}
		return Response{}, fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		outcomeKnown := strings.EqualFold(strings.TrimSpace(response.Header.Get(HeaderOutcome)), "known")
		if !readOnlyPoll && !outcomeKnown && (response.StatusCode >= 500 || response.StatusCode == http.StatusRequestTimeout) {
			return Response{}, fmt.Errorf("%w: %w: status %d", ErrToolOutcomeUnknown, ErrSandboxUnavailable, response.StatusCode)
		}
		return Response{}, fmt.Errorf("%w: status %d", ErrSandboxUnavailable, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, c.maxResponseBytes+1))
	if err != nil {
		return Response{}, fmt.Errorf("%w: %w: read response", ErrToolOutcomeUnknown, ErrSandboxUnavailable)
	}
	if int64(len(body)) > c.maxResponseBytes {
		return Response{}, fmt.Errorf("%w: %w", ErrToolOutcomeUnknown, ErrResponseTooLarge)
	}
	var decoded Response
	if err := json.Unmarshal(body, &decoded); err != nil {
		return Response{}, fmt.Errorf("%w: %w: decode response", ErrToolOutcomeUnknown, ErrSandboxUnavailable)
	}
	if decoded.ErrorCode == "" && !json.Valid(decoded.Output) {
		return Response{}, fmt.Errorf("%w: %w: invalid output json", ErrToolOutcomeUnknown, ErrSandboxUnavailable)
	}
	return decoded, nil
}

// SupportsSkillScripts 返回 Runner 是否声明支持技能脚本与生命周期接口。
func (c *Client) SupportsSkillScripts() bool { return c != nil && c.skillScripts }

// ReleaseSession 请求 Runner 销毁指定用户与会话的沙箱；Runner 未声明生命周期能力时为空操作。
func (c *Client) ReleaseSession(ctx context.Context, userID, sessionID uuid.UUID) error {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return nil
	}
	session := sessionID
	return c.release(ctx, ReleaseRequest{UserID: userID, SessionID: &session})
}

// ReleaseUser 请求 Runner 销毁指定用户的全部沙箱；Runner 未声明生命周期能力时为空操作。
func (c *Client) ReleaseUser(ctx context.Context, userID uuid.UUID) error {
	if userID == uuid.Nil {
		return nil
	}
	return c.release(ctx, ReleaseRequest{UserID: userID})
}

// Close 释放空闲连接。
func (c *Client) Close(context.Context) error {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

func (c *Client) release(ctx context.Context, request ReleaseRequest) error {
	if c == nil || !c.skillScripts {
		return nil
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("%w: encode release request", ErrInvalidConfig)
	}
	callContext, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(callContext, http.MethodPost, c.endpoint+"/release", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("%w: build release request", ErrInvalidConfig)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+c.token)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(httpRequest.Header))
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, c.maxResponseBytes))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: release status %d", ErrSandboxUnavailable, response.StatusCode)
	}
	return nil
}

// CleanupRunBackgroundCommands 请求 HTTP Runner 清理指定 Run 在沙箱内遗留的后台进程。
// 旧版 Runner 未实现 /cleanup-bg（返回 404/405）时静默降级，不阻断主流程。
func (c *Client) CleanupRunBackgroundCommands(ctx context.Context, userID, sessionID, runID uuid.UUID) error {
	if c == nil || !c.skillScripts || userID == uuid.Nil || runID == uuid.Nil {
		return nil
	}
	var sessionPtr *uuid.UUID
	if sessionID != uuid.Nil {
		s := sessionID
		sessionPtr = &s
	}
	return c.postLifecycleOptional(ctx, "/cleanup-bg", CleanupBackgroundRequest{
		UserID: userID, SessionID: sessionPtr, RunID: runID,
	})
}

// RenewSession 请求 HTTP Runner 为等待审批中的已有会话沙箱续期 TTL。
func (c *Client) RenewSession(ctx context.Context, userID, sessionID uuid.UUID) error {
	if c == nil || !c.skillScripts || userID == uuid.Nil || sessionID == uuid.Nil {
		return nil
	}
	return c.postLifecycleOptional(ctx, "/renew", RenewRequest{
		UserID: userID, SessionID: sessionID,
	})
}

func (c *Client) postLifecycleOptional(ctx context.Context, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%w: encode %s request", ErrInvalidConfig, path)
	}
	callContext, cancel := context.WithTimeout(ctx, min(c.timeout, 15*time.Second))
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(callContext, http.MethodPost, c.endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("%w: build %s request", ErrInvalidConfig, path)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+c.token)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(httpRequest.Header))
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, c.maxResponseBytes))
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: %s status %d", ErrSandboxUnavailable, path, response.StatusCode)
	}
	return nil
}

var (
	_ LifecycleRunner   = (*Client)(nil)
	_ BackgroundCleaner = (*Client)(nil)
	_ SessionRenewer    = (*Client)(nil)
)
