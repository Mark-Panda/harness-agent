package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// MCPStatus MCP 接入状态。
type MCPStatus string

const (
	// MCPEnabled MCP 可用，可被 Agent 绑定。
	MCPEnabled MCPStatus = "enabled"
	// MCPDisabled MCP 已停用。
	MCPDisabled MCPStatus = "disabled"
)

// MCPInput 是 MCP 创建/更新入参，Credentials 仅在写入路径短暂存在。
type MCPInput struct {
	// Name MCP 名称。
	Name string
	// Endpoint 远端地址。
	Endpoint string
	// AuthType 鉴权类型。
	AuthType string
	// Credentials 鉴权凭证明文，落库前必须加密。
	Credentials string
	// RiskLevel 风险等级。
	RiskLevel string
	// Status 启停状态。
	Status MCPStatus
	// ToolTimeouts 按原始工具名或前缀覆盖单次超时，单位秒；留空使用执行层默认超时。
	ToolTimeouts map[string]int
}

// MCPRepository 定义 MCP 持久化契约，凭证以密文保存。
type MCPRepository interface {
	// CreateMCP 创建 MCP 并写入审计事件。
	CreateMCP(ctx context.Context, actorID uuid.UUID, mcp MCP, credential *ProviderCredential, event OutboxEvent) (MCP, error)
	// UpdateMCP 更新 MCP；credential 为 nil 时保留原密文。
	UpdateMCP(ctx context.Context, actorID uuid.UUID, mcp MCP, credential *ProviderCredential, event OutboxEvent) (MCP, error)
	// DeleteMCP 删除 MCP。
	DeleteMCP(ctx context.Context, actorID, mcpID uuid.UUID, event OutboxEvent) error
	// GetMCP 按 ID 读取 MCP 元数据。
	GetMCP(ctx context.Context, mcpID uuid.UUID) (MCP, error)
	// ListMCPs 列出全部 MCP。
	ListMCPs(ctx context.Context) ([]MCP, error)
}

// MCPCredentialRepository 读取 MCP 鉴权凭证，仅供 Worker、连通性探测与显式授权查看使用。
// 密文不得进入事件、日志、HTTP/gRPC 响应或审计载荷；明文仅可由 RevealCredential 按需返回。
type MCPCredentialRepository interface {
	// GetMCPCredential 返回 MCP 元数据与加密凭证；none 鉴权时密文为空。
	GetMCPCredential(ctx context.Context, mcpID uuid.UUID) (MCP, ProviderCredential, error)
}

// MCPTool 是 MCP 服务暴露的单个工具摘要，用于管理台展示能力列表。
type MCPTool struct {
	// Name 原始工具名。
	Name string
	// Description 工具用途。
	Description string
	// InputSchema 参数 JSON Schema。
	InputSchema json.RawMessage
}

// MCPProber 抽象 MCP 连通性测试与工具发现，生产实现通过安全 HTTPS 客户端握手并调用 tools/list。
type MCPProber interface {
	// ListTools 初始化 MCP 会话并返回服务端工具列表。
	ListTools(ctx context.Context, endpoint, authType, secret string) ([]MCPTool, error)
}

// MCPInspection 是一次连通性探测结果，Message 已脱敏且可直接展示。
type MCPInspection struct {
	// OK 是否连通成功。
	OK bool
	// Message 成功或失败的简短说明。
	Message string
	// Tools 成功时返回的工具列表。
	Tools []MCPTool
}

// MCPService 实现 MCP 管理，强制 HTTPS、阻止内网与元数据地址，并加密凭证。
type MCPService struct {
	repo            MCPRepository
	cipher          CredentialCipher
	credentials     MCPCredentialRepository
	opener          CredentialOpener
	prober          MCPProber
	revealAudit     OutboxAppender
	invalidateCache func()
}

// WithCacheInvalidator 注入 MCP 客户端缓存失效回调，更新或删除 MCP 时立即清理旧连接与工具清单。
func (s *MCPService) WithCacheInvalidator(invalidate func()) *MCPService {
	s.invalidateCache = invalidate
	return s
}

// NewMCPService 构造 MCP 服务。
func NewMCPService(repo MCPRepository, cipher CredentialCipher) (*MCPService, error) {
	if repo == nil || cipher == nil {
		return nil, invalid("MCP repository and credential cipher are required")
	}
	return &MCPService{repo: repo, cipher: cipher}, nil
}

// WithProber 启用 MCP 连通性测试与工具列表查询能力。
func (s *MCPService) WithProber(credentials MCPCredentialRepository, opener CredentialOpener, prober MCPProber) *MCPService {
	s.credentials = credentials
	s.opener = opener
	s.prober = prober
	return s
}

// WithRevealAudit 启用显式凭据查看所需的审计写入。
func (s *MCPService) WithRevealAudit(audit OutboxAppender) *MCPService {
	s.revealAudit = audit
	return s
}

// RevealCredential 由管理员显式查看已保存鉴权凭据，并写入不含秘密的审计事件。
func (s *MCPService) RevealCredential(ctx context.Context, principal Principal, mcpID uuid.UUID) (RevealedCredential, error) {
	if err := RequireAdmin(principal); err != nil {
		return RevealedCredential{}, err
	}
	if s.credentials == nil || s.opener == nil || s.revealAudit == nil {
		return RevealedCredential{}, invalid("MCP credential reveal is not configured")
	}
	live, credential, err := s.credentials.GetMCPCredential(ctx, mcpID)
	if err != nil {
		return RevealedCredential{}, err
	}
	result := RevealedCredential{}
	if live.AuthType != "none" && len(credential.Encrypted) > 0 {
		plaintext, err := s.opener.Open(credential.KeyVersion, credential.Encrypted)
		if err != nil {
			return RevealedCredential{}, invalid("MCP credentials cannot be decrypted")
		}
		defer func() {
			for index := range plaintext {
				plaintext[index] = 0
			}
		}()
		result.Configured = len(plaintext) > 0
		result.Value = string(plaintext)
	}
	event := mutationEvent(principal.UserID, "mcp.credential.revealed", "mcp", mcpID)
	event.Payload["auth_type"] = live.AuthType
	if err := s.revealAudit.AppendOutboxEvent(ctx, event); err != nil {
		return RevealedCredential{}, err
	}
	return result, nil
}

// Create 创建 MCP，端点通过 SSRF 准入且凭证加密后落库。
func (s *MCPService) Create(ctx context.Context, principal Principal, input MCPInput) (MCP, error) {
	if err := RequireAdmin(principal); err != nil {
		return MCP{}, err
	}
	mcp, err := validateMCP(uuid.New(), input)
	if err != nil {
		return MCP{}, err
	}
	credential, err := s.sealCredential(input.AuthType, input.Credentials)
	if err != nil {
		return MCP{}, err
	}
	return s.repo.CreateMCP(ctx, principal.UserID, mcp, credential, mutationEvent(principal.UserID, "mcp.created", "mcp", mcp.ID))
}

// Update 更新 MCP；凭证为空时保留原密文。
func (s *MCPService) Update(ctx context.Context, principal Principal, mcpID uuid.UUID, input MCPInput) (MCP, error) {
	if err := RequireAdmin(principal); err != nil {
		return MCP{}, err
	}
	mcp, err := validateMCP(mcpID, input)
	if err != nil {
		return MCP{}, err
	}
	current, err := s.repo.GetMCP(ctx, mcpID)
	if err != nil {
		return MCP{}, err
	}
	var credential *ProviderCredential
	switch {
	case mcp.AuthType == "none":
		// 切回无鉴权模式时必须清空既有密文与密钥版本，防止后续再切回鉴权时旧密钥复活。
		mcp.KeyVersion = ""
	case input.Credentials != "":
		sealed, err := s.sealCredential(input.AuthType, input.Credentials)
		if err != nil {
			return MCP{}, err
		}
		credential = sealed
		mcp.KeyVersion = sealed.KeyVersion
	default:
		// 从 none 切换为需鉴权模式（或原记录无密钥）时必须提供新凭据。
		if current.AuthType == "none" || strings.TrimSpace(current.KeyVersion) == "" {
			return MCP{}, invalid("mcp credentials are required when authentication is enabled")
		}
		mcp.KeyVersion = current.KeyVersion
	}
	updated, err := s.repo.UpdateMCP(ctx, principal.UserID, mcp, credential, mutationEvent(principal.UserID, "mcp.updated", "mcp", mcp.ID))
	if err == nil && s.invalidateCache != nil {
		s.invalidateCache()
	}
	return updated, err
}

// Delete 删除 MCP。
func (s *MCPService) Delete(ctx context.Context, principal Principal, mcpID uuid.UUID) error {
	if err := RequireAdmin(principal); err != nil {
		return err
	}
	err := s.repo.DeleteMCP(ctx, principal.UserID, mcpID, mutationEvent(principal.UserID, "mcp.deleted", "mcp", mcpID))
	if err == nil && s.invalidateCache != nil {
		s.invalidateCache()
	}
	return err
}

// Get 读取 MCP 元数据，不返回凭证。
func (s *MCPService) Get(ctx context.Context, principal Principal, mcpID uuid.UUID) (MCP, error) {
	if err := RequireAdmin(principal); err != nil {
		return MCP{}, err
	}
	return s.repo.GetMCP(ctx, mcpID)
}

// List 列出全部 MCP。
func (s *MCPService) List(ctx context.Context, principal Principal) ([]MCP, error) {
	if err := RequireAdmin(principal); err != nil {
		return nil, err
	}
	return s.repo.ListMCPs(ctx)
}

// ListEnabled 列出已启用的平台 MCP，供登录用户在助手编排中选择（不含凭据与内网地址）。
func (s *MCPService) ListEnabled(ctx context.Context, principal Principal) ([]MCP, error) {
	if principal.UserID == uuid.Nil {
		return nil, ErrForbidden
	}
	all, err := s.repo.ListMCPs(ctx)
	if err != nil {
		return nil, err
	}
	enabled := make([]MCP, 0, len(all))
	for _, item := range all {
		if item.Status == string(MCPEnabled) {
			enabled = append(enabled, item)
		}
	}
	return enabled, nil
}

// Inspect 使用已保存的加密凭证初始化 MCP 会话并读取工具列表，用于连通性测试与能力展示。
func (s *MCPService) Inspect(ctx context.Context, principal Principal, mcpID uuid.UUID) (MCPInspection, error) {
	if err := RequireAdmin(principal); err != nil {
		return MCPInspection{}, err
	}
	if s.prober == nil || s.opener == nil || s.credentials == nil {
		return MCPInspection{}, fmt.Errorf("%w: MCP prober is not configured", ErrInvalidConfig)
	}
	live, credential, err := s.credentials.GetMCPCredential(ctx, mcpID)
	if err != nil {
		return MCPInspection{}, err
	}
	secret := ""
	if live.AuthType != "none" && len(credential.Encrypted) > 0 {
		plaintext, err := s.opener.Open(credential.KeyVersion, credential.Encrypted)
		if err != nil {
			return MCPInspection{OK: false, Message: "凭证无法解密，请重新填写鉴权信息。"}, nil
		}
		secret = string(plaintext)
		for index := range plaintext {
			plaintext[index] = 0
		}
	}
	tools, err := s.prober.ListTools(ctx, live.Endpoint, live.AuthType, secret)
	if err != nil {
		return MCPInspection{OK: false, Message: truncateError("连通失败："+err.Error(), 512)}, nil
	}
	return MCPInspection{OK: true, Message: fmt.Sprintf("连接成功，发现 %d 个工具。", len(tools)), Tools: tools}, nil
}

// sealCredential 仅在需要鉴权时加密凭证，none 类型必须留空。
func (s *MCPService) sealCredential(authType, secret string) (*ProviderCredential, error) {
	if authType == "none" {
		if secret != "" {
			return nil, invalid("MCP with auth type none must not carry credentials")
		}
		return nil, nil
	}
	if secret == "" || len(secret) > 4096 {
		return nil, invalid("MCP credentials must contain between 1 and 4096 bytes")
	}
	ciphertext, version, err := s.cipher.Seal([]byte(secret))
	if err != nil {
		return nil, err
	}
	return &ProviderCredential{Encrypted: ciphertext, KeyVersion: version}, nil
}

// validateMCP 校验名称、鉴权类型、风险等级与端点 SSRF 安全性。
func validateMCP(id uuid.UUID, input MCPInput) (MCP, error) {
	name := strings.TrimSpace(input.Name)
	if id == uuid.Nil || name == "" || len(name) > 128 {
		return MCP{}, invalid("MCP id and a name of at most 128 characters are required")
	}
	if input.AuthType != "none" && input.AuthType != "bearer" && input.AuthType != "oauth" && input.AuthType != "header" {
		return MCP{}, invalid("unsupported MCP auth type")
	}
	if input.RiskLevel != "low" && input.RiskLevel != "medium" && input.RiskLevel != "high" {
		return MCP{}, invalid("unsupported MCP risk level")
	}
	status := input.Status
	if status == "" {
		status = MCPEnabled
	}
	if status != MCPEnabled && status != MCPDisabled {
		return MCP{}, invalid("unsupported MCP status")
	}
	normalizedEndpoint, err := validateMCPSsrf(input.Endpoint)
	if err != nil {
		return MCP{}, err
	}
	timeouts, err := validateToolTimeouts(input.ToolTimeouts)
	if err != nil {
		return MCP{}, err
	}
	return MCP{
		ID: id, Name: name, Endpoint: normalizedEndpoint, AuthType: input.AuthType,
		RiskLevel: input.RiskLevel, Status: string(status), ToolTimeouts: timeouts,
	}, nil
}

// validateToolTimeouts 校验工具超时覆盖：键为工具名或前缀，值为 1～300 秒。
func validateToolTimeouts(values map[string]int) (map[string]int, error) {
	result := make(map[string]int, len(values))
	for name, seconds := range values {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || len(trimmed) > 128 || seconds < 1 || seconds > 300 {
			return nil, invalid("tool timeout overrides require a name and 1-300 seconds")
		}
		result[trimmed] = seconds
	}
	return result, nil
}

// validateMCPSsrf 只允许 HTTPS 公网端点，拒绝内网、回环、链路本地与元数据地址。
func validateMCPSsrf(raw string) (string, error) {
	endpoint, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.Fragment != "" {
		return "", invalid("MCP endpoint must be an HTTPS URL without credentials or fragment")
	}
	host := strings.TrimSuffix(strings.ToLower(endpoint.Hostname()), ".")
	if host == "" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return "", invalid("MCP endpoint host is not a public domain")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedPublicSSRFIP(ip) {
			return "", invalid("MCP endpoint must not target private or metadata addresses")
		}
	}
	return endpoint.String(), nil
}

var extraBlockedSSRFNets = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",     // RFC 1122 current network
		"100.64.0.0/10", // RFC 6598 CGNAT（含阿里云元数据 100.100.100.200）
		"192.0.0.0/24",  // RFC 6890 IETF protocol assignments
		"198.18.0.0/15", // RFC 2544 benchmarking
		"fd00:ec2::/32", // AWS IPv6 IMDS
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, raw := range cidrs {
		_, parsed, err := net.ParseCIDR(raw)
		if err == nil {
			nets = append(nets, parsed)
		}
	}
	return nets
}()

func isBlockedPublicSSRFIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
		return true
	}
	for _, network := range extraBlockedSSRFNets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
