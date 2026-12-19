// Package mcp 实现最小可用的 MCP Streamable HTTP 客户端，供 ReAct 工具执行层调用。
package mcp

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
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// 客户端错误分类。
var (
	// ErrInvalidEndpoint 端点不是安全的 HTTPS 地址。
	ErrInvalidEndpoint = errors.New("invalid MCP endpoint")
	// ErrRPC MCP 服务返回 JSON-RPC 错误。
	ErrRPC = errors.New("MCP JSON-RPC error")
	// ErrTransport 网络失败、响应解析失败或服务端 5xx；请求可能已经执行。
	ErrTransport = errors.New("MCP transport error")
	// ErrToolOutcomeUnknown indicates a tools/call request may have been executed.
	ErrToolOutcomeUnknown = errors.New("MCP tool outcome unknown")
	// ErrSessionExpired 服务端已回收会话（HTTP 404），需要重新初始化。
	ErrSessionExpired = errors.New("MCP session expired")
	// ErrToolRejected 服务端在 4xx 层拒绝请求；工具未被派发，可安全重试或回填模型。
	ErrToolRejected = errors.New("MCP request rejected")
	// ErrToolUnauthorized 服务端以 401/403 拒绝鉴权；属于配置故障，需要人工修复凭证。
	ErrToolUnauthorized = errors.New("MCP authentication failed")
	// ErrRateLimited 服务端限流拒绝请求；工具未被派发，应按退避策略稍后重试。
	ErrRateLimited = errors.New("MCP rate limited")
)

// statusError 保留被拒绝请求的 HTTP 状态与诊断摘要，供判定是否已派发和记录排查线索。
type statusError struct {
	// status HTTP 状态码。
	status int
	// kind 错误分类哨兵，用于 errors.Is 判定。
	kind error
	// detail 响应头与响应体摘要，已截断并去除非法 UTF-8。
	detail string
}

// Error 输出分类、状态码与诊断摘要；凭证不会进入错误文本。
func (e *statusError) Error() string {
	return fmt.Sprintf("%v: status %d%s", e.kind, e.status, e.detail)
}

// Unwrap 返回错误分类哨兵，保持 errors.Is 语义。
func (e *statusError) Unwrap() error {
	return e.kind
}

// maxResponseBytes 限制单次 MCP 响应大小，避免恶意服务耗尽内存。
const maxResponseBytes = 8 << 20

// AuthHeader 根据鉴权类型与凭证构造单个请求头，凭证永不写入日志。
// 需要多个请求头时使用 AuthHeaders，凭证可传 JSON 对象。
func AuthHeader(authType, credential string) (string, string) {
	headers := AuthHeaders(authType, credential)
	for name, values := range headers {
		if len(values) > 0 {
			return name, values[0]
		}
	}
	return "", ""
}

// AuthHeaders 根据鉴权类型与凭证构造完整请求头集合。
// header 类型的凭证支持两种格式：单个 "Name: value" 字符串，或 JSON 对象 {"Name":"value"}。
func AuthHeaders(authType, credential string) http.Header {
	headers := make(http.Header)
	switch authType {
	case "bearer", "oauth":
		if strings.TrimSpace(credential) != "" {
			setMCPHeader(headers, "Authorization", "Bearer "+strings.TrimSpace(credential))
		}
	case "header":
		trimmed := strings.TrimSpace(credential)
		if trimmed == "" {
			return headers
		}
		// 优先按 JSON 对象解析多请求头，满足需要 Authorization 与业务自定义头的 MCP 服务。
		var bundle map[string]string
		if json.Unmarshal([]byte(trimmed), &bundle) == nil && len(bundle) > 0 {
			for name, value := range bundle {
				if validMCPHeader(name, value) {
					setMCPHeader(headers, name, value)
				}
			}
			if len(headers) > 0 {
				return headers
			}
		}
		parts := strings.SplitN(trimmed, ":", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" {
			name, value := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
			if validMCPHeader(name, value) {
				setMCPHeader(headers, name, value)
			}
			return headers
		}
		setMCPHeader(headers, "X-MCP-Key", trimmed)
	}
	return headers
}

// setMCPHeader 直接写入请求头并保留调用方大小写，HTTP 协议本身按大小写不敏感匹配。
func setMCPHeader(headers http.Header, name, value string) {
	headers[strings.TrimSpace(name)] = []string{value}
}

// validMCPHeader 校验请求头名称与值，阻止换行注入与非法头名。
func validMCPHeader(name, value string) bool {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for _, char := range name {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
			return false
		}
	}
	return true
}

// Client 调用 MCP Streamable HTTP 端点，支持 JSON 与单事件 SSE 响应。
type Client struct {
	// endpoint 已校验的 HTTPS 端点。
	endpoint string
	// authHeaders 鉴权头集合，仅在内存中存在。
	authHeaders http.Header
	// http 禁用重定向的 HTTP 客户端。
	http *http.Client
	// allowPrivate 允许连接内网 MCP 端点；仅管理员显式配置时开启。
	allowPrivate bool
	// mu 串行化初始化与请求编号，避免会话状态竞争。
	mu sync.Mutex
	// initialized 是否已完成 initialize 握手。
	initialized bool
	// sessionID 服务端返回的 MCP 会话 ID。
	sessionID string
	// nextID JSON-RPC 请求编号。
	nextID int64
}

// Option 用于注入测试 HTTP 客户端与网络策略。
type Option func(*Client)

// WithHTTPClient 覆写 HTTP 客户端，测试可注入信任自签证书的 Transport。
func WithHTTPClient(client *http.Client) Option {
	return func(c *Client) {
		if client != nil {
			c.http = client
		}
	}
}

// WithAllowPrivateEndpoints 允许连接 RFC1918 内网地址；回环、链路本地与元数据地址仍被拒绝。
// 该开关只应由管理员通过服务端配置开启，禁止由普通用户请求参数控制。
func WithAllowPrivateEndpoints(allow bool) Option {
	return func(c *Client) {
		c.allowPrivate = allow
	}
}

// NewClient 构造 MCP 客户端，兼容单请求头调用方。
func NewClient(endpoint, authHeader, authValue string, timeout time.Duration, options ...Option) (*Client, error) {
	headers := make(http.Header)
	if authHeader != "" && authValue != "" {
		setMCPHeader(headers, authHeader, authValue)
	}
	return NewClientWithHeaders(endpoint, headers, timeout, options...)
}

// newSafeMCPTransport 构造共享的安全 MCP Transport：禁用代理，并在拨号期强制校验解析后的 IP。
func newSafeMCPTransport(allowPrivate bool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if transport.MaxIdleConnsPerHost < 32 {
		transport.MaxIdleConnsPerHost = 32
	}
	transport.DialContext = safeDialContextWithPolicy(30*time.Second, allowPrivate)
	return transport
}

var (
	publicMCPTransport  = newSafeMCPTransport(false)
	privateMCPTransport = newSafeMCPTransport(true)
)

// NewClientWithHeaders 使用完整鉴权头集合构造 MCP 客户端；端点必须是 HTTPS 且不包含用户信息。
func NewClientWithHeaders(endpoint string, authHeaders http.Header, timeout time.Duration, options ...Option) (*Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return nil, ErrInvalidEndpoint
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &Client{endpoint: parsed.String(), authHeaders: authHeaders.Clone()}
	for _, option := range options {
		option(client)
	}
	if client.http == nil {
		transport := publicMCPTransport
		if client.allowPrivate {
			transport = privateMCPTransport
		}
		client.http = &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				// 禁止重定向，避免凭证被转发到未准入的地址。
				return http.ErrUseLastResponse
			},
		}
	}
	return client, nil
}

// CloseIdleConnections 释放自定义 Transport 的空闲连接；共享 Transport 不受影响。
func (c *Client) CloseIdleConnections() {
	if c == nil || c.http == nil || c.http.Transport == nil {
		return
	}
	if c.http.Transport == publicMCPTransport || c.http.Transport == privateMCPTransport {
		return
	}
	if closer, ok := c.http.Transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// safeDialContext 在拨号前解析并校验目标 IP，默认拒绝内网、回环、链路本地与元数据地址。
func safeDialContext(timeout time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
	return safeDialContextWithPolicy(timeout, false)
}

// safeDialContextWithPolicy 按管理员配置决定是否允许 RFC1918 内网地址；
// 回环、链路本地与云元数据地址始终拒绝，避免开放内网能力后仍可访问本机与元数据服务。
func safeDialContextWithPolicy(timeout time.Duration, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address", ErrInvalidEndpoint)
		}
		if ip := net.ParseIP(host); ip != nil {
			if !allowedMCPIP(ip, allowPrivate) {
				return nil, fmt.Errorf("%w: private or metadata address", ErrInvalidEndpoint)
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr != nil {
				return nil, fmt.Errorf("%w: dial failed: %w", ErrTransport, dialErr)
			}
			return conn, nil
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("%w: resolve host", ErrTransport)
		}
		allowedCount := 0
		var lastDialErr error
		for _, resolved := range ips {
			if !allowedMCPIP(resolved.IP, allowPrivate) {
				continue
			}
			allowedCount++
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastDialErr = dialErr
		}
		if allowedCount == 0 {
			return nil, fmt.Errorf("%w: private or metadata address", ErrInvalidEndpoint)
		}
		return nil, fmt.Errorf("%w: dial failed: %w", ErrTransport, lastDialErr)
	}
}

// mcpBlockedNetworks 是云厂商元数据与非公有可路由网段。
// net.IP.IsPrivate 只覆盖 RFC1918/ULA，不覆盖 CGNAT(100.64/10，含阿里云 100.100.100.200)、
// IETF 协议分配段 192.0.0.0/24 与 AWS IPv6 元数据地址，必须显式拒绝。
var mcpBlockedNetworks = func() []*net.IPNet {
	cidrs := []string{
		"100.64.0.0/10",
		"192.0.0.0/24",
		"198.18.0.0/15",
		"fd00:ec2::/32",
	}
	networks := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		if _, network, err := net.ParseCIDR(cidr); err == nil {
			networks = append(networks, network)
		}
	}
	return networks
}()

// allowedMCPIP 判断地址是否允许连接；allowPrivate 只放开 RFC1918，不放开回环与元数据网段。
func allowedMCPIP(ip net.IP, allowPrivate bool) bool {
	if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	for _, network := range mcpBlockedNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	if ip.IsPrivate() {
		return allowPrivate
	}
	return true
}

// isPublicIP 判断地址是否为公网可路由地址。
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	for _, network := range mcpBlockedNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

// rpcError 是 JSON-RPC 错误对象。
type rpcError struct {
	// Code 错误码。
	Code int `json:"code"`
	// Message 错误信息，可能包含服务端细节。
	Message string `json:"message"`
}

// rpcResponse 是 JSON-RPC 响应。
type rpcResponse struct {
	// JSONRPC 协议版本。
	JSONRPC string `json:"jsonrpc"`
	// ID 请求编号。
	ID json.RawMessage `json:"id"`
	// Result 成功结果。
	Result json.RawMessage `json:"result"`
	// Error 失败信息。
	Error *rpcError `json:"error"`
}

// Tool 是 MCP 服务暴露的工具定义。
type Tool struct {
	// Name 原始工具名。
	Name string `json:"name"`
	// Description 工具用途。
	Description string `json:"description"`
	// InputSchema JSON Schema 参数定义。
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Content 是工具返回的单个内容块。
type Content struct {
	// Type 内容类型，如 text。
	Type string `json:"type"`
	// Text 文本内容。
	Text string `json:"text,omitempty"`
	// Data 二进制内容 Base64，未使用时为空。
	Data string `json:"data,omitempty"`
	// MimeType 内容类型。
	MimeType string `json:"mimeType,omitempty"`
}

// CallResult 是 tools/call 的返回结果。
type CallResult struct {
	// Content 内容块列表。
	Content []Content `json:"content"`
	// IsError 工具是否返回业务错误。
	IsError bool `json:"isError"`
	// StructuredContent 结构化输出。
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
}

// Initialize 执行 initialize 握手并发送 initialized 通知；重复调用幂等。
func (c *Client) Initialize(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.initialized {
		return nil
	}
	params := map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "harness-agent", "version": "1.0"},
	}
	response, err := c.callLocked(ctx, "initialize", params, true)
	if err != nil {
		return err
	}
	var result struct {
		// ProtocolVersion 服务端协议版本。
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return fmt.Errorf("%w: decode initialize result", ErrTransport)
	}
	// initialized 通知失败不影响后续工具调用，部分服务允许省略。
	_ = c.notifyLocked(ctx, "notifications/initialized", map[string]any{})
	c.initialized = true
	return nil
}

// ListTools 读取全部工具定义，按 cursor 分页最多 10 页。
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	if err := c.Initialize(ctx); err != nil {
		return nil, err
	}
	var tools []Tool
	cursor := ""
	for page := 0; page < 10; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		response, err := c.call(ctx, "tools/list", params, false)
		if err != nil {
			return nil, err
		}
		var result struct {
			// Tools 工具列表。
			Tools []Tool `json:"tools"`
			// NextCursor 下一页游标。
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(response.Result, &result); err != nil {
			return nil, fmt.Errorf("%w: decode tools/list result", ErrTransport)
		}
		tools = append(tools, result.Tools...)
		if result.NextCursor == "" {
			break
		}
		cursor = result.NextCursor
	}
	return tools, nil
}

// CallTool 调用指定工具；结果中的内容由执行层视为不可信数据。
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage) (CallResult, error) {
	return c.CallToolWithMeta(ctx, name, arguments, nil)
}

// CallToolWithMeta 调用指定工具并通过 MCP _meta 传递幂等键等调用元数据。
// meta 只允许非敏感元数据，凭证仍只放在请求头中。
func (c *Client) CallToolWithMeta(ctx context.Context, name string, arguments json.RawMessage, meta map[string]any) (CallResult, error) {
	if err := c.Initialize(ctx); err != nil {
		return CallResult{}, err
	}
	result, err := c.callTool(ctx, name, arguments, meta)
	if !retryableCallError(err) {
		return result, err
	}
	// 缓存复用的客户端可能持有已被服务端回收的会话，部分网关也会用 400/405 表示会话失效；
	// 这些状态证明请求未被派发，重置会话后重新握手并重试一次是安全的。
	c.resetSession()
	if initErr := c.Initialize(ctx); initErr != nil {
		return CallResult{}, initErr
	}
	return c.callTool(ctx, name, arguments, meta)
}

// retryableCallError 判断 tools/call 失败能否在重置会话后安全重试一次。
// 只有服务端明确拒绝派发（会话或方法层）的状态才可重试；限流与鉴权重试无意义。
func retryableCallError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSessionExpired) {
		return true
	}
	var rejected *statusError
	if errors.As(err, &rejected) {
		return rejected.status == http.StatusBadRequest || rejected.status == http.StatusMethodNotAllowed
	}
	return false
}

// callTool 执行一次 tools/call，供会话重置后的重试复用。
func (c *Client) callTool(ctx context.Context, name string, arguments json.RawMessage, meta map[string]any) (CallResult, error) {
	if err := ctx.Err(); err != nil {
		return CallResult{}, err
	}
	params := map[string]any{"name": name, "arguments": json.RawMessage(`{}`)}
	if len(arguments) > 0 {
		params["arguments"] = arguments
	}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	response, err := c.call(ctx, "tools/call", params, false)
	if err != nil {
		if errors.Is(err, ErrTransport) {
			err = errors.Join(ErrToolOutcomeUnknown, err)
		}
		return CallResult{}, err
	}
	var result CallResult
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return CallResult{}, fmt.Errorf("%w: %w: decode tools/call result", ErrToolOutcomeUnknown, ErrTransport)
	}
	if result.Content == nil && result.StructuredContent == nil {
		return CallResult{}, fmt.Errorf("%w: %w: missing tools/call result content", ErrToolOutcomeUnknown, ErrTransport)
	}
	return result, nil
}

// resetSession 清空会话状态，使下一次 Initialize 重新执行完整握手。
func (c *Client) resetSession() {
	c.mu.Lock()
	c.sessionID = ""
	c.initialized = false
	c.mu.Unlock()
}

// notify 发送无编号 JSON-RPC 通知。
func (c *Client) notify(ctx context.Context, method string, params any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notifyLocked(ctx, method, params)
}

// notifyLocked 在已持有锁时发送通知。
func (c *Client) notifyLocked(ctx context.Context, method string, params any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	c.applyAuth(request)
	if c.sessionID != "" {
		request.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(request.Header))
	response, err := c.http.Do(request)
	if err != nil {
		if errors.Is(err, ErrInvalidEndpoint) {
			return fmt.Errorf("%w: blocked endpoint", ErrInvalidEndpoint)
		}
		return fmt.Errorf("%w: transport failure: %w", ErrTransport, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return fmt.Errorf("%w: notification status %d", ErrTransport, response.StatusCode)
	}
	return nil
}

// call 执行一次 JSON-RPC 请求并解析 JSON 或 SSE 响应；requireSession 为真时记录会话 ID。
// 仅在生成请求编号与读写会话 ID 时持锁，网络往返期间不阻塞其他并发工具调用。
func (c *Client) call(ctx context.Context, method string, params any, requireSession bool) (rpcResponse, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	sessionID := c.sessionID
	c.mu.Unlock()
	response, session, err := c.roundTrip(ctx, id, sessionID, method, params, requireSession)
	if err != nil {
		return rpcResponse{}, err
	}
	if session != "" && len(session) <= 256 {
		c.mu.Lock()
		c.sessionID = session
		c.mu.Unlock()
	}
	return response, nil
}

// callLocked 在已持有锁时执行 JSON-RPC 请求，仅用于初始化握手等必须串行的阶段。
func (c *Client) callLocked(ctx context.Context, method string, params any, requireSession bool) (rpcResponse, error) {
	c.nextID++
	id := c.nextID
	response, session, err := c.roundTrip(ctx, id, c.sessionID, method, params, requireSession)
	if err != nil {
		return rpcResponse{}, err
	}
	if session != "" && len(session) <= 256 {
		c.sessionID = session
	}
	return response, nil
}

// roundTrip 发送单次请求并解码响应；返回服务端会话 ID 供调用方按需回写。
func (c *Client) roundTrip(ctx context.Context, id int64, sessionID, method string, params any, requireSession bool) (rpcResponse, string, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return rpcResponse{}, "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return rpcResponse{}, "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	c.applyAuth(request)
	if sessionID != "" {
		request.Header.Set("Mcp-Session-Id", sessionID)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(request.Header))
	response, err := c.http.Do(request)
	if err != nil {
		// 拨号前被 SSRF 拦截时从未建立 TCP 连接，不得归类为 ErrTransport（否则上层误判为副作用未知并进入人工对账）。
		if errors.Is(err, ErrInvalidEndpoint) {
			return rpcResponse{}, "", fmt.Errorf("%w: blocked endpoint", ErrInvalidEndpoint)
		}
		return rpcResponse{}, "", fmt.Errorf("%w: transport failure: %w", ErrTransport, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusAccepted && method == "notifications/initialized" {
		return rpcResponse{}, "", nil
	}
	if response.StatusCode != http.StatusOK {
		// 已持有会话却收到 404，说明服务端回收了会话；交由上层重新初始化后重试。
		if response.StatusCode == http.StatusNotFound && sessionID != "" {
			return rpcResponse{}, "", fmt.Errorf("%w: status %d", ErrSessionExpired, response.StatusCode)
		}
		return rpcResponse{}, "", classifyHTTPStatus(response)
	}
	session := ""
	if requireSession {
		session = response.Header.Get("Mcp-Session-Id")
	}
	decoded, err := readPayload(response, id)
	if err != nil {
		return rpcResponse{}, "", err
	}
	if decoded.JSONRPC != "2.0" || !matchesRPCID(decoded.ID, id) {
		return rpcResponse{}, "", fmt.Errorf("%w: response does not match request", ErrTransport)
	}
	if decoded.Error != nil {
		rpcErr := fmt.Errorf("%w: code %d: %s", ErrRPC, decoded.Error.Code, truncate(decoded.Error.Message, 256))
		if method == "tools/call" {
			switch decoded.Error.Code {
			case -32700, -32600, -32601, -32602:
				// Protocol and parameter rejection indicate that dispatch did not occur.
			default:
				rpcErr = errors.Join(ErrToolOutcomeUnknown, rpcErr)
			}
		}
		return rpcResponse{}, "", rpcErr
	}
	if len(decoded.Result) == 0 {
		return rpcResponse{}, "", fmt.Errorf("%w: empty result", ErrTransport)
	}
	return decoded, session, nil
}

// applyAuth 设置鉴权头；头名称与值均来自内存中的已解密凭证。
func (c *Client) applyAuth(request *http.Request) {
	for name, values := range c.authHeaders {
		for _, value := range values {
			request.Header.Set(name, value)
		}
	}
}

// classifyHTTPStatus 把非 200 响应映射为可判断"是否已派发"的错误。
// 4xx 表示服务端在派发前拒绝请求，可安全重试或回填模型；5xx 与超时才可能是结果未知。
// 客户端禁止跟随重定向，因此 3xx 同样属于未派发。
func classifyHTTPStatus(response *http.Response) error {
	status := response.StatusCode
	detail := rejectionDetail(response)
	switch {
	case status == http.StatusTooManyRequests:
		return &statusError{status: status, kind: ErrRateLimited, detail: detail}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &statusError{status: status, kind: ErrToolUnauthorized, detail: detail}
	case status >= 300 && status < 400:
		return &statusError{status: status, kind: ErrToolRejected, detail: detail}
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooEarly:
		return &statusError{status: status, kind: ErrToolRejected, detail: detail}
	default:
		return fmt.Errorf("%w: status %d%s", ErrTransport, status, detail)
	}
}

// rejectionDetail 汇总响应头与响应体摘要，为 405 等拒绝提供可定位的排查线索。
// 响应体只保留前缀且去除非法 UTF-8，避免超长或二进制内容污染错误文本与数据库。
func rejectionDetail(response *http.Response) string {
	parts := make([]string, 0, 4)
	if allow := strings.TrimSpace(response.Header.Get("Allow")); allow != "" {
		parts = append(parts, "allow="+truncate(allow, 64))
	}
	if retryAfter := strings.TrimSpace(response.Header.Get("Retry-After")); retryAfter != "" {
		parts = append(parts, "retry_after="+truncate(retryAfter, 16))
	}
	if correlation := strings.TrimSpace(response.Header.Get("x-correlation-id")); correlation != "" {
		parts = append(parts, "correlation_id="+truncate(correlation, 64))
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, 256))
	if err == nil || len(payload) > 0 {
		if body := sanitizeErrorBody(string(payload)); body != "" {
			parts = append(parts, "body="+body)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

// sanitizeErrorBody 去除首尾空白、非法 UTF-8 与控制字符，并截断到固定长度。
func sanitizeErrorBody(body string) string {
	body = strings.ToValidUTF8(body, "")
	body = strings.Map(func(char rune) rune {
		if char == '\n' || char == '\t' {
			return ' '
		}
		if char < ' ' || char == 0x7f {
			return -1
		}
		return char
	}, body)
	// 先按字节截断再去一次非法 UTF-8，保证错误文本可直接写入日志与数据库。
	return strings.ToValidUTF8(truncate(strings.TrimSpace(body), 256), "")
}

// readPayload 读取 JSON 或 SSE 响应体并返回与请求编号匹配的 JSON-RPC 响应。
// Streamable HTTP 允许服务端在最终响应前发送进度、日志等通知事件；
// 必须跳过这些无编号事件，否则会把通知当作结果解析。
func readPayload(response *http.Response, id int64) (rpcResponse, error) {
	limited := io.LimitReader(response.Body, maxResponseBytes+1)
	if stringContainsFold(response.Header.Get("Content-Type"), "text/event-stream") {
		return readSSEResponse(limited, id)
	}
	payload, err := io.ReadAll(limited)
	if err != nil {
		return rpcResponse{}, fmt.Errorf("%w: read response", ErrTransport)
	}
	if len(payload) > maxResponseBytes {
		return rpcResponse{}, fmt.Errorf("%w: response too large", ErrTransport)
	}
	var decoded rpcResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return rpcResponse{}, fmt.Errorf("%w: decode response", ErrTransport)
	}
	return decoded, nil
}

// readSSEResponse 逐事件扫描 SSE，跳过通知与心跳，返回编号匹配的响应事件。
func readSSEResponse(reader io.Reader, id int64) (rpcResponse, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 1024), maxResponseBytes)
	var data []string
	// dispatch 解析累积的 data 行；返回 true 表示已取得目标响应。
	dispatch := func() (rpcResponse, bool, error) {
		if len(data) == 0 {
			return rpcResponse{}, false, nil
		}
		payload := strings.TrimSpace(strings.Join(data, "\n"))
		data = data[:0]
		if payload == "" || payload == "[DONE]" {
			return rpcResponse{}, false, nil
		}
		var decoded rpcResponse
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
			// 无法解析的事件不是有效响应，继续等待后续事件。
			return rpcResponse{}, false, nil
		}
		// 通知事件没有 id、result 与 error，必须跳过。
		if len(decoded.ID) == 0 && len(decoded.Result) == 0 && decoded.Error == nil {
			return rpcResponse{}, false, nil
		}
		if !matchesRPCID(decoded.ID, id) {
			// 其他请求的响应或无关事件，跳过并由最终超时/空响应兜底。
			return rpcResponse{}, false, nil
		}
		return decoded, true, nil
	}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "":
			if decoded, ok, err := dispatch(); err != nil {
				return rpcResponse{}, err
			} else if ok {
				return decoded, nil
			}
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return rpcResponse{}, fmt.Errorf("%w: read SSE response", ErrTransport)
	}
	// 流结束时最后一段事件可能没有空行分隔。
	if decoded, ok, err := dispatch(); err != nil {
		return rpcResponse{}, err
	} else if ok {
		return decoded, nil
	}
	return rpcResponse{}, fmt.Errorf("%w: empty SSE response", ErrTransport)
}

// matchesRPCID 兼容数字与字符串两种 JSON-RPC 编号形式。
func matchesRPCID(raw json.RawMessage, id int64) bool {
	want := strconv.FormatInt(id, 10)
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return number.String() == want
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text == want
	}
	return false
}

// stringContainsFold 判断 Content-Type 是否包含媒体类型，忽略大小写。
func stringContainsFold(value, part string) bool {
	return strings.Contains(strings.ToLower(value), strings.ToLower(part))
}

// truncate 截断错误信息，避免服务端超长内容进入日志。
func truncate(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	return value[:maximum]
}

// ParseRetryAfter 解析 Retry-After 头，供上层统一退避；保留与模型适配器一致的语义。
func ParseRetryAfter(header string, fallback time.Duration) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds <= 0 || seconds > 300 {
		return fallback
	}
	return time.Duration(seconds) * time.Second
}
