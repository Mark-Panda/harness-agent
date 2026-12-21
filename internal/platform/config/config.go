package config

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

// MinGenerationContextTokens 是生成类模型与策略上下文下限的硬约束（1M Token）。
const MinGenerationContextTokens int64 = 1_000_000

type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar")
	}
	value, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", node.Value, err)
	}
	d.Duration = value
	return nil
}

// StringList 支持 YAML 列表或逗号分隔字符串（便于通过环境变量注入列表）。
type StringList []string

// UnmarshalYAML 解析 YAML 序列或逗号分隔标量并去除空白项。
func (s *StringList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		raw := strings.TrimSpace(node.Value)
		if raw == "" {
			*s = nil
			return nil
		}
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		*s = out
		return nil
	case yaml.SequenceNode:
		var items []string
		if err := node.Decode(&items); err != nil {
			return err
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		*s = out
		return nil
	default:
		return fmt.Errorf("string list must be a sequence or comma-separated scalar")
	}
}

type Config struct {
	Environment   string              `yaml:"environment"`
	Server        ServerConfig        `yaml:"server"`
	Data          DataConfig          `yaml:"data"`
	Agent         AgentConfig         `yaml:"agent"`
	Observability ObservabilityConfig `yaml:"observability"`
	Logging       LoggingConfig       `yaml:"logging"`
	Retention     RetentionConfig     `yaml:"retention"`
	Auth          AuthConfig          `yaml:"auth"`
	Credentials   CredentialsConfig   `yaml:"credentials"`
	Quotas        QuotasConfig        `yaml:"quotas"`
	Audit         AuditConfig         `yaml:"audit"`
	Feishu        FeishuConfig        `yaml:"feishu"`
}

// QuotasConfig 是用户级资源配额上限。
type QuotasConfig struct {
	// MaxAgentsPerUser 单用户 Agent 版本总数上限。
	MaxAgentsPerUser int `yaml:"max_agents_per_user"`
	// MaxSessionsPerUser 单用户会话总数上限。
	MaxSessionsPerUser int `yaml:"max_sessions_per_user"`
	// MaxUserSkillsPerUser 单用户自定义技能总数上限；零值默认 50。
	MaxUserSkillsPerUser int `yaml:"max_user_skills_per_user"`
	// MaxUserSkillBytesPerUser 单用户技能包总存储字节上限；零值默认 50 MiB。
	MaxUserSkillBytesPerUser int64 `yaml:"max_user_skill_bytes_per_user"`
}

type ServerConfig struct {
	HTTP            HTTPServerConfig `yaml:"http"`
	GRPC            GRPCServerConfig `yaml:"grpc"`
	ShutdownTimeout Duration         `yaml:"shutdown_timeout"`
	// CookieSecure 控制刷新令牌与 CSRF Cookie 是否带 Secure 标记；生产环境必须为 true。
	CookieSecure bool `yaml:"cookie_secure"`
	// SSE 控制流式连接的容量与慢消费者写入超时。
	SSE SSEConfig `yaml:"sse"`
	// APIRateLimit 控制全局、用户与 IP 三个维度的 API 限流。
	APIRateLimit APIRateLimitConfig `yaml:"api_rate_limit"`
	// TrustedProxies 是可信反向代理的 CIDR 列表；为空时只使用直连地址，忽略转发头。
	TrustedProxies []string `yaml:"trusted_proxies"`
	// MetricsToken 是 /metrics 的 Bearer 访问令牌；为空时保持匿名只读，
	// 由部署侧网络策略限制来源。配置后必须携带 Authorization: Bearer <token>。
	MetricsToken string `yaml:"metrics_token"`
}

// APIRateLimitConfig 是 API 多维限流配置，0 表示关闭该维度。
type APIRateLimitConfig struct {
	// GlobalPerMinute 全实例每分钟请求上限。
	GlobalPerMinute int `yaml:"global_per_minute"`
	// PerUserPerMinute 单用户每分钟请求上限。
	PerUserPerMinute int `yaml:"per_user_per_minute"`
	// PerIPPerMinute 单 IP 每分钟请求上限。
	PerIPPerMinute int `yaml:"per_ip_per_minute"`
}

// SSEConfig 是 SSE 连接保护配置。
type SSEConfig struct {
	// MaxConnections 单实例 SSE 连接上限，0 表示使用默认值。
	MaxConnections int `yaml:"max_connections"`
	// WriteTimeout 单次 SSE 写入超时，0 表示使用默认值。
	WriteTimeout Duration `yaml:"write_timeout"`
	// StreamTimeout 单条 SSE 事件流的最长持续时长，0 表示使用默认值。
	StreamTimeout Duration `yaml:"stream_timeout"`
}

// GRPCServerConfig 是 gRPC 监听配置。
type GRPCServerConfig struct {
	// Address gRPC 监听地址，如 0.0.0.0:9090。
	Address string `yaml:"addr"`
}

type HTTPServerConfig struct {
	Address string   `yaml:"addr"`
	Timeout Duration `yaml:"timeout"`
	// TLS 控制应用层 HTTPS；生产可在入口终止 TLS，但端到端链路必须加密。
	TLS HTTPTLSConfig `yaml:"tls"`
}

// HTTPTLSConfig 是应用层 TLS 配置；启用时证书与私钥必须同时提供。
type HTTPTLSConfig struct {
	// Enabled 是否直接由应用监听 HTTPS。
	Enabled bool `yaml:"enabled"`
	// CertFile 证书链文件。
	CertFile string `yaml:"cert_file"`
	// KeyFile 私钥文件。
	KeyFile string `yaml:"key_file"`
	// MinVersion 最低 TLS 版本，支持 1.2 或 1.3，默认 1.3。
	MinVersion string `yaml:"min_version"`
}

type DataConfig struct {
	Postgres PostgresConfig `yaml:"postgres"`
	Redis    RedisConfig    `yaml:"redis"`
}

type PostgresConfig struct {
	DSN          string `yaml:"dsn"`
	AuthDSN      string `yaml:"auth_dsn"`
	MaxOpenConns int    `yaml:"max_open_conns"`
}

type RedisConfig struct {
	Address  string `yaml:"addr"`
	Password string `yaml:"password"`
}

type AgentConfig struct {
	ModelRouting     ModelRoutingConfig     `yaml:"model_routing"`
	ExecutionRecords ExecutionRecordsConfig `yaml:"execution_records"`
	Worker           WorkerConfig           `yaml:"worker"`
	Budgets          BudgetsConfig          `yaml:"budgets"`
	Memory           MemoryConfig           `yaml:"memory"`
	Sandbox          SandboxConfig          `yaml:"sandbox"`
	Skills           SkillExecutionConfig   `yaml:"skills"`
	Tools            BuiltinToolsConfig     `yaml:"tools"`
}

// BuiltinToolsConfig 配置平台内置的 shell 与 HTTP 工具；默认关闭。
type BuiltinToolsConfig struct {
	// Shell shell_exec 工具配置。
	Shell BuiltinShellConfig `yaml:"shell"`
	// HTTP http_request 工具配置。
	HTTP BuiltinHTTPConfig `yaml:"http"`
	// Files 文件操作与代码检索工具配置。
	Files BuiltinFilesConfig `yaml:"files"`
}

// BuiltinFilesConfig 配置文件操作与代码检索工具的本机执行护栏。
type BuiltinFilesConfig struct {
	// Enabled 是否向模型暴露文件与检索工具。
	Enabled bool `yaml:"enabled"`
	// AllowLocalExecution 是否允许在本机进程访问文件；仅开发环境可开启。
	AllowLocalExecution bool `yaml:"allow_local_execution"`
	// Root 工具可访问的基础目录；运行时按用户 ID 派生子目录，为空时使用系统临时目录。
	Root string `yaml:"root"`
	// MaxReadBytes 单次读取的最大字节数，零值使用默认 256KB。
	MaxReadBytes int `yaml:"max_read_bytes"`
	// MaxWriteBytes 单次写入或编辑的最大字节数，零值使用默认 256KB。
	MaxWriteBytes int `yaml:"max_write_bytes"`
	// MaxResults 列表、匹配与搜索结果的最大条数，零值使用默认 200。
	MaxResults int `yaml:"max_results"`
}

// BuiltinShellConfig 配置 shell_exec 的本机执行护栏。
type BuiltinShellConfig struct {
	// Enabled 是否向模型暴露 shell_exec。
	Enabled bool `yaml:"enabled"`
	// AllowLocalExecution 是否允许在本机进程执行命令；仅开发环境可开启。
	AllowLocalExecution bool `yaml:"allow_local_execution"`
	// AllowUnsafeLocalExecution 显式确认本机 Shell 共享服务进程用户与密钥环境，仅供可信单用户开发环境。
	AllowUnsafeLocalExecution bool `yaml:"allow_unsafe_local_execution"`
	// Timeout 单次命令执行超时，零值使用默认 30 秒。
	Timeout Duration `yaml:"timeout"`
	// MaxOutputBytes 单次输出截断上限，零值使用默认 64KB。
	MaxOutputBytes int `yaml:"max_output_bytes"`
	// WorkDir 命令工作目录的基础路径；运行时按用户 ID 派生子目录，为空时使用系统临时目录。
	WorkDir string `yaml:"workdir"`
	// ShellPath 指定 Shell 解释器；为空时优先 bash，其次 sh。
	ShellPath string `yaml:"shell_path"`
}

// BuiltinHTTPConfig 配置 http_request 的本机执行护栏。
type BuiltinHTTPConfig struct {
	// Enabled 是否向模型暴露 http_request。
	Enabled bool `yaml:"enabled"`
	// AllowLocalExecution 是否允许在本机进程发起请求；仅开发环境可开启。
	AllowLocalExecution bool `yaml:"allow_local_execution"`
	// Timeout 单次请求超时，零值使用默认 30 秒。
	Timeout Duration `yaml:"timeout"`
	// MaxResponseBytes 响应正文保留上限，零值使用默认 1MB。
	MaxResponseBytes int64 `yaml:"max_response_bytes"`
	// MaxRedirects 最大重定向次数，零值使用默认 5。
	MaxRedirects int `yaml:"max_redirects"`
}

// SkillExecutionConfig 配置标准技能包脚本的本机执行护栏。
type SkillExecutionConfig struct {
	// EnableLocalExecution 是否允许在本机进程执行技能脚本；仅开发环境可开启。
	EnableLocalExecution bool `yaml:"enable_local_execution"`
	// Timeout 单次脚本执行超时，零值使用默认 30 秒。
	Timeout Duration `yaml:"timeout"`
	// MaxOutputBytes 单次脚本输出截断上限，零值使用默认 64KB。
	MaxOutputBytes int `yaml:"max_output_bytes"`
}

// SandboxProvider 定义沙箱后端实现类型。
const (
	// SandboxProviderHTTP 传统自托管 HTTP Sandbox Runner（默认，保持向后兼容）。
	SandboxProviderHTTP = "http"
	// SandboxProviderOpenSandbox 集成 OpenSandbox（Docker / K8s gVisor / Kata / Firecracker）。
	SandboxProviderOpenSandbox = "opensandbox"
)

// OpenSandboxConfig 配置 OpenSandbox Provider 连接与实例策略。
type OpenSandboxConfig struct {
	// Image 容器镜像 URI，默认 opensandbox/code-interpreter:v1.0.1。
	Image string `yaml:"image"`
	// WorkspaceDir 沙箱内工作目录，默认 /workspace。
	WorkspaceDir string `yaml:"workspace_dir"`
	// TTL 沙箱实例租期，默认 15m。
	TTL Duration `yaml:"ttl"`
	// ReadyTimeout 等待沙箱启动就绪超时，默认 30s。
	ReadyTimeout Duration `yaml:"ready_timeout"`
	// CPULimit 单个沙箱 CPU 上限，默认 "1"。
	CPULimit string `yaml:"cpu_limit"`
	// MemoryLimit 单个沙箱内存上限，默认 "512Mi"。
	MemoryLimit string `yaml:"memory_limit"`
	// UseServerProxy 是否经由 OpenSandbox Server 代理数据面。
	UseServerProxy bool `yaml:"use_server_proxy"`
	// EndpointHostRewrite 端点主机名重写（如 Docker 下 host.docker.internal）。
	EndpointHostRewrite map[string]string `yaml:"endpoint_host_rewrite"`
	// DefaultNetworkAction 出站默认策略：""（等价于 deny）、"deny" 或 "allow"；生产环境强制要求 "deny"。
	DefaultNetworkAction string `yaml:"default_network_action"`
	// EgressAllow 允许出站的域名/IP/CIDR 列表（default_network_action=deny 时生效）。
	EgressAllow StringList `yaml:"egress_allow"`
	// EgressDeny 拒绝出站的域名/IP/CIDR 列表（default_network_action=allow 时用于屏蔽内网与云元数据地址）。
	EgressDeny StringList `yaml:"egress_deny"`
	// MCPProxyEndpoint 可选高风险 MCP 代理 HTTP 端点（复用 /execute/mcp 契约）。
	MCPProxyEndpoint string `yaml:"mcp_proxy_endpoint"`
	// MCPProxyToken 高风险 MCP 代理认证令牌。
	MCPProxyToken string `yaml:"mcp_proxy_token"`
}

// SandboxRunnerServerConfig 配置仓库内置独立 sandbox-runner 服务（承接 /execute、/execute/mcp 与 /release）。
type SandboxRunnerServerConfig struct {
	// Address HTTP 监听地址，默认 0.0.0.0:8081。
	Address string `yaml:"addr"`
	// Token 入站 Bearer 认证令牌；启动 sandbox-runner 时必须提供。
	Token string `yaml:"token"`
	// TLS 可选 HTTPS 服务端证书配置。
	TLS HTTPTLSConfig `yaml:"tls"`
	// OpenSandboxEndpoint 可选后端 OpenSandbox Server 端点；配置后 /execute 与 /release 转发至 OpenSandbox。
	OpenSandboxEndpoint string `yaml:"opensandbox_endpoint"`
	// OpenSandboxAPIKey 后端 OpenSandbox API Key。
	OpenSandboxAPIKey string `yaml:"opensandbox_api_key"`
	// AllowInsecureBackend 是否允许明文 HTTP 连接后端 OpenSandbox。
	AllowInsecureBackend bool `yaml:"allow_insecure_backend"`
	// MCPAllowPrivateNetwork 是否允许 /execute/mcp 访问 RFC1918 内网 MCP 端点。
	MCPAllowPrivateNetwork bool `yaml:"mcp_allow_private_network"`
	// MaxRequestBytes 入站请求体上限，默认 16MB（需容纳技能包上传）。
	MaxRequestBytes int64 `yaml:"max_request_bytes"`
}

// SandboxConfig 配置高风险工具 Sandbox Runner。
type SandboxConfig struct {
	// Provider 沙箱后端类型：http（默认）或 opensandbox。
	Provider string `yaml:"provider"`
	// RequireForHighRisk 高风险工具必须在独立 Sandbox Runner 中执行。
	RequireForHighRisk bool `yaml:"require_for_high_risk"`
	// Endpoint Sandbox Runner / OpenSandbox Server HTTP 端点。
	Endpoint string `yaml:"endpoint"`
	// Token 出口认证令牌（http 为 Bearer Token；opensandbox 为 OPEN-SANDBOX-API-KEY）。
	Token string `yaml:"token"`
	// AllowInsecure 是否允许明文 HTTP，仅限内网调试。
	AllowInsecure bool `yaml:"allow_insecure"`
	// Timeout 单次调用超时。
	Timeout Duration `yaml:"timeout"`
	// MaxResponseBytes 响应最大字节数。
	MaxResponseBytes int64 `yaml:"max_response_bytes"`
	// SkillScripts 当 provider=http 时声明远端 Runner 支持 skill_script 与 /release 生命周期接口。
	SkillScripts bool `yaml:"skill_scripts"`
	// OpenSandbox 当 provider=opensandbox 时的详细配置。
	OpenSandbox OpenSandboxConfig `yaml:"opensandbox"`
	// Runner 仓库内置 sandbox-runner 独立服务端的启动配置。
	Runner SandboxRunnerServerConfig `yaml:"runner"`
}

// NormalizedProvider 返回规范化后的沙箱 Provider；缺省为 http。
func (c SandboxConfig) NormalizedProvider() string {
	provider := strings.ToLower(strings.TrimSpace(c.Provider))
	if provider == "" {
		return SandboxProviderHTTP
	}
	return provider
}

// MemoryConfig 是会话记忆缓存与摘要配置。
type MemoryConfig struct {
	// HotWindowMessages Redis 热窗口保留的最大消息数，零值使用默认 100。
	HotWindowMessages int `yaml:"hot_window_messages"`
	// HotWindowTTL 热窗口过期时间，零值使用默认 24 小时。
	HotWindowTTL Duration `yaml:"hot_window_ttl"`
	// Summary 异步滚动摘要配置。
	Summary SummaryConfig `yaml:"summary"`
	// Vector 长期记忆向量索引配置。
	Vector VectorConfig `yaml:"vector"`
	// Facts 结构化事实提取配置。
	Facts FactConfig `yaml:"facts"`
	// SkillSynthesis 每日对话技能自动提炼配置。
	SkillSynthesis SkillSynthesisConfig `yaml:"skill_synthesis"`
}

// FactConfig 是结构化事实提取与冲突策略配置。
type FactConfig struct {
	// Enabled 是否启用结构化事实提取。
	Enabled bool `yaml:"enabled"`
	// MinConfidence 候选写入的最低置信度。
	MinConfidence float64 `yaml:"min_confidence"`
	// CorrectionGuard 用户显式纠正后的覆盖保护阈值。
	CorrectionGuard float64 `yaml:"correction_guard"`
	// MaxFactsPerUser 单用户保留的生效事实上限。
	MaxFactsPerUser int `yaml:"max_facts_per_user"`
	// RecentMessages 触发时最多检查的最近消息数。
	RecentMessages int `yaml:"recent_messages"`
	// MinMessages 触发提取所需的最少消息数。
	MinMessages int `yaml:"min_messages"`
	// MaxFacts 单次提取的最大事实数。
	MaxFacts int `yaml:"max_facts"`
	// MaxMessageBytes 单条消息进入提示的最大字节数。
	MaxMessageBytes int `yaml:"max_message_bytes"`
	// MaxOutputTokens 事实 JSON 输出上限。
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// Temperature 采样温度。
	Temperature float64 `yaml:"temperature"`
	// RequestTimeout 单次事实提取调用超时。
	RequestTimeout Duration `yaml:"request_timeout"`
	// Concurrency 单实例并发事实提取任务数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无事实任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 事实任务租约时长。
	Lease Duration `yaml:"lease"`
	// Heartbeat 事实任务租约续约间隔。
	Heartbeat Duration `yaml:"heartbeat"`
}

// SkillSynthesisConfig 是每日对话技能自动提炼配置。
type SkillSynthesisConfig struct {
	// Enabled 是否启用每日技能提炼的平台总开关。
	Enabled bool `yaml:"enabled"`
	// DefaultModelPolicyID 平台默认提炼策略；用户未配置策略时使用。
	DefaultModelPolicyID string `yaml:"default_model_policy_id"`
	// DefaultModelPolicyVersion 默认策略版本，必须与策略 ID 成对配置。
	DefaultModelPolicyVersion int `yaml:"default_model_policy_version"`
	// Interval 维护循环轮询间隔，零值默认 24 小时。
	Interval Duration `yaml:"interval"`
	// LookbackHours 回看对话的小时数，零值默认 24。
	LookbackHours int `yaml:"lookback_hours"`
	// MinConfidence LLM 判定置信度阈值，低于此值不创建技能。
	MinConfidence float64 `yaml:"min_confidence"`
	// MaxSkillsPerUserPerDay 单用户每日最多生成的技能数。
	MaxSkillsPerUserPerDay int `yaml:"max_skills_per_user_per_day"`
	// MaxSessionsPerUser 单次提炼最多扫描的会话数。
	MaxSessionsPerUser int `yaml:"max_sessions_per_user"`
	// MaxMessagesPerSession 单会话最多纳入的消息数。
	MaxMessagesPerSession int `yaml:"max_messages_per_session"`
	// MaxMessageBytes 单条消息进入提示的最大字节数。
	MaxMessageBytes int `yaml:"max_message_bytes"`
	// MaxOutputTokens 技能 JSON 输出上限。
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// Temperature 采样温度。
	Temperature float64 `yaml:"temperature"`
	// RequestTimeout 单次模型调用超时。
	RequestTimeout Duration `yaml:"request_timeout"`
	// Concurrency 单实例并发提炼任务数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 任务租约时长。
	Lease Duration `yaml:"lease"`
	// Heartbeat 续约间隔。
	Heartbeat Duration `yaml:"heartbeat"`
}

// VectorConfig 是长期记忆 embedding 与索引维护配置。
type VectorConfig struct {
	// Enabled 是否启用长期记忆向量索引与检索。
	Enabled bool `yaml:"enabled"`
	// RetrieverTopK 向量检索候选数。
	RetrieverTopK int `yaml:"retriever_top_k"`
	// MMRTop MMR 最终返回数量。
	MMRTop int `yaml:"mmr_top"`
	// MMRLambda MMR 相关性权重。
	MMRLambda float64 `yaml:"mmr_lambda"`
	// MinSimilarity 最低余弦相似度。
	MinSimilarity float64 `yaml:"min_similarity"`
	// RerankEnabled 向量召回后是否使用启用的 rerank 模型重新排序；失败时自动降级。
	RerankEnabled bool `yaml:"rerank_enabled"`
	// EmbeddingTimeout 单次 embedding 调用超时。
	EmbeddingTimeout Duration `yaml:"embedding_timeout"`
	// RecentMessages 消息写入触发时最多检查的最近消息数。
	RecentMessages int `yaml:"recent_messages"`
	// BatchSize 单次 embedding 请求的最大文本数。
	BatchSize int `yaml:"batch_size"`
	// Concurrency 单实例并发向量化任务数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无向量化任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 向量化任务租约时长。
	Lease Duration `yaml:"lease"`
	// Heartbeat 向量化任务租约续约间隔。
	Heartbeat Duration `yaml:"heartbeat"`
	// MaintenanceEnabled 是否启用后台索引维护与回填。
	MaintenanceEnabled bool `yaml:"maintenance_enabled"`
	// MaintenanceInterval 后台维护轮询间隔。
	MaintenanceInterval Duration `yaml:"maintenance_interval"`
	// CoverageThreshold staging 索引切换为 active 的最低覆盖比例。
	CoverageThreshold float64 `yaml:"coverage_threshold"`
	// BackfillBatch 单次回填扫描的最大消息数。
	BackfillBatch int `yaml:"backfill_batch"`
}

// SummaryConfig 是异步滚动摘要任务配置。
type SummaryConfig struct {
	// Enabled 是否启用异步摘要任务与摘要规划。
	Enabled bool `yaml:"enabled"`
	// TriggerMessages 会话消息总数达到该值后触发摘要。
	TriggerMessages int `yaml:"trigger_messages"`
	// KeepRecent 始终保留在最近窗口、不进入摘要的消息条数。
	KeepRecent int `yaml:"keep_recent"`
	// MaxSourceMessages 单个摘要任务最多包含的新增消息数。
	MaxSourceMessages int `yaml:"max_source_messages"`
	// MaxInputBytes 单次摘要模型调用输入分块上限，超过后自动分块归并。
	MaxInputBytes int `yaml:"max_input_bytes"`
	// MaxMessageBytes 单条消息纳入摘要的最大字节数。
	MaxMessageBytes int `yaml:"max_message_bytes"`
	// MaxOutputTokens 摘要输出 Token 上限。
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// MaxSummaryBytes 单份摘要落库最大字节数。
	MaxSummaryBytes int `yaml:"max_summary_bytes"`
	// Temperature 摘要采样温度。
	Temperature float64 `yaml:"temperature"`
	// RequestTimeout 单次摘要模型调用超时。
	RequestTimeout Duration `yaml:"request_timeout"`
	// Concurrency 单实例并发摘要任务数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无摘要任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 摘要任务租约时长。
	Lease Duration `yaml:"lease"`
	// Heartbeat 摘要任务租约续约间隔。
	Heartbeat Duration `yaml:"heartbeat"`
	// MaintenanceInterval 摘要补建扫描间隔；为零时使用 1 分钟。
	MaintenanceInterval Duration `yaml:"maintenance_interval"`
}

// BudgetsConfig 是用户、Agent 与供应商的每日预算上限；零值表示该维度不限制。
type BudgetsConfig struct {
	// UserDailyTokens 单用户每日 Token 上限。
	UserDailyTokens int64 `yaml:"user_daily_tokens"`
	// UserDailyCost 单用户每日费用上限。
	UserDailyCost float64 `yaml:"user_daily_cost"`
	// AgentDailyTokens 单 Agent 每日 Token 上限。
	AgentDailyTokens int64 `yaml:"agent_daily_tokens"`
	// AgentDailyCost 单 Agent 每日费用上限。
	AgentDailyCost float64 `yaml:"agent_daily_cost"`
	// ProviderDailyTokens 单供应商每日 Token 上限。
	ProviderDailyTokens int64 `yaml:"provider_daily_tokens"`
	// ProviderDailyCost 单供应商每日费用上限。
	ProviderDailyCost float64 `yaml:"provider_daily_cost"`
	// AlertThreshold 告警阈值占上限比例，取值 (0,1]。
	AlertThreshold float64 `yaml:"alert_threshold"`
}

// WorkerConfig 是 Run 执行 Worker 的进程配置。
type WorkerConfig struct {
	// Enabled 是否在当前进程启动执行 Worker。
	Enabled bool `yaml:"enabled"`
	// WorkerID 实例标识；为空时启动时自动生成，多副本部署必须唯一。
	WorkerID string `yaml:"worker_id"`
	// Concurrency 单实例并发执行 Run 数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 任务与 Run 的执行租约时长。
	Lease Duration `yaml:"lease"`
	// Heartbeat 租约续约间隔，必须小于 Lease。
	Heartbeat Duration `yaml:"heartbeat"`
	// CancelPoll 取消状态轮询间隔。
	CancelPoll Duration `yaml:"cancel_poll"`
	// RequestTimeout 单次模型 HTTP 调用超时。
	RequestTimeout Duration `yaml:"request_timeout"`
	// MaxOutputTokens 单次调用输出上限，零表示使用模型上限。
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// BackoffBase 可重试错误的基础退避时长。
	BackoffBase Duration `yaml:"backoff_base"`
	// MaxBackoff 指数退避上限。
	MaxBackoff Duration `yaml:"max_backoff"`
	// MaxRetryAfter 可接受的供应商 Retry-After 上限。
	MaxRetryAfter Duration `yaml:"max_retry_after"`
	// Temperature 采样温度。
	Temperature float64 `yaml:"temperature"`
	// ReactMaxSteps 单次 ReAct Run 允许的最大模型步数；零值使用执行层默认 12，建议不超过总尝试预算。
	ReactMaxSteps int `yaml:"react_max_steps"`
	// RunDeadline 单次 Run 的总时长上限；零值使用默认 5 分钟。
	RunDeadline Duration `yaml:"run_deadline"`
	// ReactMaxTotalTokens 单次 ReAct Run 输入加输出的 Token 上限；零值使用默认 2,000,000。
	ReactMaxTotalTokens int `yaml:"react_max_total_tokens"`
	// ReactMaxCost 单次 ReAct Run 的估算费用上限；零值使用默认 5。
	ReactMaxCost float64 `yaml:"react_max_cost"`
	// MCPTimeout 单次 MCP 工具发现或调用的超时。
	MCPTimeout Duration `yaml:"mcp_timeout"`
	// AllowPrivateMCPEndpoints 允许连接管理员登记的内网 MCP 端点；回环与元数据地址始终拒绝。
	AllowPrivateMCPEndpoints bool `yaml:"allow_private_mcp_endpoints"`
	// ApprovalPoll 等待人工审批时的任务轮询间隔。
	ApprovalPoll Duration `yaml:"approval_poll"`
	// GlobalConcurrency 跨副本全局 Run 并发上限。
	GlobalConcurrency int `yaml:"global_concurrency"`
	// PerUserConcurrency 单用户 Run 并发上限。
	PerUserConcurrency int `yaml:"per_user_concurrency"`
	// PerProviderConcurrency 单供应商模型调用并发上限。
	PerProviderConcurrency int `yaml:"per_provider_concurrency"`
	// ConcurrencyLease 并发槽位租约，超时后自动回收崩溃实例占用的槽位。
	ConcurrencyLease Duration `yaml:"concurrency_lease"`
	// LongRunning 长程任务档位（execution_profile=long_running）独立执行预算。
	LongRunning LongRunningWorkerConfig `yaml:"long_running"`
	// Compaction Run 执行中途自动上下文压缩配置。
	Compaction InRunCompactionConfig `yaml:"compaction"`
	// StallGuard 长程任务停滞检测与反思熔断配置。
	StallGuard StallGuardConfig `yaml:"stall_guard"`
}

// LongRunningWorkerConfig 定义 long_running 档位的独立预算与并发舱壁。
type LongRunningWorkerConfig struct {
	Enabled             bool     `yaml:"enabled"`
	AdminOnly           bool     `yaml:"admin_only"`
	RunDeadline         Duration `yaml:"run_deadline"`
	ReactMaxSteps       int      `yaml:"react_max_steps"`
	MaxAttemptsPerRun   int      `yaml:"max_attempts_per_run"`
	ReactMaxTotalTokens int      `yaml:"react_max_total_tokens"`
	ReactMaxCost        float64  `yaml:"react_max_cost"`
	GlobalConcurrency   int      `yaml:"global_concurrency"`
	PerUserConcurrency  int      `yaml:"per_user_concurrency"`
}

// InRunCompactionConfig 定义 Run 执行中途的 L2 语义压缩参数。
type InRunCompactionConfig struct {
	Enabled              bool     `yaml:"enabled"`
	ThresholdRatio       float64  `yaml:"threshold_ratio"`
	KeepRecentMessages   int      `yaml:"keep_recent_messages"`
	MaxOutputTokens      int      `yaml:"max_output_tokens"`
	RequestTimeout       Duration `yaml:"request_timeout"`
	MaxCompactionsPerRun int      `yaml:"max_compactions_per_run"`
}

// StallGuardConfig 定义连续无进展检测与反思熔断参数。
type StallGuardConfig struct {
	Enabled   bool `yaml:"enabled"`
	WarnSteps int  `yaml:"warn_steps"`
	StopSteps int  `yaml:"stop_steps"`
}

type ModelRoutingConfig struct {
	MinContextTokens    int64                `yaml:"min_context_tokens"`
	MaxPromptTokens     int64                `yaml:"max_prompt_tokens"`
	ReserveOutputTokens int64                `yaml:"reserve_output_tokens"`
	SafetyMarginTokens  int64                `yaml:"safety_margin_tokens"`
	MaxAttemptsPerModel int                  `yaml:"max_attempts_per_model"`
	MaxAttemptsPerRun   int                  `yaml:"max_attempts_per_run"`
	MaxSwitchesPerRun   int                  `yaml:"max_switches_per_run"`
	CircuitBreaker      CircuitBreakerConfig `yaml:"circuit_breaker"`
}

type CircuitBreakerConfig struct {
	FailureThreshold int      `yaml:"failure_threshold"`
	Window           Duration `yaml:"window"`
	OpenFor          Duration `yaml:"open_for"`
}

type ExecutionRecordsConfig struct {
	DefaultCaptureMode    string `yaml:"default_capture_mode"`
	MaxInlinePayloadBytes int64  `yaml:"max_inline_payload_bytes"`
	RetainPartialResponse bool   `yaml:"retain_partial_response"`
}

type ObservabilityConfig struct {
	IncludeExecutionPayloads bool          `yaml:"include_execution_payloads"`
	Tracing                  TracingConfig `yaml:"tracing"`
}

// TracingConfig 配置 OpenTelemetry SDK 链路追踪与 OTLP 导出。
type TracingConfig struct {
	ServiceName  string  `yaml:"service_name"`
	OTLPEndpoint string  `yaml:"otlp_endpoint"`
	Insecure     bool    `yaml:"insecure"`
	SampleRatio  float64 `yaml:"sample_ratio"`
}

// LoggingConfig 配置结构化日志级别与输出格式；保留期由部署侧日志采集与轮转统一管理。
type LoggingConfig struct {
	// Level 日志级别：debug/info/warn/error，空值默认 info。
	Level string `yaml:"level"`
	// Format 输出格式：json/text，空值默认 json。
	Format string `yaml:"format"`
}

// RetentionConfig 配置执行载荷与审计数据的保留期；清理由受控保留任务执行。
type RetentionConfig struct {
	// ExecutionRecords 执行载荷保留期，超过后删除脱敏载荷但保留 Run/步骤元数据。
	ExecutionRecords Duration `yaml:"execution_records"`
	// AuditLogs 审计日志与检查点保留期，删除需要数据库保留期特权。
	AuditLogs Duration `yaml:"audit_logs"`
	// FeishuEvents 飞书原始事件回执保留期，用于限制重放载荷中的正文驻留时间。
	FeishuEvents Duration `yaml:"feishu_events"`
}

type AuthConfig struct {
	JWTIssuer           string               `yaml:"jwt_issuer"`
	JWTSigningKeyID     string               `yaml:"jwt_signing_key_id"`
	JWTSigningKeySecret string               `yaml:"jwt_signing_key_secret"`
	JWTVerificationKeys []JWTVerificationKey `yaml:"jwt_verification_keys"`
	RefreshTokenPepper  string               `yaml:"refresh_token_pepper"`
	// RegistrationEnabled 是否允许开放注册；关闭时由管理员邀请创建用户。
	RegistrationEnabled bool                 `yaml:"registration_enabled"`
	LoginRateLimit      RateLimitConfig      `yaml:"login_rate_limit"`
	BootstrapAdmin      BootstrapAdminConfig `yaml:"bootstrap_admin"`
}

const (
	// DefaultBootstrapAdminUsername 是开发环境默认内置超管用户名。
	DefaultBootstrapAdminUsername = "admin"
	// DefaultBootstrapAdminPassword 是开发环境默认内置超管初始密码（生产环境禁止使用）。
	DefaultBootstrapAdminPassword = "HarnessAdmin!2026"
)

// BootstrapAdminConfig 控制启动时自动引导默认内置超管账号（幂等，不覆盖既有账号）。
type BootstrapAdminConfig struct {
	// Enabled 是否在服务启动时自动确保内置超管存在。
	Enabled bool `yaml:"enabled"`
	// Username 初始超管用户名；开发环境留空时默认为 admin。
	Username string `yaml:"username"`
	// Password 初始超管密码；开发环境留空时使用开发默认值，非开发环境必须显式注入。
	Password string `yaml:"password"`
}

// Resolved 返回按运行环境补齐后的引导账号凭据；未启用时返回 ok=false。
func (b BootstrapAdminConfig) Resolved(environment string) (username, password string, ok bool) {
	if !b.Enabled {
		return "", "", false
	}
	username = strings.TrimSpace(b.Username)
	password = strings.TrimSpace(b.Password)
	if environment == "development" {
		if username == "" {
			username = DefaultBootstrapAdminUsername
		}
		if password == "" {
			password = DefaultBootstrapAdminPassword
		}
	}
	return username, password, true
}

type CredentialsConfig struct {
	ActiveKeyID     string          `yaml:"active_key_id"`
	ActiveKeySecret string          `yaml:"active_key_secret"`
	PreviousKeys    []CredentialKey `yaml:"previous_keys"`
}

type CredentialKey struct {
	ID     string `yaml:"id"`
	Secret string `yaml:"secret"`
}

type RateLimitConfig struct {
	MaxAttempts int      `yaml:"max_attempts"`
	Window      Duration `yaml:"window"`
}

type JWTVerificationKey struct {
	ID     string `yaml:"id"`
	Secret string `yaml:"secret"`
}

type AuditConfig struct {
	SynchronousCriticalWrites bool   `yaml:"synchronous_critical_writes"`
	HashChainEnabled          bool   `yaml:"hash_chain_enabled"`
	PseudonymKey              string `yaml:"pseudonym_key"`
}

// FeishuConfig 是飞书集成配置；未启用时仅校验群聊策略，不影响本地开发。
type FeishuConfig struct {
	// Enabled 是否启用飞书事件接入与 Worker。
	Enabled bool `yaml:"enabled"`
	// EventMode 事件接收方式：webhook 或 long_connection。
	EventMode string `yaml:"event_mode"`
	// AppID 飞书应用 App ID。
	AppID string `yaml:"app_id"`
	// AppSecret 飞书应用 App Secret，必须由环境变量注入。
	AppSecret string `yaml:"app_secret"`
	// LoginRedirectURL 网页飞书登录回调地址；为空时不开放网页飞书登录。
	LoginRedirectURL string `yaml:"login_redirect_url"`
	// VerificationToken 事件订阅 Verification Token。
	VerificationToken string `yaml:"verification_token"`
	// EncryptKeys 事件加密密钥列表，第一个为当前密钥，其余为轮换期历史密钥。
	EncryptKeys []FeishuEncryptKey `yaml:"encrypt_keys"`
	// EventWindow 允许的事件时间戳重放窗口。
	EventWindow Duration `yaml:"event_window"`
	// MaxBodyBytes 单次回调请求体上限。
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	// BotOpenID 机器人 open_id，用于精确判断群聊是否被 @。
	BotOpenID string `yaml:"bot_open_id"`
	// BotName 机器人显示名，open_id 未配置时的后备 @ 判断。
	BotName string `yaml:"bot_name"`
	// DefaultAgentID 飞书事件默认使用的已发布 Agent。
	DefaultAgentID string `yaml:"default_agent_id"`
	// DefaultAgentVersion 默认 Agent 版本号。
	DefaultAgentVersion int `yaml:"default_agent_version"`
	// Mode 默认编排模式：目前仅支持 react。
	Mode string `yaml:"mode"`
	// Worker 事件消费 Worker 配置。
	Worker FeishuWorkerConfig `yaml:"worker"`
	// Reply 外发回复 Worker 配置。
	Reply FeishuReplyConfig `yaml:"reply"`
	// Group 群聊话题与回复策略。
	Group FeishuGroupConfig `yaml:"group"`
}

// 飞书事件接收方式。
const (
	// FeishuEventModeWebhook 由飞书回调到公网 HTTPS 地址。
	FeishuEventModeWebhook = "webhook"
	// FeishuEventModeLongConnection 由服务主动与飞书建立长连接接收事件。
	FeishuEventModeLongConnection = "long_connection"
)

// NormalizedEventMode 返回规范化后的事件接收方式；未配置时按 webhook 处理。
func (c FeishuConfig) NormalizedEventMode() string {
	mode := strings.TrimSpace(strings.ToLower(c.EventMode))
	if mode == "" {
		return FeishuEventModeWebhook
	}
	return mode
}

// FeishuEncryptKey 是飞书事件加密密钥版本。
type FeishuEncryptKey struct {
	// ID 密钥版本标识，用于轮换与排查。
	ID string `yaml:"id"`
	// Secret 控制台配置的 Encrypt Key 原文。
	Secret string `yaml:"secret"`
}

// FeishuWorkerConfig 是事件消费 Worker 的并发与轮询配置。
type FeishuWorkerConfig struct {
	// Concurrency 单实例并发消费数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 任务租约时长。
	Lease Duration `yaml:"lease"`
}

// FeishuReplyConfig 是外发回复 Worker 的投递与降级配置。
type FeishuReplyConfig struct {
	// Concurrency 并发投递数。
	Concurrency int `yaml:"concurrency"`
	// PollInterval 无任务时的轮询间隔。
	PollInterval Duration `yaml:"poll_interval"`
	// Lease 外发记录租约时长。
	Lease Duration `yaml:"lease"`
	// PollRunInterval Run 未结束时再次检查的间隔。
	PollRunInterval Duration `yaml:"poll_run_interval"`
	// RunWaitTimeout Run 长时间未完成时的降级阈值。
	RunWaitTimeout Duration `yaml:"run_wait_timeout"`
	// MaxTextBytes 单条回复文本上限，按 UTF-8 边界截断。
	MaxTextBytes int `yaml:"max_text_bytes"`
	// CardUpdateInterval 同一卡片两次增量更新的最小间隔，避免放大飞书限流。
	CardUpdateInterval Duration `yaml:"card_update_interval"`
	// MaxConcurrentPerChat 单个飞书会话的并发投递上限。
	MaxConcurrentPerChat int `yaml:"max_concurrent_per_chat"`
	// MaxConcurrentPerUser 单个用户的并发投递上限。
	MaxConcurrentPerUser int `yaml:"max_concurrent_per_user"`
}

type FeishuGroupConfig struct {
	RequireTopic           bool                     `yaml:"require_topic"`
	AutoReplyInBoundTopic  bool                     `yaml:"auto_reply_in_bound_topic"`
	AllowRootReplyFallback bool                     `yaml:"allow_root_reply_fallback"`
	SharedChats            []FeishuSharedChatConfig `yaml:"shared_chats"`
}

type FeishuSharedChatConfig struct {
	AppID     string `yaml:"app_id"`
	TenantKey string `yaml:"tenant_key"`
	ChatID    string `yaml:"chat_id"`
	PolicyID  string `yaml:"model_policy_id"`
}

func LoadEnvironment(environment string) (*Config, error) {
	if environment == "" {
		environment = "dev"
	}
	basePath := "configs/config.yaml"
	overlayPath := fmt.Sprintf("configs/config.%s.yaml", environment)
	if _, err := os.Stat(overlayPath); err == nil {
		return Load(basePath, overlayPath)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect config overlay: %w", err)
	}
	return Load(basePath)
}

func Load(basePath string, overlayPaths ...string) (*Config, error) {
	var cfg Config
	for _, path := range append([]string{basePath}, overlayPaths...) {
		raw, err := os.ReadFile(path) // #nosec G304 -- 配置文件路径由启动参数与固定 overlay 决定
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		decoder := yaml.NewDecoder(bytes.NewReader([]byte(os.ExpandEnv(string(raw)))))
		decoder.KnownFields(true)
		if err := decoder.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("decode config %s: %w", path, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	return &cfg, nil
}

func (c Config) Validate() error {
	switch c.Environment {
	case "development", "staging", "production":
	default:
		return fmt.Errorf("unsupported environment %q", c.Environment)
	}
	if strings.TrimSpace(c.Server.HTTP.Address) == "" {
		return fmt.Errorf("server.http.addr is required")
	}
	if strings.TrimSpace(c.Server.GRPC.Address) == "" {
		return fmt.Errorf("server.grpc.addr is required")
	}
	if c.Server.HTTP.Timeout.Duration <= 0 || c.Server.ShutdownTimeout.Duration <= 0 {
		return fmt.Errorf("server timeouts must be positive")
	}
	// 纯空白令牌会让 /metrics 意外保持匿名，必须在启动时拒绝。
	if c.Server.MetricsToken != "" && strings.TrimSpace(c.Server.MetricsToken) == "" {
		return fmt.Errorf("server.metrics_token must not be blank")
	}
	if c.Server.HTTP.TLS.Enabled {
		if strings.TrimSpace(c.Server.HTTP.TLS.CertFile) == "" || strings.TrimSpace(c.Server.HTTP.TLS.KeyFile) == "" {
			return fmt.Errorf("server.http.tls.cert_file and key_file are required when TLS is enabled")
		}
		switch c.Server.HTTP.TLS.MinVersion {
		case "", "1.2", "1.3":
		default:
			return fmt.Errorf("server.http.tls.min_version must be 1.2 or 1.3")
		}
	}
	if c.Data.Postgres.MaxOpenConns <= 0 {
		return fmt.Errorf("data.postgres.max_open_conns must be positive")
	}
	routing := c.Agent.ModelRouting
	if routing.MinContextTokens < MinGenerationContextTokens {
		return fmt.Errorf("agent.model_routing.min_context_tokens must be at least %d", MinGenerationContextTokens)
	}
	if routing.MaxPromptTokens <= 0 || routing.ReserveOutputTokens <= 0 || routing.SafetyMarginTokens <= 0 {
		return fmt.Errorf("model token budgets must be positive")
	}
	if routing.MaxPromptTokens+routing.ReserveOutputTokens+routing.SafetyMarginTokens > routing.MinContextTokens {
		return fmt.Errorf("prompt, output and safety budgets exceed the minimum model context")
	}
	if routing.MaxAttemptsPerModel <= 0 || routing.MaxAttemptsPerRun < routing.MaxAttemptsPerModel {
		return fmt.Errorf("invalid model attempt limits")
	}
	if routing.MaxSwitchesPerRun < 0 || routing.MaxSwitchesPerRun >= routing.MaxAttemptsPerRun {
		return fmt.Errorf("invalid model switch limit")
	}
	if routing.CircuitBreaker.FailureThreshold <= 0 || routing.CircuitBreaker.Window.Duration <= 0 || routing.CircuitBreaker.OpenFor.Duration <= 0 {
		return fmt.Errorf("circuit breaker thresholds and durations must be positive")
	}
	// 本机脚本执行违反多租户隔离基线：生产与预发必须保持关闭，仅开发环境允许。
	if c.Agent.Skills.EnableLocalExecution && c.Environment != "development" {
		return fmt.Errorf("agent.skills.enable_local_execution is only allowed in development")
	}
	if c.Agent.Skills.EnableLocalExecution && c.Agent.Skills.MaxOutputBytes < 0 {
		return fmt.Errorf("agent.skills.max_output_bytes must not be negative")
	}
	// 内置 shell/HTTP 工具属于高风险能力：本机执行仅限开发环境；
	// 非开发环境必须由强制 Sandbox Runner 承接，二者都没有时拒绝启动。
	if tools := c.Agent.Tools; tools.Shell.Enabled {
		if tools.Shell.AllowLocalExecution && !tools.Shell.AllowUnsafeLocalExecution {
			return fmt.Errorf("agent.tools.shell.allow_local_execution requires allow_unsafe_local_execution")
		}
		if (tools.Shell.AllowLocalExecution || tools.Shell.AllowUnsafeLocalExecution) && c.Environment != "development" {
			return fmt.Errorf("agent.tools.shell local execution is only allowed in development")
		}
		if !tools.Shell.AllowLocalExecution && !c.Agent.Sandbox.RequireForHighRisk {
			return fmt.Errorf("agent.tools.shell requires local execution or an enforced sandbox runner")
		}
		if tools.Shell.Timeout.Duration <= 0 || tools.Shell.MaxOutputBytes <= 0 {
			return fmt.Errorf("agent.tools.shell timeout and max_output_bytes must be positive")
		}
		// Sandbox 客户端自身有整体调用超时；工具超时超过它会被静默截断。
		if !tools.Shell.AllowLocalExecution && c.Agent.Sandbox.RequireForHighRisk &&
			c.Agent.Sandbox.Timeout.Duration > 0 && tools.Shell.Timeout.Duration > c.Agent.Sandbox.Timeout.Duration {
			return fmt.Errorf("agent.tools.shell.timeout must not exceed agent.sandbox.timeout")
		}
	}
	if tools := c.Agent.Tools; tools.HTTP.Enabled {
		if tools.HTTP.AllowLocalExecution && c.Environment != "development" {
			return fmt.Errorf("agent.tools.http.allow_local_execution is only allowed in development")
		}
		if !tools.HTTP.AllowLocalExecution && !c.Agent.Sandbox.RequireForHighRisk {
			return fmt.Errorf("agent.tools.http requires local execution or an enforced sandbox runner")
		}
		if tools.HTTP.Timeout.Duration <= 0 || tools.HTTP.MaxResponseBytes <= 0 || tools.HTTP.MaxRedirects < 0 {
			return fmt.Errorf("agent.tools.http timeout, max_response_bytes and max_redirects must be valid")
		}
		if !tools.HTTP.AllowLocalExecution && c.Agent.Sandbox.RequireForHighRisk &&
			c.Agent.Sandbox.Timeout.Duration > 0 && tools.HTTP.Timeout.Duration > c.Agent.Sandbox.Timeout.Duration {
			return fmt.Errorf("agent.tools.http.timeout must not exceed agent.sandbox.timeout")
		}
	}
	if files := c.Agent.Tools.Files; files.Enabled {
		if files.AllowLocalExecution && c.Environment != "development" {
			return fmt.Errorf("agent.tools.files.allow_local_execution is only allowed in development")
		}
		if !files.AllowLocalExecution && !c.Agent.Sandbox.RequireForHighRisk {
			return fmt.Errorf("agent.tools.files requires local execution or an enforced sandbox runner")
		}
		if files.MaxReadBytes <= 0 || files.MaxWriteBytes <= 0 || files.MaxResults <= 0 {
			return fmt.Errorf("agent.tools.files read, write and result limits must be positive")
		}
		if strings.TrimSpace(files.Root) != "" && !filepath.IsAbs(files.Root) {
			return fmt.Errorf("agent.tools.files.root must be an absolute path")
		}
	}
	worker := c.Agent.Worker
	if worker.Enabled {
		if worker.Concurrency <= 0 {
			return fmt.Errorf("agent.worker.concurrency must be positive")
		}
		if worker.PollInterval.Duration <= 0 || worker.Lease.Duration <= 0 || worker.CancelPoll.Duration <= 0 || worker.RequestTimeout.Duration <= 0 {
			return fmt.Errorf("agent.worker intervals and request timeout must be positive")
		}
		if worker.Heartbeat.Duration <= 0 || worker.Heartbeat.Duration >= worker.Lease.Duration {
			return fmt.Errorf("agent.worker.heartbeat must be positive and shorter than lease")
		}
		if worker.BackoffBase.Duration <= 0 || worker.MaxBackoff.Duration < worker.BackoffBase.Duration || worker.MaxRetryAfter.Duration <= 0 {
			return fmt.Errorf("agent.worker backoff and retry-after budgets must be positive")
		}
		if worker.MCPTimeout.Duration <= 0 {
			return fmt.Errorf("agent.worker.mcp_timeout must be positive")
		}
		if worker.ReactMaxSteps < 0 || worker.ReactMaxSteps > 500 {
			return fmt.Errorf("agent.worker.react_max_steps must be within [0, 500]")
		}
		if worker.RunDeadline.Duration < 0 || (worker.RunDeadline.Duration > 0 && worker.RunDeadline.Duration < time.Minute) {
			return fmt.Errorf("agent.worker.run_deadline must be positive and at least 1m")
		}
		if worker.ReactMaxTotalTokens < 0 || worker.ReactMaxCost < 0 {
			return fmt.Errorf("agent.worker token and cost budgets must not be negative")
		}
		// 步数耗尽后的收尾总结也要消耗一次模型尝试，必须预留预算。
		if worker.ReactMaxSteps > 0 && worker.ReactMaxSteps+1 > routing.MaxAttemptsPerRun {
			return fmt.Errorf("agent.worker.react_max_steps must leave room in agent.model_routing.max_attempts_per_run for the final summary")
		}
		if lr := worker.LongRunning; lr.Enabled {
			if lr.RunDeadline.Duration < 0 || (lr.RunDeadline.Duration > 0 && lr.RunDeadline.Duration < time.Minute) {
				return fmt.Errorf("agent.worker.long_running.run_deadline must be positive and at least 1m")
			}
			if lr.ReactMaxSteps < 0 || lr.ReactMaxSteps > 500 {
				return fmt.Errorf("agent.worker.long_running.react_max_steps must be within [0, 500]")
			}
			if lr.MaxAttemptsPerRun < 0 {
				return fmt.Errorf("agent.worker.long_running.max_attempts_per_run must not be negative")
			}
			if lr.ReactMaxSteps > 0 && lr.MaxAttemptsPerRun > 0 && lr.ReactMaxSteps+1 > lr.MaxAttemptsPerRun {
				return fmt.Errorf("agent.worker.long_running.react_max_steps must leave room in max_attempts_per_run for the final summary")
			}
			if lr.ReactMaxTotalTokens < 0 || lr.ReactMaxCost < 0 {
				return fmt.Errorf("agent.worker.long_running token and cost budgets must not be negative")
			}
			if lr.GlobalConcurrency < 0 || lr.PerUserConcurrency < 0 {
				return fmt.Errorf("agent.worker.long_running concurrency limits must not be negative")
			}
			if lr.GlobalConcurrency > 0 && lr.PerUserConcurrency > lr.GlobalConcurrency {
				return fmt.Errorf("agent.worker.long_running.per_user_concurrency cannot exceed global_concurrency")
			}
		}
		if comp := worker.Compaction; comp.Enabled {
			if comp.ThresholdRatio != 0 && (comp.ThresholdRatio < 0.3 || comp.ThresholdRatio > 0.95) {
				return fmt.Errorf("agent.worker.compaction.threshold_ratio must be within [0.3, 0.95]")
			}
			if comp.KeepRecentMessages < 0 || comp.MaxOutputTokens < 0 || comp.MaxCompactionsPerRun < 0 || comp.RequestTimeout.Duration < 0 {
				return fmt.Errorf("agent.worker.compaction parameters must not be negative")
			}
		}
		if sg := worker.StallGuard; sg.Enabled {
			if sg.WarnSteps < 0 || sg.StopSteps < 0 {
				return fmt.Errorf("agent.worker.stall_guard steps must not be negative")
			}
		}
		if worker.ApprovalPoll.Duration <= 0 {
			return fmt.Errorf("agent.worker.approval_poll must be positive")
		}
		if worker.MaxOutputTokens < 0 || worker.Temperature < 0 || worker.Temperature > 2 {
			return fmt.Errorf("agent.worker output tokens and temperature are invalid")
		}
		if worker.GlobalConcurrency <= 0 || worker.PerUserConcurrency <= 0 || worker.PerProviderConcurrency <= 0 {
			return fmt.Errorf("agent.worker concurrency limits must be positive")
		}
		if worker.PerUserConcurrency > worker.GlobalConcurrency {
			return fmt.Errorf("agent.worker per-user concurrency cannot exceed global concurrency")
		}
		if worker.ConcurrencyLease.Duration <= 0 {
			return fmt.Errorf("agent.worker.concurrency_lease must be positive")
		}
	}
	budgets := c.Agent.Budgets
	if budgets.UserDailyTokens < 0 || budgets.AgentDailyTokens < 0 || budgets.ProviderDailyTokens < 0 ||
		budgets.UserDailyCost < 0 || budgets.AgentDailyCost < 0 || budgets.ProviderDailyCost < 0 {
		return fmt.Errorf("agent.budgets limits must not be negative")
	}
	// 告警阈值零值表示使用默认 0.8，只有负数或超过 100% 才是非法配置。
	if budgets.AlertThreshold < 0 || budgets.AlertThreshold > 1 {
		return fmt.Errorf("agent.budgets.alert_threshold must be within [0, 1]")
	}
	memory := c.Agent.Memory
	if memory.HotWindowMessages < 0 || memory.HotWindowTTL.Duration < 0 {
		return fmt.Errorf("agent.memory hot window size and ttl must not be negative")
	}
	// 热窗口仓库最大保留 500 条；配置更大时会被静默裁剪，必须启动即拒绝。
	if memory.HotWindowMessages > 500 {
		return fmt.Errorf("agent.memory.hot_window_messages must not exceed 500")
	}
	summary := memory.Summary
	if summary.Enabled {
		if summary.TriggerMessages <= 0 || summary.KeepRecent <= 0 || summary.TriggerMessages <= summary.KeepRecent {
			return fmt.Errorf("agent.memory.summary trigger_messages must be greater than keep_recent")
		}
		if summary.MaxSourceMessages <= 0 || summary.MaxInputBytes <= 0 || summary.MaxMessageBytes <= 0 ||
			summary.MaxOutputTokens <= 0 || summary.MaxSummaryBytes <= 0 {
			return fmt.Errorf("agent.memory.summary size limits must be positive")
		}
		if summary.Temperature < 0 || summary.Temperature > 2 {
			return fmt.Errorf("agent.memory.summary.temperature must be within [0, 2]")
		}
		if summary.RequestTimeout.Duration <= 0 || summary.PollInterval.Duration <= 0 || summary.Lease.Duration <= 0 {
			return fmt.Errorf("agent.memory.summary timeouts and intervals must be positive")
		}
		if summary.Heartbeat.Duration <= 0 || summary.Heartbeat.Duration >= summary.Lease.Duration {
			return fmt.Errorf("agent.memory.summary.heartbeat must be positive and shorter than lease")
		}
		if summary.Concurrency <= 0 {
			return fmt.Errorf("agent.memory.summary.concurrency must be positive")
		}
	}
	vector := memory.Vector
	if vector.Enabled {
		if vector.RetrieverTopK <= 0 || vector.MMRTop <= 0 || vector.MMRTop > vector.RetrieverTopK {
			return fmt.Errorf("agent.memory.vector top_k and mmr_top must be positive and mmr_top <= top_k")
		}
		if vector.MMRLambda < 0 || vector.MMRLambda > 1 {
			return fmt.Errorf("agent.memory.vector.mmr_lambda must be within [0, 1]")
		}
		if vector.MinSimilarity < -1 || vector.MinSimilarity > 1 {
			return fmt.Errorf("agent.memory.vector.min_similarity must be within [-1, 1]")
		}
		if vector.EmbeddingTimeout.Duration <= 0 || vector.PollInterval.Duration <= 0 || vector.Lease.Duration <= 0 {
			return fmt.Errorf("agent.memory.vector timeouts and intervals must be positive")
		}
		if vector.Heartbeat.Duration <= 0 || vector.Heartbeat.Duration >= vector.Lease.Duration {
			return fmt.Errorf("agent.memory.vector.heartbeat must be positive and shorter than lease")
		}
		if vector.RecentMessages <= 0 || vector.BatchSize <= 0 || vector.Concurrency <= 0 {
			return fmt.Errorf("agent.memory.vector message, batch and concurrency limits must be positive")
		}
		if vector.MaintenanceEnabled {
			if vector.MaintenanceInterval.Duration <= 0 || vector.BackfillBatch <= 0 {
				return fmt.Errorf("agent.memory.vector maintenance interval and backfill batch must be positive")
			}
			if vector.CoverageThreshold <= 0 || vector.CoverageThreshold > 1 {
				return fmt.Errorf("agent.memory.vector.coverage_threshold must be within (0, 1]")
			}
		}
	}
	facts := memory.Facts
	skillSynthesis := memory.SkillSynthesis
	defaultPolicyID := strings.TrimSpace(skillSynthesis.DefaultModelPolicyID)
	if (defaultPolicyID == "") != (skillSynthesis.DefaultModelPolicyVersion == 0) {
		return fmt.Errorf("agent.memory.skill_synthesis default model policy id and version must be configured together")
	}
	if defaultPolicyID != "" {
		policyID, err := uuid.Parse(defaultPolicyID)
		if err != nil || policyID == uuid.Nil || skillSynthesis.DefaultModelPolicyVersion <= 0 {
			return fmt.Errorf("agent.memory.skill_synthesis default model policy requires a valid id and positive version")
		}
	}
	if facts.Enabled {
		if facts.MinConfidence <= 0 || facts.MinConfidence > 1 || facts.CorrectionGuard <= 0 || facts.CorrectionGuard > 1 {
			return fmt.Errorf("agent.memory.facts confidence thresholds must be within (0, 1]")
		}
		if facts.MaxFactsPerUser <= 0 || facts.RecentMessages <= 0 || facts.MinMessages <= 0 || facts.MaxFacts <= 0 {
			return fmt.Errorf("agent.memory.facts limits must be positive")
		}
		if facts.MinMessages > facts.RecentMessages {
			return fmt.Errorf("agent.memory.facts min_messages cannot exceed recent_messages")
		}
		if facts.MaxMessageBytes <= 0 || facts.MaxOutputTokens <= 0 {
			return fmt.Errorf("agent.memory.facts message and output limits must be positive")
		}
		if facts.Temperature < 0 || facts.Temperature > 2 {
			return fmt.Errorf("agent.memory.facts.temperature must be within [0, 2]")
		}
		if facts.RequestTimeout.Duration <= 0 || facts.PollInterval.Duration <= 0 || facts.Lease.Duration <= 0 {
			return fmt.Errorf("agent.memory.facts timeouts and intervals must be positive")
		}
		if facts.Heartbeat.Duration <= 0 || facts.Heartbeat.Duration >= facts.Lease.Duration {
			return fmt.Errorf("agent.memory.facts.heartbeat must be positive and shorter than lease")
		}
		if facts.Concurrency <= 0 {
			return fmt.Errorf("agent.memory.facts.concurrency must be positive")
		}
	}
	records := c.Agent.ExecutionRecords
	if records.DefaultCaptureMode != "redacted" && records.DefaultCaptureMode != "metadata_only" {
		return fmt.Errorf("unsupported execution capture mode %q", records.DefaultCaptureMode)
	}
	if records.MaxInlinePayloadBytes <= 0 {
		return fmt.Errorf("agent.execution_records.max_inline_payload_bytes must be positive")
	}
	if c.Observability.IncludeExecutionPayloads {
		return fmt.Errorf("observability.include_execution_payloads must remain false")
	}
	if c.Retention.ExecutionRecords.Duration <= 0 || c.Retention.AuditLogs.Duration <= 0 {
		return fmt.Errorf("retention.execution_records and retention.audit_logs must be positive")
	}
	sandbox := c.Agent.Sandbox
	sandboxProvider := sandbox.NormalizedProvider()
	switch sandboxProvider {
	case SandboxProviderHTTP, SandboxProviderOpenSandbox:
	default:
		return fmt.Errorf("unsupported agent.sandbox.provider %q", sandbox.Provider)
	}
	sandboxConfigured := strings.TrimSpace(sandbox.Endpoint) != ""
	if sandbox.RequireForHighRisk || sandboxConfigured {
		// http Runner 始终要求令牌；opensandbox 在非开发环境强制要求 API Key，开发环境允许配合 insecure server 留空。
		requireToken := sandboxProvider == SandboxProviderHTTP || c.Environment != "development" || !sandbox.AllowInsecure
		if !sandboxConfigured || (requireToken && strings.TrimSpace(sandbox.Token) == "") {
			return fmt.Errorf("agent.sandbox endpoint and token are required when high-risk tools are enforced")
		}
		if sandbox.Timeout.Duration <= 0 || sandbox.MaxResponseBytes <= 0 {
			return fmt.Errorf("agent.sandbox timeout and max_response_bytes must be positive")
		}
		parsed, err := url.Parse(sandbox.Endpoint)
		if err != nil || parsed.Host == "" {
			return fmt.Errorf("agent.sandbox endpoint must be a valid URL")
		}
		if parsed.Scheme != "https" && !sandbox.AllowInsecure {
			return fmt.Errorf("agent.sandbox endpoint must use https unless allow_insecure is enabled")
		}
		if sandboxProvider == SandboxProviderOpenSandbox {
			osb := sandbox.OpenSandbox
			if osb.TTL.Duration != 0 && (osb.TTL.Duration < time.Minute || osb.TTL.Duration > 24*time.Hour) {
				return fmt.Errorf("agent.sandbox.opensandbox.ttl must be within [1m, 24h]")
			}
			if osb.ReadyTimeout.Duration < 0 {
				return fmt.Errorf("agent.sandbox.opensandbox.ready_timeout must not be negative")
			}
			switch strings.ToLower(strings.TrimSpace(osb.DefaultNetworkAction)) {
			case "", "deny", "allow":
			default:
				return fmt.Errorf("agent.sandbox.opensandbox.default_network_action must be deny, allow or empty")
			}
			if strings.TrimSpace(osb.MCPProxyEndpoint) != "" {
				if strings.TrimSpace(osb.MCPProxyToken) == "" {
					return fmt.Errorf("agent.sandbox.opensandbox.mcp_proxy_token is required when mcp_proxy_endpoint is set")
				}
				mcpParsed, mcpErr := url.Parse(osb.MCPProxyEndpoint)
				if mcpErr != nil || mcpParsed.Host == "" {
					return fmt.Errorf("agent.sandbox.opensandbox.mcp_proxy_endpoint must be a valid URL")
				}
				if mcpParsed.Scheme != "https" && !sandbox.AllowInsecure {
					return fmt.Errorf("agent.sandbox.opensandbox.mcp_proxy_endpoint must use https unless allow_insecure is enabled")
				}
			}
		}
	}
	if c.Auth.JWTIssuer == "" || c.Auth.JWTSigningKeyID == "" || len(c.Auth.JWTSigningKeySecret) < 32 || len(c.Auth.RefreshTokenPepper) < 32 {
		return fmt.Errorf("auth jwt issuer, signing key and refresh token pepper are required")
	}
	if c.Auth.LoginRateLimit.MaxAttempts <= 0 || c.Auth.LoginRateLimit.Window.Duration <= 0 {
		return fmt.Errorf("auth.login_rate_limit must have positive attempts and window")
	}
	if username, password, enabled := c.Auth.BootstrapAdmin.Resolved(c.Environment); enabled {
		if len(username) < 3 || len(username) > 64 {
			return fmt.Errorf("auth.bootstrap_admin.username must contain between 3 and 64 characters")
		}
		if len(password) < 12 || len(password) > 1024 {
			return fmt.Errorf("auth.bootstrap_admin.password must contain between 12 and 1024 bytes")
		}
		if c.Environment != "development" && password == DefaultBootstrapAdminPassword {
			return fmt.Errorf("auth.bootstrap_admin.password must not use the development default outside development")
		}
	}
	// API 限流配额 0 表示关闭该维度，负数视为非法配置。
	if c.Server.APIRateLimit.GlobalPerMinute < 0 || c.Server.APIRateLimit.PerUserPerMinute < 0 || c.Server.APIRateLimit.PerIPPerMinute < 0 {
		return fmt.Errorf("server.api_rate_limit values must not be negative")
	}
	// 可信代理必须是合法 CIDR：错误配置会让来源 IP 推导失准，直接影响限流与审计。
	for _, proxy := range c.Server.TrustedProxies {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(proxy)); err != nil {
			return fmt.Errorf("server.trusted_proxies contains invalid CIDR %q", proxy)
		}
	}
	if len(c.Audit.PseudonymKey) < 32 {
		return fmt.Errorf("audit.pseudonym_key must contain at least 32 bytes")
	}
	if c.Quotas.MaxAgentsPerUser <= 0 || c.Quotas.MaxSessionsPerUser <= 0 {
		return fmt.Errorf("quotas.max_agents_per_user and quotas.max_sessions_per_user must be positive")
	}
	if c.Feishu.Group.RequireTopic && c.Feishu.Group.AllowRootReplyFallback {
		return fmt.Errorf("feishu root reply fallback cannot be enabled when topics are required")
	}
	for _, chat := range c.Feishu.Group.SharedChats {
		policyID, err := uuid.Parse(strings.TrimSpace(chat.PolicyID))
		if err != nil || policyID == uuid.Nil || strings.TrimSpace(chat.AppID) == "" ||
			strings.TrimSpace(chat.TenantKey) == "" || strings.TrimSpace(chat.ChatID) == "" {
			return fmt.Errorf("feishu.group.shared_chats requires app_id, tenant_key, chat_id and a valid model_policy_id")
		}
	}
	if err := c.validateFeishu(); err != nil {
		return err
	}
	if c.Environment == "production" {
		if strings.TrimSpace(c.Data.Postgres.DSN) == "" || strings.TrimSpace(c.Data.Postgres.AuthDSN) == "" || strings.TrimSpace(c.Data.Redis.Address) == "" || c.Data.Redis.Password == "" {
			return fmt.Errorf("production PostgreSQL and Redis secrets must be injected")
		}
		// 生产环境必须使用 HTTPS Cookie，防止刷新令牌在明文链路泄露。
		if !c.Server.CookieSecure {
			return fmt.Errorf("server.cookie_secure must be true in production")
		}
		if !c.Audit.SynchronousCriticalWrites || !c.Audit.HashChainEnabled {
			return fmt.Errorf("production synchronous audit writes and hash chain are required")
		}
		// 生产环境禁止沙箱明文回退：Bearer 令牌与工具参数不能走未加密链路。
		if c.Agent.Sandbox.AllowInsecure {
			return fmt.Errorf("agent.sandbox.allow_insecure must be disabled in production")
		}
		// 生产环境使用 OpenSandbox 时强制默认禁止出网，只能通过 egress_allow 显式放行白名单。
		if sandboxProvider == SandboxProviderOpenSandbox && (sandbox.RequireForHighRisk || sandboxConfigured) {
			if strings.ToLower(strings.TrimSpace(sandbox.OpenSandbox.DefaultNetworkAction)) != "deny" {
				return fmt.Errorf("agent.sandbox.opensandbox.default_network_action must be deny in production")
			}
		}
	}
	if err := c.validateCredentials(); err != nil {
		return err
	}
	return nil
}

// validateFeishu 校验飞书集成配置；未启用时允许全部留空，避免本地开发强依赖飞书。
// 关键步骤：webhook 模式必须具备应用凭据、事件校验密钥与默认 Agent；长连接模式改用已登记机器人凭据。
func (c Config) validateFeishu() error {
	feishu := c.Feishu
	if !feishu.Enabled {
		return nil
	}
	eventMode := feishu.NormalizedEventMode()
	switch eventMode {
	case FeishuEventModeWebhook, FeishuEventModeLongConnection:
	default:
		return fmt.Errorf("unsupported feishu.event_mode %q", feishu.EventMode)
	}
	if raw := strings.TrimSpace(feishu.LoginRedirectURL); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return fmt.Errorf("feishu.login_redirect_url must be an absolute HTTP(S) URL")
		}
	}
	if feishu.EventWindow.Duration <= 0 {
		return fmt.Errorf("feishu.event_window must be positive when feishu is enabled")
	}
	if feishu.MaxBodyBytes <= 0 {
		return fmt.Errorf("feishu.max_body_bytes must be positive when feishu is enabled")
	}
	// 配置模板会保留一组空占位；长连接模式允许完全不配置加密密钥。
	keyIDs := map[string]struct{}{}
	validKeys := 0
	for i, key := range feishu.EncryptKeys {
		keyID := strings.TrimSpace(key.ID)
		secret := strings.TrimSpace(key.Secret)
		if keyID == "" && secret == "" {
			continue
		}
		if keyID == "" {
			return fmt.Errorf("feishu.encrypt_keys[%d].id is required", i)
		}
		if secret == "" {
			return fmt.Errorf("feishu.encrypt_keys[%d].secret is required", i)
		}
		if _, exists := keyIDs[keyID]; exists {
			return fmt.Errorf("feishu encrypt key id %q is not unique", keyID)
		}
		keyIDs[keyID] = struct{}{}
		validKeys++
	}
	if eventMode == FeishuEventModeWebhook {
		if strings.TrimSpace(feishu.AppID) == "" {
			return fmt.Errorf("feishu.app_id is required when feishu.event_mode is webhook")
		}
		if strings.TrimSpace(feishu.AppSecret) == "" {
			return fmt.Errorf("feishu.app_secret is required when feishu.event_mode is webhook")
		}
		if strings.TrimSpace(feishu.VerificationToken) == "" {
			return fmt.Errorf("feishu.verification_token is required when feishu.event_mode is webhook")
		}
		if validKeys == 0 {
			return fmt.Errorf("feishu.encrypt_keys is required when feishu.event_mode is webhook")
		}
		if strings.TrimSpace(feishu.DefaultAgentID) == "" {
			return fmt.Errorf("feishu.default_agent_id is required when feishu.event_mode is webhook")
		}
		if feishu.DefaultAgentVersion <= 0 {
			return fmt.Errorf("feishu.default_agent_version must be positive when feishu.event_mode is webhook")
		}
	}
	if feishu.DefaultAgentVersion < 0 {
		return fmt.Errorf("feishu.default_agent_version must not be negative")
	}
	switch feishu.Mode {
	case "react":
	default:
		return fmt.Errorf("unsupported feishu mode %q", feishu.Mode)
	}
	worker := feishu.Worker
	if worker.Concurrency <= 0 {
		return fmt.Errorf("feishu.worker.concurrency must be positive")
	}
	if worker.PollInterval.Duration <= 0 || worker.Lease.Duration <= 0 {
		return fmt.Errorf("feishu.worker intervals and lease must be positive")
	}
	reply := feishu.Reply
	if reply.Concurrency <= 0 {
		return fmt.Errorf("feishu.reply.concurrency must be positive")
	}
	if reply.PollInterval.Duration <= 0 || reply.Lease.Duration <= 0 {
		return fmt.Errorf("feishu.reply intervals and lease must be positive")
	}
	if reply.PollRunInterval.Duration <= 0 || reply.RunWaitTimeout.Duration <= 0 {
		return fmt.Errorf("feishu.reply run polling interval and wait timeout must be positive")
	}
	if reply.MaxTextBytes <= 0 {
		return fmt.Errorf("feishu.reply.max_text_bytes must be positive")
	}
	if reply.CardUpdateInterval.Duration <= 0 {
		return fmt.Errorf("feishu.reply.card_update_interval must be positive")
	}
	if reply.MaxConcurrentPerChat <= 0 || reply.MaxConcurrentPerUser <= 0 {
		return fmt.Errorf("feishu.reply concurrency limits must be positive")
	}
	return nil
}

// validateCredentials 校验凭据加密密钥版本配置。
func (c Config) validateCredentials() error {
	if strings.TrimSpace(c.Credentials.ActiveKeyID) == "" {
		return fmt.Errorf("credentials.active_key_id is required")
	}
	if len(c.Credentials.ActiveKeySecret) != 32 {
		return fmt.Errorf("credentials.active_key_secret must be exactly 32 bytes")
	}
	keyIDs := map[string]struct{}{c.Credentials.ActiveKeyID: {}}
	for i, key := range c.Credentials.PreviousKeys {
		if strings.TrimSpace(key.ID) == "" {
			return fmt.Errorf("credentials.previous_keys[%d].id is required", i)
		}
		if _, exists := keyIDs[key.ID]; exists {
			return fmt.Errorf("credentials key id %q is not unique", key.ID)
		}
		if len(key.Secret) != 32 {
			return fmt.Errorf("credentials.previous_keys[%d].secret must be exactly 32 bytes", i)
		}
		keyIDs[key.ID] = struct{}{}
	}
	return nil
}
