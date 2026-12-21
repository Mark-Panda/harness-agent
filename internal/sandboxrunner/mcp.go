package sandboxrunner

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

var (
	// ErrTargetInvalid 表示 MCP 目标参数缺失或格式非法（映射 HTTP 400）。
	ErrTargetInvalid = errors.New("sandbox runner: invalid mcp target")
	// ErrTargetNotFound 表示目标 MCP 服务不存在（映射 HTTP 404）。
	ErrTargetNotFound = errors.New("sandbox runner: mcp server not found")
	// ErrTargetForbidden 表示目标 MCP 已禁用或端点指纹与配置不一致（映射 HTTP 403）。
	ErrTargetForbidden = errors.New("sandbox runner: mcp target rejected")
)

// MCPCaller 抽象单次 MCP 工具调用，便于单元测试替换网络实现。
type MCPCaller interface {
	CallToolWithMeta(ctx context.Context, name string, arguments json.RawMessage, meta map[string]any) (mcp.CallResult, error)
	CloseIdleConnections()
}

// MCPClientFactory 按端点、鉴权头、超时与私网策略构造 MCP 客户端。
type MCPClientFactory func(endpoint string, headers http.Header, timeout time.Duration, allowPrivate bool) (MCPCaller, error)

// MCPExecutorConfig 配置独立 MCP 代理执行器。
type MCPExecutorConfig struct {
	// DefaultTimeout 未指定超时时的默认调用超时，默认 30 秒。
	DefaultTimeout time.Duration
	// MaxResponseBytes 响应 JSON 最大字节数，默认 1MB。
	MaxResponseBytes int64
	// AllowPrivateNetwork 是否允许访问 RFC1918 内网 MCP 端点。
	AllowPrivateNetwork bool
	// ClientFactory 可选自定义客户端工厂；为空时使用默认安全 HTTPS 客户端。
	ClientFactory MCPClientFactory
}

// MCPExecutor 负责 /execute/mcp：实时查询 MCP 注册信息与加密凭据，核验端点指纹后安全调用目标工具。
type MCPExecutor struct {
	repo             biz.MCPCredentialRepository
	opener           biz.CredentialOpener
	defaultTimeout   time.Duration
	maxResponseBytes int64
	allowPrivate     bool
	clientFactory    MCPClientFactory
}

// NewMCPExecutor 构造高风险 MCP 代理执行器。
func NewMCPExecutor(repo biz.MCPCredentialRepository, opener biz.CredentialOpener, cfg MCPExecutorConfig) (*MCPExecutor, error) {
	if repo == nil || opener == nil {
		return nil, fmt.Errorf("%w: mcp repository and credential opener are required", sandbox.ErrInvalidConfig)
	}
	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = 1024 * 1024
	}
	factory := cfg.ClientFactory
	if factory == nil {
		factory = func(endpoint string, headers http.Header, callTimeout time.Duration, allowPrivate bool) (MCPCaller, error) {
			return mcp.NewClientWithHeaders(endpoint, headers, callTimeout, mcp.WithAllowPrivateEndpoints(allowPrivate))
		}
	}
	return &MCPExecutor{
		repo:             repo,
		opener:           opener,
		defaultTimeout:   timeout,
		maxResponseBytes: maxBytes,
		allowPrivate:     cfg.AllowPrivateNetwork,
		clientFactory:    factory,
	}, nil
}

// ExecuteMCP 校验目标身份与端点 SHA-256 指纹，解密凭据并执行指定的 MCP 原始工具。
func (e *MCPExecutor) ExecuteMCP(ctx context.Context, req sandbox.Request, idempotencyKey string) (sandbox.Response, error) {
	if e == nil {
		return sandbox.Response{}, fmt.Errorf("%w: %w: mcp executor is not configured", sandbox.ErrToolNotDispatched, sandbox.ErrSandboxUnavailable)
	}
	target := req.MCP
	if target == nil || target.UserID == uuid.Nil || target.ServerID == uuid.Nil || strings.TrimSpace(target.OriginalName) == "" {
		return sandbox.Response{}, fmt.Errorf("%w: incomplete mcp target", ErrTargetInvalid)
	}
	fingerprintBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(target.EndpointFingerprint)))
	if err != nil || len(fingerprintBytes) != sha256.Size {
		return sandbox.Response{}, fmt.Errorf("%w: endpoint_fingerprint must be a 64-char sha256 hex digest", ErrTargetInvalid)
	}
	if len(req.Arguments) > 0 && !json.Valid(req.Arguments) {
		return sandbox.Response{}, fmt.Errorf("%w: arguments must be valid JSON", ErrTargetInvalid)
	}

	live, credential, err := e.repo.GetMCPCredential(ctx, target.ServerID)
	if err != nil {
		if errors.Is(err, biz.ErrResourceNotFound) {
			return sandbox.Response{}, fmt.Errorf("%w: %v", ErrTargetNotFound, target.ServerID)
		}
		return sandbox.Response{}, fmt.Errorf("%w: %w: load mcp server: %v", sandbox.ErrToolNotDispatched, sandbox.ErrSandboxUnavailable, err)
	}
	if live.Status != "enabled" {
		return sandbox.Response{}, fmt.Errorf("%w: mcp server is disabled", ErrTargetForbidden)
	}

	expectedFingerprint, err := mcpEndpointFingerprint(live.Endpoint)
	if err != nil {
		return sandbox.Response{}, fmt.Errorf("%w: mcp endpoint is invalid", ErrTargetForbidden)
	}
	if subtle.ConstantTimeCompare([]byte(expectedFingerprint), []byte(strings.ToLower(strings.TrimSpace(target.EndpointFingerprint)))) != 1 {
		return sandbox.Response{}, fmt.Errorf("%w: endpoint fingerprint mismatch", ErrTargetForbidden)
	}

	secret := ""
	if live.AuthType != "none" && len(credential.Encrypted) > 0 {
		plaintext, err := e.opener.Open(credential.KeyVersion, credential.Encrypted)
		if err != nil {
			return sandbox.Response{}, fmt.Errorf("%w: %w: decrypt mcp credential failed", sandbox.ErrToolNotDispatched, sandbox.ErrSandboxUnavailable)
		}
		secret = string(plaintext)
		for index := range plaintext {
			plaintext[index] = 0
		}
	}
	headers := mcp.AuthHeaders(live.AuthType, secret)
	timeout := e.effectiveTimeout(req.TimeoutMS, live.ToolTimeouts, target.OriginalName)
	client, err := e.clientFactory(live.Endpoint, headers, timeout, e.allowPrivate)
	if err != nil {
		return sandbox.Response{}, fmt.Errorf("%w: %w: init mcp client: %v", sandbox.ErrToolNotDispatched, sandbox.ErrSandboxUnavailable, err)
	}
	defer client.CloseIdleConnections()

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	meta := map[string]any{"user_id": target.UserID.String()}
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		meta["idempotency_key"] = key
	}
	args := req.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	result, err := client.CallToolWithMeta(callCtx, target.OriginalName, args, meta)
	if err != nil {
		if errors.Is(err, mcp.ErrToolOutcomeUnknown) || errors.Is(err, context.DeadlineExceeded) {
			return sandbox.Response{}, fmt.Errorf("%w: %w: %v", sandbox.ErrToolOutcomeUnknown, sandbox.ErrSandboxUnavailable, err)
		}
		if errors.Is(err, mcp.ErrToolBusiness) || errors.Is(err, mcp.ErrRPC) {
			return sandbox.Response{ErrorCode: "tool_business_error", Message: "MCP 工具返回业务或参数错误"}, nil
		}
		return sandbox.Response{}, fmt.Errorf("%w: %w: mcp call failed: %v", sandbox.ErrToolNotDispatched, sandbox.ErrSandboxUnavailable, err)
	}

	payload := map[string]any{"content": result.Content, "is_error": result.IsError}
	if result.StructuredContent != nil {
		payload["structured_content"] = result.StructuredContent
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		// 工具已在远端 MCP 执行完毕，结果序列化失败必须按副作用未知进入对账。
		return sandbox.Response{}, fmt.Errorf("%w: %w: encode mcp output: %v", sandbox.ErrToolOutcomeUnknown, sandbox.ErrSandboxUnavailable, err)
	}
	if int64(len(encoded)) > e.maxResponseBytes {
		return sandbox.Response{}, fmt.Errorf("%w: %w", sandbox.ErrToolOutcomeUnknown, sandbox.ErrResponseTooLarge)
	}
	if result.IsError {
		return sandbox.Response{
			Output:    encoded,
			ErrorCode: "tool_business_error",
			Message:   "MCP 工具返回业务错误",
		}, nil
	}
	return sandbox.Response{Output: encoded}, nil
}

func (e *MCPExecutor) effectiveTimeout(requestedMS int64, toolTimeouts map[string]int, toolName string) time.Duration {
	timeout := e.defaultTimeout
	// 先确定性地选出最长匹配前缀，再与默认超时比较，彻底消除 Go map 随机遍历顺序带来的非确定性。
	longest := -1
	bestSeconds := 0
	for prefix, seconds := range toolTimeouts {
		if seconds <= 0 || !strings.HasPrefix(toolName, prefix) {
			continue
		}
		if len(prefix) > longest {
			longest = len(prefix)
			bestSeconds = seconds
		}
	}
	if bestSeconds > 0 {
		timeout = time.Duration(bestSeconds) * time.Second
	}
	if requestedMS > 0 {
		if requested := time.Duration(requestedMS) * time.Millisecond; requested > 0 && requested < timeout {
			timeout = requested
		}
	}
	return timeout
}

// mcpEndpointFingerprint 按与 pkg/mcp.NewClientWithHeaders 一致的规范化方式计算端点 SHA-256 指纹。
func mcpEndpointFingerprint(endpoint string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", mcp.ErrInvalidEndpoint
	}
	digest := sha256.Sum256([]byte(parsed.String()))
	return hex.EncodeToString(digest[:]), nil
}
