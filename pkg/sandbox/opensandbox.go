package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const (
	defaultOpenSandboxImage        = "opensandbox/code-interpreter:v1.0.1"
	defaultOpenSandboxWorkspace    = "/workspace"
	defaultOpenSandboxTTL          = 15 * time.Minute
	defaultOpenSandboxReadyTimeout = 30 * time.Second
	defaultOpenSandboxTimeout      = 60 * time.Second
	defaultOpenSandboxCPU          = "1"
	defaultOpenSandboxMemory       = "512Mi"
	defaultOpenSandboxMaxResp      = 1024 * 1024
	defaultOpenSandboxMaxOutput    = 64 * 1024
	defaultOpenSandboxMaxRead      = 256 * 1024
	defaultOpenSandboxMaxWrite     = 256 * 1024
	defaultOpenSandboxMaxResults   = 200
	openSandboxDefaultReadLines    = 400
	openSandboxMaxReadLines        = 2000
	openSandboxMaxCachedEntries    = 256
	openSandboxMaxHTTPHeaders      = 32
	openSandboxMaxHTTPHeaderBytes  = 16 * 1024
	openSandboxMaxRedirects        = 5
	openSandboxMaxGrepPatternBytes = 1024
	// openSandboxAcquireSlack 是创建/连接沙箱在 ReadyTimeout 之外的额外预算（分布式锁等待、目录初始化）。
	openSandboxAcquireSlack = 15 * time.Second
	// openSandboxLockPoll 是等待其他副本创建沙箱时轮询 Redis 映射的间隔。
	openSandboxLockPoll = 200 * time.Millisecond
)

// AcquireGrace 是调用方在工具执行超时之外，为沙箱冷启动（创建/连接/就绪）预留的默认额外时间。
// 工具执行超时只从沙箱就绪后开始计时，冷启动不会吞掉工具本身的执行预算。
const AcquireGrace = defaultOpenSandboxReadyTimeout + openSandboxAcquireSlack

// errSandboxMissing 表示沙箱实例已被回收（404/410 或已终止）；本次请求尚未在沙箱内产生副作用，可安全重建重试。
var errSandboxMissing = errors.New("opensandbox instance is gone")

// releaseLockScript 仅在锁仍由自己持有时删除，避免误删其他副本重新获取的锁。
var releaseLockScript = redis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end return 0`)

// OpenSandboxConfig 配置 OpenSandbox Provider 连接、镜像、资源限额与网络出站策略。
type OpenSandboxConfig struct {
	// Endpoint OpenSandbox Server HTTP(S) 地址，例如 http://opensandbox:8080。
	Endpoint string
	// APIKey 认证令牌（OPEN-SANDBOX-API-KEY）；开发模式可留空，生产模式必填。
	APIKey string
	// AllowInsecure 是否允许明文 HTTP 连接 OpenSandbox Server。
	AllowInsecure bool
	// Image 容器镜像 URI，默认 opensandbox/code-interpreter:v1.0.1。
	Image string
	// WorkspaceDir 沙箱内隔离工作目录，默认 /workspace。
	WorkspaceDir string
	// TTL 沙箱实例租期，活跃会话会自动续期，空闲自动回收；默认 15 分钟。
	TTL time.Duration
	// ReadyTimeout 创建或连接沙箱等待就绪超时，默认 30 秒。
	ReadyTimeout time.Duration
	// Timeout 单次工具执行默认超时，默认 60 秒。
	Timeout time.Duration
	// MaxResponseBytes HTTP 请求响应体上限，默认 1MB。
	MaxResponseBytes int64
	// MaxOutputBytes 命令与技能脚本输出截断上限，默认 64KB。
	MaxOutputBytes int
	// MaxReadBytes fs_read_file 单次读取上限，默认 256KB。
	MaxReadBytes int
	// MaxWriteBytes fs_write_file / fs_edit_file 写入上限，默认 256KB。
	MaxWriteBytes int
	// MaxResults fs_list_dir / fs_glob / fs_grep 返回条数上限，默认 200。
	MaxResults int
	// CPULimit 单个沙箱 CPU 上限（如 "1" / "500m"）。
	CPULimit string
	// MemoryLimit 单个沙箱内存上限（如 "512Mi" / "1Gi"）。
	MemoryLimit string
	// UseServerProxy 是否经由 OpenSandbox Server 代理数据面（跨网络无法直连 execd 时启用）。
	UseServerProxy bool
	// EndpointHostRewrite 端点主机名重写映射（例如 Docker 环境下 host.docker.internal 映射）。
	EndpointHostRewrite map[string]string
	// DefaultNetworkAction 出站默认策略："deny" 或 "allow"；留空等价于 "deny"（失败关闭）。
	DefaultNetworkAction string
	// EgressAllow 允许出站的域名/IP/CIDR 列表（DefaultNetworkAction=deny 时生效）。
	EgressAllow []string
	// EgressDeny 拒绝出站的域名/IP/CIDR 列表（DefaultNetworkAction=allow 时用于屏蔽内网与元数据地址）。
	EgressDeny []string
	// MCPProxy 可选高风险 MCP 代理 Runner；为空时高风险 MCP 请求失败关闭。
	MCPProxy Runner
	// Redis 可选 Redis 客户端，用于跨实例/重启持久化 (user_id, session_id) -> sandbox_id 映射与分布式创建锁。
	Redis redis.UniversalClient
}

type cachedOpenSandbox struct {
	instance   openSandboxInstance
	renewedAt  time.Time
	lastUsedAt time.Time
}

type refCountedMutex struct {
	mu   sync.Mutex
	refs int
}

// OpenSandboxRunner 使用 OpenSandbox 为每个 (user_id, session_id) 提供真正隔离的容器/MicroVM 沙箱。
// 满足 LifecycleRunner：支持内置工具、技能包脚本上传执行，以及会话级/用户级沙箱回收。
type OpenSandboxRunner struct {
	config  OpenSandboxConfig
	backend openSandboxBackend
	clock   func() time.Time

	mu        sync.Mutex
	entries   map[string]*cachedOpenSandbox
	fileLocks map[string]*refCountedMutex
	flight    singleflight.Group
}

// NewOpenSandboxRunner 校验配置并构造 OpenSandboxRunner。
func NewOpenSandboxRunner(cfg OpenSandboxConfig) (*OpenSandboxRunner, error) {
	normalized, connCfg, err := normalizeOpenSandboxConfig(cfg)
	if err != nil {
		return nil, err
	}
	maxStdout := int(normalized.MaxResponseBytes) + 256*1024
	if normalized.MaxOutputBytes*4 > maxStdout {
		maxStdout = normalized.MaxOutputBytes * 4
	}
	return newOpenSandboxRunnerWithBackend(normalized, newSDKOpenSandboxBackend(connCfg, normalized.ReadyTimeout, maxStdout)), nil
}

func newOpenSandboxRunnerWithBackend(cfg OpenSandboxConfig, backend openSandboxBackend) *OpenSandboxRunner {
	return &OpenSandboxRunner{
		config:    cfg,
		backend:   backend,
		clock:     time.Now,
		entries:   make(map[string]*cachedOpenSandbox),
		fileLocks: make(map[string]*refCountedMutex),
	}
}

func normalizeOpenSandboxConfig(cfg OpenSandboxConfig) (OpenSandboxConfig, opensandbox.ConnectionConfig, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return OpenSandboxConfig{}, opensandbox.ConnectionConfig{}, fmt.Errorf("%w: opensandbox endpoint is required", ErrInvalidConfig)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return OpenSandboxConfig{}, opensandbox.ConnectionConfig{}, fmt.Errorf("%w: opensandbox endpoint must be a valid http(s) URL", ErrInvalidConfig)
	}
	if parsed.Scheme != "https" && !cfg.AllowInsecure {
		return OpenSandboxConfig{}, opensandbox.ConnectionConfig{}, fmt.Errorf("%w: https is required for opensandbox unless allow_insecure is enabled", ErrInvalidConfig)
	}
	cfg.Endpoint = endpoint
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if strings.TrimSpace(cfg.Image) == "" {
		cfg.Image = defaultOpenSandboxImage
	}
	if strings.TrimSpace(cfg.WorkspaceDir) == "" {
		cfg.WorkspaceDir = defaultOpenSandboxWorkspace
	}
	cfg.WorkspaceDir = path.Clean(cfg.WorkspaceDir)
	if !strings.HasPrefix(cfg.WorkspaceDir, "/") || cfg.WorkspaceDir == "/" {
		return OpenSandboxConfig{}, opensandbox.ConnectionConfig{}, fmt.Errorf("%w: opensandbox workspace_dir must be a non-root absolute path", ErrInvalidConfig)
	}
	if cfg.TTL <= 0 {
		cfg.TTL = defaultOpenSandboxTTL
	}
	if cfg.TTL < time.Minute || cfg.TTL > 24*time.Hour {
		return OpenSandboxConfig{}, opensandbox.ConnectionConfig{}, fmt.Errorf("%w: opensandbox ttl must be within [1m, 24h]", ErrInvalidConfig)
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultOpenSandboxReadyTimeout
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultOpenSandboxTimeout
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = defaultOpenSandboxMaxResp
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = defaultOpenSandboxMaxOutput
	}
	if cfg.MaxReadBytes <= 0 {
		cfg.MaxReadBytes = defaultOpenSandboxMaxRead
	}
	if cfg.MaxWriteBytes <= 0 {
		cfg.MaxWriteBytes = defaultOpenSandboxMaxWrite
	}
	if cfg.MaxResults <= 0 {
		cfg.MaxResults = defaultOpenSandboxMaxResults
	}
	if strings.TrimSpace(cfg.CPULimit) == "" {
		cfg.CPULimit = defaultOpenSandboxCPU
	}
	if strings.TrimSpace(cfg.MemoryLimit) == "" {
		cfg.MemoryLimit = defaultOpenSandboxMemory
	}
	cfg.DefaultNetworkAction = strings.ToLower(strings.TrimSpace(cfg.DefaultNetworkAction))
	switch cfg.DefaultNetworkAction {
	case "":
		// 未显式配置时失败关闭：禁止依赖服务端默认（通常为全部放行）。
		cfg.DefaultNetworkAction = "deny"
	case "deny", "allow":
	default:
		return OpenSandboxConfig{}, opensandbox.ConnectionConfig{}, fmt.Errorf("%w: opensandbox default_network_action must be deny, allow or empty", ErrInvalidConfig)
	}
	cfg.EgressAllow = normalizeEgressTargets(cfg.EgressAllow)
	cfg.EgressDeny = normalizeEgressTargets(cfg.EgressDeny)

	httpTimeout := cfg.Timeout
	if cfg.ReadyTimeout > httpTimeout {
		httpTimeout = cfg.ReadyTimeout
	}
	connCfg := opensandbox.ConnectionConfig{
		Domain:              endpoint,
		Protocol:            parsed.Scheme,
		APIKey:              cfg.APIKey,
		UseServerProxy:      cfg.UseServerProxy,
		RequestTimeout:      httpTimeout,
		HTTPClient:          newSafeSandboxHTTPClient(httpTimeout),
		EndpointHostRewrite: cfg.EndpointHostRewrite,
		DisableMetrics:      true,
	}
	return cfg, connCfg, nil
}

func normalizeEgressTargets(targets []string) []string {
	out := make([]string, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		trimmed := strings.TrimSpace(target)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// SupportsSkillScripts 返回 true：OpenSandbox 支持上传技能包并在隔离容器内执行脚本。
func (r *OpenSandboxRunner) SupportsSkillScripts() bool { return true }

// Execute 在按 (user_id, session_id) 隔离的 OpenSandbox 实例中执行工具或技能脚本。
// 冷启动（创建/连接沙箱）不占用工具执行超时；沙箱在请求开始前已被回收时自动重建并重试一次。
func (r *OpenSandboxRunner) Execute(ctx context.Context, request Request) (Response, error) {
	if r == nil || r.backend == nil {
		return Response{}, fmt.Errorf("%w: opensandbox runner is not initialized", ErrInvalidConfig)
	}
	// 高风险 MCP 属于平台凭证代理调用，与代码沙箱职责分离：配置了 MCPProxy 则转发，否则失败关闭。
	if request.MCP != nil {
		if r.config.MCPProxy == nil {
			return Response{}, fmt.Errorf("%w: high-risk MCP execution requires opensandbox.mcp_proxy_endpoint", ErrSandboxUnavailable)
		}
		return r.config.MCPProxy.Execute(ctx, request)
	}
	if request.UserID == nil || *request.UserID == uuid.Nil {
		return Response{}, fmt.Errorf("%w: user_id is required for opensandbox execution", ErrInvalidConfig)
	}
	scopeID, err := sandboxScopeID(request)
	if err != nil {
		return Response{}, err
	}
	if request.SkillScript == nil && strings.TrimSpace(request.Tool) == "" {
		return Response{}, fmt.Errorf("%w: tool or skill_script is required", ErrInvalidConfig)
	}
	if len(request.Arguments) > 0 && !json.Valid(request.Arguments) {
		return Response{}, fmt.Errorf("%w: valid arguments are required", ErrInvalidConfig)
	}

	timeout := r.effectiveTimeout(request.TimeoutMS)
	// shell_bg_poll 可能携带 wait_seconds 参数，外层执行上下文需覆盖 wait_seconds + 10s，避免被提前截断。
	if request.SkillScript == nil && strings.TrimSpace(request.Tool) == "shell_bg_poll" && len(request.Arguments) > 0 {
		var pollArgs struct {
			WaitSeconds int `json:"wait_seconds"`
		}
		if json.Unmarshal(request.Arguments, &pollArgs) == nil && pollArgs.WaitSeconds > 0 {
			waitS := pollArgs.WaitSeconds
			if waitS > maxSandboxBackgroundPollWaitS {
				waitS = maxSandboxBackgroundPollWaitS
			}
			if minBudget := time.Duration(waitS+10) * time.Second; timeout < minBudget {
				timeout = minBudget
			}
		}
	}
	userID := *request.UserID
	for attempt := 0; ; attempt++ {
		instance, err := r.acquireSandbox(ctx, userID, scopeID)
		if err != nil {
			return Response{}, fmt.Errorf("%w: %w: %v", ErrToolNotDispatched, ErrSandboxUnavailable, err)
		}
		// 工具执行超时从沙箱就绪后开始计时。
		execCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp Response
		if request.SkillScript != nil {
			resp, err = r.executeSkillScript(execCtx, instance, request.SkillScript, timeout)
		} else {
			resp, err = r.executeBuiltinTool(execCtx, instance, request.RunID, request.Tool, request.Arguments, timeout)
		}
		cancel()
		if err == nil || !r.sandboxGone(ctx, instance, err) {
			return resp, err
		}
		r.evict(context.WithoutCancel(ctx), userID, scopeID, instance)
		// 副作用未知的失败绝不重试；其余“沙箱已不存在”的失败说明命令未在沙箱内执行，可重建后重试一次。
		if attempt > 0 || errors.Is(err, ErrToolOutcomeUnknown) || ctx.Err() != nil {
			return resp, err
		}
	}
}

// sandboxGone 判断失败是否源于沙箱实例已被回收（而非文件缺失等业务原因）。
func (r *OpenSandboxRunner) sandboxGone(ctx context.Context, instance openSandboxInstance, err error) bool {
	if errors.Is(err, errSandboxMissing) {
		return true
	}
	if !isOpenSandboxNotFound(err) {
		return false
	}
	return !r.instanceAlive(ctx, instance)
}

// instanceAlive 通过控制面确认实例存活；查询失败时保守视为存活，避免抖动导致误淘汰。
func (r *OpenSandboxRunner) instanceAlive(ctx context.Context, instance openSandboxInstance) bool {
	if instance == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	alive, err := r.backend.Alive(probeCtx, instance.ID())
	if err != nil {
		return true
	}
	return alive
}

// notFoundResult 把数据面 404 区分为“文件不存在”（业务错误）与“沙箱已回收”（errSandboxMissing）。
func (r *OpenSandboxRunner) notFoundResult(ctx context.Context, instance openSandboxInstance, err error, format string, args ...any) (Response, error) {
	if isOpenSandboxNotFound(err) && !r.instanceAlive(ctx, instance) {
		return Response{}, fmt.Errorf("%w: %w: %w", ErrSandboxUnavailable, errSandboxMissing, err)
	}
	return businessError(format, args...), nil
}

// ReleaseSession 销毁指定用户与会话绑定的全部 OpenSandbox 实例（含其他副本竞态创建的孤儿），并清理本地与 Redis 缓存。
func (r *OpenSandboxRunner) ReleaseSession(ctx context.Context, userID, sessionID uuid.UUID) error {
	if r == nil || userID == uuid.Nil || sessionID == uuid.Nil {
		return nil
	}
	ids := map[string]struct{}{}
	key := sessionPoolKey(userID, sessionID)
	r.mu.Lock()
	cached := r.entries[key]
	delete(r.entries, key)
	r.mu.Unlock()
	if cached != nil && cached.instance != nil {
		ids[cached.instance.ID()] = struct{}{}
		_ = cached.instance.Close()
	}
	var errs []error
	if r.config.Redis != nil {
		redisKey := sessionRedisKey(userID, sessionID)
		if value, err := r.config.Redis.Get(ctx, redisKey).Result(); err == nil && strings.TrimSpace(value) != "" {
			ids[strings.TrimSpace(value)] = struct{}{}
		} else if err != nil && !errors.Is(err, redis.Nil) {
			errs = append(errs, fmt.Errorf("load sandbox mapping: %w", err))
		}
		if err := r.config.Redis.Del(ctx, redisKey).Err(); err != nil {
			errs = append(errs, fmt.Errorf("delete sandbox mapping: %w", err))
		}
	}
	listed, err := r.backend.List(ctx, map[string]string{
		"harness_user_id": userID.String(), "harness_scope_id": sessionID.String(),
	})
	if err != nil && !isOpenSandboxNotFound(err) {
		errs = append(errs, fmt.Errorf("list session sandboxes: %w", err))
	}
	for _, id := range listed {
		ids[id] = struct{}{}
	}
	errs = append(errs, r.killAll(ctx, ids)...)
	return errors.Join(errs...)
}

// ReleaseUser 销毁指定用户的全部 OpenSandbox 实例并清理映射，用于账号注销。
func (r *OpenSandboxRunner) ReleaseUser(ctx context.Context, userID uuid.UUID) error {
	if r == nil || userID == uuid.Nil {
		return nil
	}
	ids := map[string]struct{}{}
	prefix := userID.String() + ":"
	r.mu.Lock()
	for key, entry := range r.entries {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		delete(r.entries, key)
		if entry != nil && entry.instance != nil {
			ids[entry.instance.ID()] = struct{}{}
			_ = entry.instance.Close()
		}
	}
	r.mu.Unlock()
	var errs []error
	if r.config.Redis != nil {
		pattern := "sandbox:opensandbox:" + userID.String() + ":*"
		iter := r.config.Redis.Scan(ctx, 0, pattern, 200).Iterator()
		for iter.Next(ctx) {
			redisKey := iter.Val()
			if value, err := r.config.Redis.Get(ctx, redisKey).Result(); err == nil && strings.TrimSpace(value) != "" {
				ids[strings.TrimSpace(value)] = struct{}{}
			}
			if err := r.config.Redis.Del(ctx, redisKey).Err(); err != nil {
				errs = append(errs, fmt.Errorf("delete sandbox mapping: %w", err))
			}
		}
		if err := iter.Err(); err != nil {
			errs = append(errs, fmt.Errorf("scan sandbox mappings: %w", err))
		}
	}
	listed, err := r.backend.List(ctx, map[string]string{"harness_user_id": userID.String()})
	if err != nil && !isOpenSandboxNotFound(err) {
		errs = append(errs, fmt.Errorf("list user sandboxes: %w", err))
	}
	for _, id := range listed {
		ids[id] = struct{}{}
	}
	errs = append(errs, r.killAll(ctx, ids)...)
	return errors.Join(errs...)
}

func (r *OpenSandboxRunner) killAll(ctx context.Context, ids map[string]struct{}) []error {
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		if id != "" {
			sorted = append(sorted, id)
		}
	}
	sort.Strings(sorted)
	var errs []error
	for _, id := range sorted {
		if err := r.backend.Kill(ctx, id); err != nil && !isOpenSandboxNotFound(err) {
			errs = append(errs, fmt.Errorf("kill sandbox %s: %w", id, err))
		}
	}
	return errs
}

// Close 关闭本地缓存的沙箱客户端连接（不主动销毁远端活跃实例，由 TTL 或 ReleaseSession 管理）。
func (r *OpenSandboxRunner) Close(context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	entries := r.entries
	r.entries = make(map[string]*cachedOpenSandbox)
	r.mu.Unlock()
	for _, entry := range entries {
		if entry != nil && entry.instance != nil {
			_ = entry.instance.Close()
		}
	}
	return nil
}

func sandboxScopeID(request Request) (uuid.UUID, error) {
	if request.SessionID != nil && *request.SessionID != uuid.Nil {
		return *request.SessionID, nil
	}
	if request.RunID != nil && *request.RunID != uuid.Nil {
		return *request.RunID, nil
	}
	return uuid.Nil, fmt.Errorf("%w: session_id or run_id is required for opensandbox isolation", ErrInvalidConfig)
}

func sessionPoolKey(userID, scopeID uuid.UUID) string {
	return userID.String() + ":" + scopeID.String()
}

func sessionRedisKey(userID, scopeID uuid.UUID) string {
	return "sandbox:opensandbox:" + userID.String() + ":" + scopeID.String()
}

func sessionLockKey(userID, scopeID uuid.UUID) string {
	return "sandbox:opensandbox-lock:" + userID.String() + ":" + scopeID.String()
}

func (r *OpenSandboxRunner) effectiveTimeout(requestedMS int64) time.Duration {
	timeout := r.config.Timeout
	if requestedMS > 0 {
		requested := time.Duration(requestedMS) * time.Millisecond
		if requested > 0 && requested < timeout {
			timeout = requested
		}
	}
	if timeout <= 0 {
		timeout = defaultOpenSandboxTimeout
	}
	return timeout
}

// acquireBudget 是单次创建/连接沙箱的总预算，与工具执行超时相互独立。
func (r *OpenSandboxRunner) acquireBudget() time.Duration {
	return r.config.ReadyTimeout + openSandboxAcquireSlack
}

func (r *OpenSandboxRunner) acquireSandbox(ctx context.Context, userID, scopeID uuid.UUID) (openSandboxInstance, error) {
	if instance := r.cachedInstance(ctx, userID, scopeID); instance != nil {
		return instance, nil
	}
	key := sessionPoolKey(userID, scopeID)
	result := r.flight.DoChan(key, func() (any, error) {
		// 与调用方上下文解耦：调用方超时或取消不会打断远端创建，避免已创建实例无人登记而泄漏；
		// 创建结果仍写入缓存与 Redis，供后续调用复用。
		createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.acquireBudget())
		defer cancel()
		return r.resolveOrCreate(createCtx, userID, scopeID)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-result:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(openSandboxInstance), nil
	}
}

// cachedInstance 返回仍有效的本地缓存实例；Redis 映射是跨副本的权威来源，被释放或替换时丢弃本地缓存。
func (r *OpenSandboxRunner) cachedInstance(ctx context.Context, userID, scopeID uuid.UUID) openSandboxInstance {
	key := sessionPoolKey(userID, scopeID)
	r.mu.Lock()
	existing := r.entries[key]
	r.mu.Unlock()
	if existing == nil || existing.instance == nil {
		return nil
	}
	if r.config.Redis != nil {
		mapped, err := r.config.Redis.Get(ctx, sessionRedisKey(userID, scopeID)).Result()
		switch {
		case errors.Is(err, redis.Nil):
			r.dropLocal(key, existing)
			return nil
		case err == nil && strings.TrimSpace(mapped) != existing.instance.ID():
			r.dropLocal(key, existing)
			return nil
		}
		// 其他 Redis 错误：沿用本地缓存，避免 Redis 抖动导致重复创建。
	}
	now := r.clock()
	r.mu.Lock()
	renewedAt := existing.renewedAt
	if current := r.entries[key]; current == existing {
		current.lastUsedAt = now
		renewedAt = current.renewedAt
	}
	r.mu.Unlock()
	if now.Sub(renewedAt) < r.config.TTL/3 {
		return existing.instance
	}
	if err := existing.instance.Renew(ctx, r.config.TTL); err != nil {
		if isOpenSandboxNotFound(err) {
			r.evict(ctx, userID, scopeID, existing.instance)
			return nil
		}
		return existing.instance
	}
	r.mu.Lock()
	if current := r.entries[key]; current == existing {
		current.renewedAt = now
		current.lastUsedAt = now
	}
	r.mu.Unlock()
	r.saveRedisMapping(ctx, userID, scopeID, existing.instance.ID())
	return existing.instance
}

func (r *OpenSandboxRunner) dropLocal(key string, stale *cachedOpenSandbox) {
	r.mu.Lock()
	if current := r.entries[key]; current == stale {
		delete(r.entries, key)
	}
	r.mu.Unlock()
	if stale != nil && stale.instance != nil {
		_ = stale.instance.Close()
	}
}

// resolveOrCreate 依次尝试：本地缓存 -> Redis 映射 -> 分布式锁保护下创建，保证多副本下同一会话只有一个沙箱。
func (r *OpenSandboxRunner) resolveOrCreate(ctx context.Context, userID, scopeID uuid.UUID) (openSandboxInstance, error) {
	key := sessionPoolKey(userID, scopeID)
	r.mu.Lock()
	if current := r.entries[key]; current != nil && current.instance != nil {
		r.mu.Unlock()
		return current.instance, nil
	}
	r.mu.Unlock()

	if instance, ok, err := r.connectMapped(ctx, userID, scopeID); err != nil || ok {
		return instance, err
	}
	if r.config.Redis != nil {
		lockKey := sessionLockKey(userID, scopeID)
		token := uuid.NewString()
		for {
			acquired, err := r.config.Redis.SetNX(ctx, lockKey, token, r.acquireBudget()).Result()
			if err != nil {
				// Redis 不可用时退化为单副本创建，仍由本地 singleflight 去重。
				break
			}
			if acquired {
				defer func() {
					_ = releaseLockScript.Run(context.WithoutCancel(ctx), r.config.Redis, []string{lockKey}, token).Err()
				}()
				// 拿到锁后复查映射，防止前一个持锁者刚写入映射就释放锁的竞态。
				if instance, ok, err := r.connectMapped(ctx, userID, scopeID); err != nil || ok {
					return instance, err
				}
				break
			}
			// 其他副本正在创建：等待其写入映射后直接连接复用。
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(openSandboxLockPoll):
			}
			if instance, ok, err := r.connectMapped(ctx, userID, scopeID); err != nil || ok {
				return instance, err
			}
		}
	}
	return r.createSandbox(ctx, userID, scopeID)
}

// connectMapped 连接 Redis 映射中的沙箱；映射失效（404）时删除映射并返回 ok=false。
func (r *OpenSandboxRunner) connectMapped(ctx context.Context, userID, scopeID uuid.UUID) (openSandboxInstance, bool, error) {
	sandboxID := r.loadRedisMapping(ctx, userID, scopeID)
	if sandboxID == "" {
		return nil, false, nil
	}
	instance, err := r.backend.Connect(ctx, sandboxID)
	if err != nil {
		if isOpenSandboxNotFound(err) {
			r.deleteRedisMapping(ctx, userID, scopeID)
			return nil, false, nil
		}
		// 非 404 失败（网络抖动等）不能贸然新建，否则会与仍存活的实例分裂出两份工作区。
		return nil, false, fmt.Errorf("connect sandbox %s: %w", sandboxID, err)
	}
	_ = instance.Renew(ctx, r.config.TTL)
	r.storeEntry(ctx, userID, scopeID, instance)
	return instance, true, nil
}

func (r *OpenSandboxRunner) createSandbox(ctx context.Context, userID, scopeID uuid.UUID) (openSandboxInstance, error) {
	ttlSeconds := int(r.config.TTL / time.Second)
	opts := opensandbox.SandboxCreateOptions{
		Image:          r.config.Image,
		TimeoutSeconds: &ttlSeconds,
		ReadyTimeout:   r.config.ReadyTimeout,
		ResourceLimits: opensandbox.ResourceLimits{
			"cpu":    r.config.CPULimit,
			"memory": r.config.MemoryLimit,
		},
		Metadata: map[string]string{
			"harness_user_id":  userID.String(),
			"harness_scope_id": scopeID.String(),
		},
		NetworkPolicy: r.buildNetworkPolicy(),
	}
	instance, err := r.backend.Create(ctx, opts)
	if err != nil {
		return nil, err
	}
	// 确保沙箱工作目录就绪，所有工具都以 WorkspaceDir 为根。
	if err := instance.CreateDirectory(ctx, r.config.WorkspaceDir, opensandbox.OctalMode(0o755)); err != nil && !isOpenSandboxAlreadyExists(err) {
		_ = instance.Kill(context.WithoutCancel(ctx))
		_ = instance.Close()
		return nil, fmt.Errorf("init sandbox workspace: %w", err)
	}
	r.storeEntry(ctx, userID, scopeID, instance)
	return instance, nil
}

// buildNetworkPolicy 始终下发显式出站策略：deny 模式按白名单放行，allow 模式按黑名单屏蔽内网与元数据地址。
func (r *OpenSandboxRunner) buildNetworkPolicy() *opensandbox.NetworkPolicy {
	policy := &opensandbox.NetworkPolicy{DefaultAction: r.config.DefaultNetworkAction}
	if policy.DefaultAction == "" {
		policy.DefaultAction = "deny"
	}
	switch policy.DefaultAction {
	case "deny":
		for _, target := range r.config.EgressAllow {
			policy.Egress = append(policy.Egress, opensandbox.NetworkRule{Action: "allow", Target: target})
		}
	case "allow":
		for _, target := range r.config.EgressDeny {
			policy.Egress = append(policy.Egress, opensandbox.NetworkRule{Action: "deny", Target: target})
		}
	}
	return policy
}

func (r *OpenSandboxRunner) storeEntry(ctx context.Context, userID, scopeID uuid.UUID, instance openSandboxInstance) {
	key := sessionPoolKey(userID, scopeID)
	now := r.clock()
	var evicted []openSandboxInstance
	r.mu.Lock()
	// 回收超过 TTL 未访问的过期本地句柄，防止 entries 无限增长泄漏 Transport 连接池。
	for k, entry := range r.entries {
		if k == key {
			continue
		}
		if entry == nil || entry.instance == nil || (!entry.lastUsedAt.IsZero() && now.Sub(entry.lastUsedAt) > r.config.TTL) {
			if entry != nil && entry.instance != nil {
				evicted = append(evicted, entry.instance)
			}
			delete(r.entries, k)
		}
	}
	if _, exists := r.entries[key]; !exists && len(r.entries) >= openSandboxMaxCachedEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, entry := range r.entries {
			ts := entry.lastUsedAt
			if ts.IsZero() {
				ts = entry.renewedAt
			}
			if oldestKey == "" || ts.Before(oldestAt) {
				oldestKey = k
				oldestAt = ts
			}
		}
		if oldestKey != "" {
			if old := r.entries[oldestKey]; old != nil && old.instance != nil {
				evicted = append(evicted, old.instance)
			}
			delete(r.entries, oldestKey)
		}
	}
	r.entries[key] = &cachedOpenSandbox{instance: instance, renewedAt: now, lastUsedAt: now}
	r.mu.Unlock()
	for _, old := range evicted {
		_ = old.Close()
	}
	r.saveRedisMapping(ctx, userID, scopeID, instance.ID())
}

// lockSandboxFile 为同一沙箱内同一路径（文件或技能目录）的并发读写/编辑/脚本执行串行化加锁，
// 使用引用计数自动回收零引用条目，既避免无界增长也绝不在持锁期间替换锁对象。
func (r *OpenSandboxRunner) lockSandboxFile(instanceID, remotePath string) func() {
	lockKey := instanceID + "\x00" + remotePath
	r.mu.Lock()
	if r.fileLocks == nil {
		r.fileLocks = make(map[string]*refCountedMutex)
	}
	entry, ok := r.fileLocks[lockKey]
	if !ok {
		entry = &refCountedMutex{}
		r.fileLocks[lockKey] = entry
	}
	entry.refs++
	r.mu.Unlock()
	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			r.mu.Lock()
			entry.refs--
			if entry.refs == 0 && r.fileLocks[lockKey] == entry {
				delete(r.fileLocks, lockKey)
			}
			r.mu.Unlock()
		})
	}
}

// rejectWorkspaceSymlink 拒绝把工作区内指向外部路径的符号链接作为读写目标。
func rejectWorkspaceSymlink(info opensandbox.FileInfo) error {
	kind := strings.ToLower(strings.TrimSpace(info.Type))
	if kind == "symlink" || kind == "link" {
		return fmt.Errorf("symlink access is not allowed")
	}
	return nil
}

// inspectWorkspacePath 逐级检查工作区内父目录与目标路径是否存在符号链接；
// 非 404 的底层错误失败关闭，避免元数据查询故障静默绕过符号链接校验。
func (r *OpenSandboxRunner) inspectWorkspacePath(ctx context.Context, instance openSandboxInstance, remote string) (opensandbox.FileInfo, bool, error) {
	ws := strings.TrimRight(r.config.WorkspaceDir, "/")
	rel := strings.TrimPrefix(remote, ws)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return opensandbox.FileInfo{}, false, nil
	}
	parts := strings.Split(rel, "/")
	cur := ws
	var leafInfo opensandbox.FileInfo
	leafFound := false
	for i, part := range parts {
		cur = path.Join(cur, part)
		infoMap, err := instance.GetFileInfo(ctx, cur)
		if err != nil {
			if isOpenSandboxNotFound(err) {
				if i == len(parts)-1 {
					return opensandbox.FileInfo{}, false, nil
				}
				continue
			}
			return opensandbox.FileInfo{}, false, fmt.Errorf("%w: %w: inspect workspace path: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
		}
		if info, ok := infoMap[cur]; ok {
			if symErr := rejectWorkspaceSymlink(info); symErr != nil {
				return opensandbox.FileInfo{}, false, symErr
			}
			if i == len(parts)-1 {
				leafInfo = info
				leafFound = true
			}
		}
	}
	return leafInfo, leafFound, nil
}

func (r *OpenSandboxRunner) evict(ctx context.Context, userID, scopeID uuid.UUID, stale openSandboxInstance) {
	key := sessionPoolKey(userID, scopeID)
	r.mu.Lock()
	if current := r.entries[key]; current != nil && current.instance == stale {
		delete(r.entries, key)
	}
	r.mu.Unlock()
	if stale != nil {
		_ = stale.Close()
		// 仅当映射仍指向该失效实例时删除，避免误删其他副本刚写入的新映射。
		if r.config.Redis != nil && r.loadRedisMapping(ctx, userID, scopeID) == stale.ID() {
			r.deleteRedisMapping(ctx, userID, scopeID)
		}
		return
	}
	r.deleteRedisMapping(ctx, userID, scopeID)
}

func (r *OpenSandboxRunner) loadRedisMapping(ctx context.Context, userID, scopeID uuid.UUID) string {
	if r.config.Redis == nil {
		return ""
	}
	value, err := r.config.Redis.Get(ctx, sessionRedisKey(userID, scopeID)).Result()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

func (r *OpenSandboxRunner) saveRedisMapping(ctx context.Context, userID, scopeID uuid.UUID, sandboxID string) {
	if r.config.Redis == nil || sandboxID == "" {
		return
	}
	_ = r.config.Redis.Set(ctx, sessionRedisKey(userID, scopeID), sandboxID, r.config.TTL).Err()
}

func (r *OpenSandboxRunner) deleteRedisMapping(ctx context.Context, userID, scopeID uuid.UUID) {
	if r.config.Redis == nil {
		return
	}
	_ = r.config.Redis.Del(ctx, sessionRedisKey(userID, scopeID)).Err()
}

func (r *OpenSandboxRunner) executeBuiltinTool(ctx context.Context, instance openSandboxInstance, runID *uuid.UUID, toolName string, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	switch toolName {
	case "shell_exec":
		return r.execShell(ctx, instance, arguments, timeout)
	case "shell_bg_start":
		return r.execShellBGStart(ctx, instance, runID, arguments, timeout)
	case "shell_bg_poll":
		return r.execShellBGPoll(ctx, instance, arguments, timeout)
	case "shell_bg_kill":
		return r.execShellBGKill(ctx, instance, arguments, timeout)
	case "http_request":
		return r.execHTTP(ctx, instance, arguments, timeout)
	case "fs_read_file":
		return r.execReadFile(ctx, instance, arguments)
	case "fs_write_file":
		return r.execWriteFile(ctx, instance, arguments)
	case "fs_edit_file":
		return r.execEditFile(ctx, instance, arguments)
	case "fs_list_dir":
		return r.execListDir(ctx, instance, arguments)
	case "fs_glob":
		return r.execGlob(ctx, instance, arguments)
	case "fs_grep":
		return r.execGrep(ctx, instance, arguments, timeout)
	default:
		return Response{ErrorCode: "tool_business_error", Message: fmt.Sprintf("unsupported sandbox tool: %s", toolName)}, nil
	}
}

func (r *OpenSandboxRunner) execShell(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	var args struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	commandText := strings.TrimSpace(args.Command)
	if commandText == "" {
		return businessError("command is required"), nil
	}
	effective := capTimeoutSeconds(timeout, args.TimeoutSeconds)
	started := r.clock()
	execution, err := instance.RunCommand(ctx, opensandbox.RunCommandRequest{
		Command: commandText,
		Cwd:     r.config.WorkspaceDir,
		Timeout: effective.Milliseconds(),
	})
	return r.formatCommandResponse(ctx, execution, err, started, nil)
}

func (r *OpenSandboxRunner) executeSkillScript(ctx context.Context, instance openSandboxInstance, target *SkillScriptTarget, timeout time.Duration) (Response, error) {
	if target.SkillID == uuid.Nil || strings.TrimSpace(target.ScriptPath) == "" || strings.TrimSpace(target.Interpreter) == "" {
		return businessError("skill_id, script_path and interpreter are required"), nil
	}
	skillRoot := path.Join(r.config.WorkspaceDir, ".skills", target.SkillID.String())
	scriptRemote, scriptRel, err := r.resolveSubPath(skillRoot, target.ScriptPath)
	if err != nil {
		return businessError("%v", err), nil
	}
	// 同一沙箱内并发执行同一 Skill 时串行化，防止并行调用互相 DeleteDirectory 破坏正在上传或执行的脚本目录。
	unlockSkill := r.lockSandboxFile(instance.ID(), skillRoot)
	defer unlockSkill()
	// 每次执行前清空技能目录后全量重传：模型可通过 shell_exec 在同一沙箱内篡改或植入文件（如同名模块），
	// 不清理就无法保证执行的是已审核的技能包内容。
	if err := instance.DeleteDirectory(ctx, skillRoot); err != nil && !isOpenSandboxNotFound(err) {
		return Response{}, fmt.Errorf("%w: %w: reset skill dir: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
	} else if err != nil && !r.instanceAlive(ctx, instance) {
		return Response{}, fmt.Errorf("%w: %w: %w", ErrSandboxUnavailable, errSandboxMissing, err)
	}
	// 创建技能根目录及全部子目录，并将技能包文件批量上传到沙箱内隔离目录。
	dirs := map[string]struct{}{skillRoot: {}}
	entries := make([]opensandbox.UploadFileEntry, 0, len(target.Files))
	for _, file := range target.Files {
		remoteFile, _, pathErr := r.resolveSubPath(skillRoot, file.Path)
		if pathErr != nil {
			return businessError("invalid skill file path %q: %v", file.Path, pathErr), nil
		}
		dir := path.Dir(remoteFile)
		if dir != "." && dir != "/" {
			dirs[dir] = struct{}{}
		}
		mode := file.Mode
		if mode <= 0 {
			mode = opensandbox.OctalMode(0o644)
		} else {
			mode = opensandbox.OctalMode(os.FileMode(mode))
		}
		entries = append(entries, opensandbox.UploadFileEntry{
			File: bytes.NewReader(file.Content),
			Options: opensandbox.UploadFileOptions{
				FileName: path.Base(remoteFile),
				Metadata: opensandbox.FileMetadata{Path: remoteFile, Mode: mode},
			},
		})
	}
	dirList := make([]string, 0, len(dirs))
	for dir := range dirs {
		dirList = append(dirList, dir)
	}
	sort.Strings(dirList)
	for _, dir := range dirList {
		if err := instance.CreateDirectory(ctx, dir, opensandbox.OctalMode(0o755)); err != nil && !isOpenSandboxAlreadyExists(err) {
			return Response{}, fmt.Errorf("%w: %w: prepare skill dir: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
		}
	}
	if len(entries) > 0 {
		if err := instance.UploadFiles(ctx, entries); err != nil {
			return Response{}, fmt.Errorf("%w: %w: upload skill bundle: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
		}
	}

	argv := make([]string, 0, 2+len(target.Args))
	argv = append(argv, target.Interpreter, scriptRemote)
	argv = append(argv, target.Args...)
	started := r.clock()
	execution, err := instance.RunCommand(ctx, opensandbox.RunCommandRequest{
		Argv:    argv,
		Cwd:     skillRoot,
		Timeout: timeout.Milliseconds(),
		Envs: map[string]string{
			"HOME": skillRoot,
			"TZ":   "Asia/Shanghai",
			"LANG": "C.UTF-8",
		},
	})
	return r.formatCommandResponse(ctx, execution, err, started, map[string]any{
		"skill": target.SkillName,
		"path":  scriptRel,
	})
}

func (r *OpenSandboxRunner) formatCommandResponse(ctx context.Context, execution *opensandbox.Execution, runErr error, started time.Time, extra map[string]any) (Response, error) {
	combined, truncated := collectExecutionOutput(execution, r.config.MaxOutputBytes)
	durationMS := r.clock().Sub(started).Milliseconds()
	payload := map[string]any{
		"status":      "ok",
		"exit_code":   0,
		"duration_ms": durationMS,
		"truncated":   truncated,
		"output":      combined,
	}
	for k, v := range extra {
		payload[k] = v
	}

	// 命令派发后出现非 404 的传输/SSE 断流/execd 5xx/超时/取消，副作用均未知，必须上报 ErrToolOutcomeUnknown 进入对账。
	// 仅 404 交由上层 sandboxGone 判定是否为沙箱已回收（未执行可重建重试一次）。
	if runErr != nil {
		if isOpenSandboxNotFound(runErr) {
			return Response{}, fmt.Errorf("%w: %w", ErrSandboxUnavailable, runErr)
		}
		status := "error"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || isOpenSandboxTimeoutError(runErr) {
			status = "timeout"
		} else if ctx.Err() != nil {
			status = "cancelled"
		}
		payload["status"] = status
		payload["exit_code"] = -1
		payload["error"] = runErr.Error()
		encoded, _ := json.Marshal(payload)
		return Response{Output: encoded}, fmt.Errorf("%w: %w: %w", ErrToolOutcomeUnknown, ErrSandboxUnavailable, runErr)
	}

	if execution != nil && execution.Error != nil {
		if strings.EqualFold(execution.Error.Name, "CommandTimeout") {
			payload["status"] = "timeout"
			payload["exit_code"] = -1
			payload["error"] = execution.Error.Value
			encoded, _ := json.Marshal(payload)
			return Response{Output: encoded}, fmt.Errorf("%w: command timed out inside sandbox", ErrToolOutcomeUnknown)
		}
		exitCode := -1
		if execution.ExitCode != nil {
			exitCode = *execution.ExitCode
		} else if execution.Error.ExitCode != nil {
			exitCode = *execution.Error.ExitCode
		}
		payload["status"] = "failed"
		payload["exit_code"] = exitCode
		if execution.Error.Value != "" {
			payload["error"] = execution.Error.Value
		}
		return marshalResponse(payload)
	}

	if execution != nil && execution.ExitCode != nil && *execution.ExitCode != 0 {
		payload["status"] = "failed"
		payload["exit_code"] = *execution.ExitCode
	}
	return marshalResponse(payload)
}

func (r *OpenSandboxRunner) execReadFile(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage) (Response, error) {
	var args struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	remote, rel, err := r.resolveWorkspacePath(args.Path)
	if err != nil {
		return businessError("%v", err), nil
	}
	var sizeBytes int64
	if info, exists, inspectErr := r.inspectWorkspacePath(ctx, instance, remote); inspectErr != nil {
		if errors.Is(inspectErr, ErrSandboxUnavailable) {
			return Response{}, inspectErr
		}
		return businessError("%v", inspectErr), nil
	} else if exists && info.Size > 0 {
		sizeBytes = info.Size
	}
	body, err := instance.DownloadFile(ctx, remote)
	if err != nil {
		if isOpenSandboxNotFound(err) {
			return r.notFoundResult(ctx, instance, err, "read file: not found: %s", rel)
		}
		return businessError("read file: %v", err), nil
	}
	defer func() { _ = body.Close() }()

	data, err := io.ReadAll(io.LimitReader(body, int64(r.config.MaxReadBytes)+1))
	if err != nil {
		return Response{}, fmt.Errorf("%w: read sandbox file: %w", ErrSandboxUnavailable, err)
	}
	truncated := len(data) > r.config.MaxReadBytes
	if truncated {
		data = data[:r.config.MaxReadBytes]
	}
	probe := data
	if len(probe) > 8192 {
		probe = probe[:8192]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return businessError("file appears to be binary; use fs_grep for text search"), nil
	}
	content := strings.ToValidUTF8(string(data), "\uFFFD")
	lines := strings.Split(content, "\n")
	total := len(lines)
	offset := args.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	limit := args.Limit
	if limit <= 0 {
		limit = openSandboxDefaultReadLines
	} else if limit > openSandboxMaxReadLines {
		limit = openSandboxMaxReadLines
	}
	end := offset + limit
	if end > total {
		end = total
	}
	if sizeBytes == 0 {
		sizeBytes = int64(len(data))
	}
	return marshalResponse(map[string]any{
		"path": rel, "size_bytes": sizeBytes, "truncated": truncated,
		"offset": offset, "limit": limit, "total_lines": total, "total_lines_partial": truncated,
		"content": strings.Join(lines[offset:end], "\n"),
	})
}

func (r *OpenSandboxRunner) execWriteFile(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage) (Response, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	if strings.TrimSpace(args.Path) == "" {
		return businessError("path is required"), nil
	}
	if len(args.Content) > r.config.MaxWriteBytes {
		return businessError("content exceeds the write limit of %d bytes", r.config.MaxWriteBytes), nil
	}
	remote, rel, err := r.resolveWorkspacePath(args.Path)
	if err != nil {
		return businessError("%v", err), nil
	}
	unlock := r.lockSandboxFile(instance.ID(), remote)
	defer unlock()

	created := true
	mode := opensandbox.OctalMode(0o644)
	if info, exists, inspectErr := r.inspectWorkspacePath(ctx, instance, remote); inspectErr != nil {
		if errors.Is(inspectErr, ErrSandboxUnavailable) {
			return Response{}, inspectErr
		}
		return businessError("%v", inspectErr), nil
	} else if exists {
		created = false
		if info.Mode > 0 {
			mode = info.Mode
		}
	}
	parent := path.Dir(remote)
	if parent != r.config.WorkspaceDir && strings.HasPrefix(parent, r.config.WorkspaceDir+"/") {
		if err := instance.CreateDirectory(ctx, parent, opensandbox.OctalMode(0o755)); err != nil && !isOpenSandboxAlreadyExists(err) {
			return Response{}, fmt.Errorf("%w: %w: create parent dir: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
		}
	}
	if err := instance.UploadFiles(ctx, []opensandbox.UploadFileEntry{{
		File: strings.NewReader(args.Content),
		Options: opensandbox.UploadFileOptions{
			FileName: path.Base(remote),
			Metadata: opensandbox.FileMetadata{Path: remote, Mode: mode},
		},
	}}); err != nil {
		if isOpenSandboxNotFound(err) {
			return Response{}, fmt.Errorf("%w: write sandbox file: %w", ErrSandboxUnavailable, err)
		}
		return Response{}, fmt.Errorf("%w: %w: write sandbox file: %w", ErrToolOutcomeUnknown, ErrSandboxUnavailable, err)
	}
	return marshalResponse(map[string]any{
		"path": rel, "bytes_written": len(args.Content), "created": created,
	})
}

func (r *OpenSandboxRunner) execEditFile(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage) (Response, error) {
	var args struct {
		Path       string `json:"path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	if args.OldString == "" {
		return businessError("old_string is required"), nil
	}
	remote, rel, err := r.resolveWorkspacePath(args.Path)
	if err != nil {
		return businessError("%v", err), nil
	}
	unlock := r.lockSandboxFile(instance.ID(), remote)
	defer unlock()

	mode := opensandbox.OctalMode(0o644)
	if info, exists, inspectErr := r.inspectWorkspacePath(ctx, instance, remote); inspectErr != nil {
		if errors.Is(inspectErr, ErrSandboxUnavailable) {
			return Response{}, inspectErr
		}
		return businessError("%v", inspectErr), nil
	} else if exists && info.Mode > 0 {
		mode = info.Mode
	}
	body, err := instance.DownloadFile(ctx, remote)
	if err != nil {
		return r.notFoundResult(ctx, instance, err, "edit file: %v", err)
	}
	defer func() { _ = body.Close() }()

	data, err := io.ReadAll(io.LimitReader(body, int64(r.config.MaxWriteBytes)+1))
	if err != nil {
		return Response{}, fmt.Errorf("%w: read sandbox file for edit: %w", ErrSandboxUnavailable, err)
	}
	if len(data) > r.config.MaxWriteBytes {
		return businessError("file exceeds the edit limit of %d bytes", r.config.MaxWriteBytes), nil
	}
	original := string(data)
	count := strings.Count(original, args.OldString)
	if count == 0 {
		return businessError("old_string was not found"), nil
	}
	if count > 1 && !args.ReplaceAll {
		return businessError("old_string matches %d locations; set replace_all or narrow the match", count), nil
	}
	updated := original
	if args.ReplaceAll {
		updated = strings.ReplaceAll(original, args.OldString, args.NewString)
	} else {
		updated = strings.Replace(original, args.OldString, args.NewString, 1)
	}
	if len(updated) > r.config.MaxWriteBytes {
		return businessError("edited content exceeds the write limit of %d bytes", r.config.MaxWriteBytes), nil
	}
	if err := instance.UploadFiles(ctx, []opensandbox.UploadFileEntry{{
		File: strings.NewReader(updated),
		Options: opensandbox.UploadFileOptions{
			FileName: path.Base(remote),
			Metadata: opensandbox.FileMetadata{Path: remote, Mode: mode},
		},
	}}); err != nil {
		if isOpenSandboxNotFound(err) {
			return Response{}, fmt.Errorf("%w: upload edited file: %w", ErrSandboxUnavailable, err)
		}
		return Response{}, fmt.Errorf("%w: %w: upload edited file: %w", ErrToolOutcomeUnknown, ErrSandboxUnavailable, err)
	}
	return marshalResponse(map[string]any{
		"path": rel, "replacements": count, "bytes_written": len(updated),
	})
}

func (r *OpenSandboxRunner) execListDir(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage) (Response, error) {
	var args struct {
		Path string `json:"path"`
	}
	if len(arguments) > 0 {
		if err := json.Unmarshal(arguments, &args); err != nil {
			return businessError("invalid arguments: %v", err), nil
		}
	}
	remote, rel, err := r.resolveWorkspacePath(args.Path)
	if err != nil {
		return businessError("%v", err), nil
	}
	items, err := instance.ListDirectory(ctx, remote)
	if err != nil {
		return r.notFoundResult(ctx, instance, err, "list directory: %v", err)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	entries := make([]map[string]any, 0, min(len(items), r.config.MaxResults))
	truncated := false
	for _, item := range items {
		if len(entries) >= r.config.MaxResults {
			truncated = true
			break
		}
		itemRel := strings.TrimPrefix(path.Clean(item.Path), r.config.WorkspaceDir)
		itemRel = strings.TrimPrefix(itemRel, "/")
		if itemRel == "" || itemRel == rel {
			continue
		}
		kind := "file"
		switch strings.ToLower(item.Type) {
		case "dir", "directory":
			kind = "dir"
		case "symlink", "link":
			kind = "symlink"
		}
		entries = append(entries, map[string]any{
			"name": path.Base(itemRel), "path": itemRel, "type": kind, "size_bytes": item.Size,
		})
	}
	return marshalResponse(map[string]any{"path": rel, "entries": entries, "truncated": truncated})
}

func (r *OpenSandboxRunner) execGlob(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage) (Response, error) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	pattern := strings.TrimSpace(args.Pattern)
	if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "..") {
		return businessError("glob pattern must be a safe relative pattern"), nil
	}
	remote, rel, err := r.resolveWorkspacePath(args.Path)
	if err != nil {
		return businessError("%v", err), nil
	}
	items, err := instance.SearchFiles(ctx, remote, pattern)
	if err != nil {
		return r.notFoundResult(ctx, instance, err, "glob files: %v", err)
	}
	matches := make([]string, 0, min(len(items), r.config.MaxResults))
	truncated := false
	for _, item := range items {
		if len(matches) >= r.config.MaxResults {
			truncated = true
			break
		}
		itemRel := strings.TrimPrefix(path.Clean(item.Path), r.config.WorkspaceDir)
		itemRel = strings.TrimPrefix(itemRel, "/")
		if itemRel != "" {
			matches = append(matches, itemRel)
		}
	}
	sort.Strings(matches)
	return marshalResponse(map[string]any{"pattern": pattern, "path": rel, "matches": matches, "truncated": truncated})
}

const sandboxGrepPythonScript = `import fnmatch, json, os, re, sys
cfg = json.loads(os.environ["HARNESS_GREP_CFG"])
root = os.path.realpath(cfg["root"])
base = cfg["base"]
pattern = cfg["pattern"]
glob_pat = (cfg.get("glob") or "").strip()
literal = cfg["literal"]
case_insensitive = cfg["case_insensitive"]
max_results = cfg["max_results"]
max_file = cfg["max_file_bytes"]
ignore_dirs = {".skills", ".git", "node_modules", "vendor", "dist", "build", ".next", "__pycache__"}
flags = re.IGNORECASE if case_insensitive else 0
try:
    rx = re.compile(re.escape(pattern) if literal else pattern, flags)
except re.error as exc:
    print(json.dumps({"error": "invalid regular expression: %s" % exc}, ensure_ascii=False))
    sys.exit(0)
matches = []
truncated = False
def within_root(fpath):
    try:
        real = os.path.realpath(fpath)
        return real == root or real.startswith(root + os.sep)
    except OSError:
        return False
def matches_glob(fpath, rel):
    if not glob_pat:
        return True
    name = os.path.basename(fpath)
    return fnmatch.fnmatch(name, glob_pat) or fnmatch.fnmatch(rel, glob_pat)
def scan_file(fpath):
    global truncated
    if os.path.islink(fpath) or not within_root(fpath):
        return
    rel = os.path.relpath(fpath, root).replace(os.sep, "/")
    if not matches_glob(fpath, rel):
        return
    try:
        if os.path.getsize(fpath) > max_file:
            return
        with open(fpath, "rb") as fh:
            raw = fh.read(max_file)
        if b"\x00" in raw[:8192]:
            return
        text = raw.decode("utf-8", errors="replace")
    except OSError:
        return
    for idx, line in enumerate(text.splitlines(), 1):
        if rx.search(line):
            matches.append({"path": rel, "line": idx, "text": line[:400]})
            if len(matches) >= max_results:
                truncated = True
                return
if os.path.isfile(base):
    scan_file(base)
else:
    for dirpath, dirnames, filenames in os.walk(base):
        dirnames[:] = sorted(d for d in dirnames if d not in ignore_dirs and not os.path.islink(os.path.join(dirpath, d)))
        for fname in sorted(filenames):
            fpath = os.path.join(dirpath, fname)
            if os.path.islink(fpath):
                continue
            scan_file(fpath)
            if truncated:
                break
        if truncated:
            break
print(json.dumps({"pattern": pattern, "path": cfg["rel"], "matches": matches, "truncated": truncated}, ensure_ascii=False))`

func (r *OpenSandboxRunner) execGrep(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	var args struct {
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		Glob            string `json:"glob"`
		Literal         bool   `json:"literal"`
		CaseInsensitive bool   `json:"case_insensitive"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	if args.Pattern == "" {
		return businessError("pattern is required"), nil
	}
	// 正则由沙箱内 Python re 编译与执行（语法以 Python 为准）；限制长度并依赖命令超时兜底灾难性回溯。
	if len(args.Pattern) > openSandboxMaxGrepPatternBytes || strings.ContainsRune(args.Pattern, 0) {
		return businessError("pattern must be at most %d bytes", openSandboxMaxGrepPatternBytes), nil
	}
	remote, rel, err := r.resolveWorkspacePath(args.Path)
	if err != nil {
		return businessError("%v", err), nil
	}
	cfgJSON, _ := json.Marshal(map[string]any{
		"root":             r.config.WorkspaceDir,
		"base":             remote,
		"rel":              rel,
		"pattern":          args.Pattern,
		"glob":             strings.TrimSpace(args.Glob),
		"literal":          args.Literal,
		"case_insensitive": args.CaseInsensitive,
		"max_results":      r.config.MaxResults,
		"max_file_bytes":   r.config.MaxReadBytes,
	})
	execution, err := instance.RunCommand(ctx, opensandbox.RunCommandRequest{
		Argv:    []string{"python3", "-c", sandboxGrepPythonScript},
		Cwd:     r.config.WorkspaceDir,
		Timeout: timeout.Milliseconds(),
		Envs:    map[string]string{"HARNESS_GREP_CFG": string(cfgJSON)},
	})
	if err != nil {
		return Response{}, fmt.Errorf("%w: grep in sandbox: %w", ErrSandboxUnavailable, err)
	}
	// fs_grep 只读无副作用：超时作为业务错误回填模型，提示收窄范围或简化表达式。
	if execution != nil && execution.Error != nil && strings.EqualFold(execution.Error.Name, "CommandTimeout") {
		return businessError("grep timed out; narrow the path or simplify the pattern"), nil
	}
	raw := strings.TrimSpace(execution.Text())
	if !json.Valid([]byte(raw)) {
		return businessError("grep failed inside sandbox: %s", truncateUTF8(collectRawError(execution), 256)), nil
	}
	var probe struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &probe) == nil && probe.Error != "" {
		return businessError("%s", truncateUTF8(probe.Error, 256)), nil
	}
	return Response{Output: json.RawMessage(raw)}, nil
}

const sandboxHTTPPythonScript = `import json, os, socket, sys, time, urllib.parse, urllib.request, urllib.error
cfg = json.loads(os.environ["HARNESS_HTTP_CFG"])
started = time.monotonic()
SENSITIVE_HEADERS = {"authorization", "proxy-authorization", "cookie", "x-api-key", "x-auth-token"}
def origin_of(u):
    p = urllib.parse.urlparse(u)
    scheme = (p.scheme or "").lower()
    host = (p.hostname or "").lower()
    port = p.port or (443 if scheme == "https" else 80)
    return (scheme, host, port)
class LimitedRedirect(urllib.request.HTTPRedirectHandler):
    def __init__(self, limit):
        self.limit = limit
        self.count = 0
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        self.count += 1
        if self.count > self.limit:
            raise urllib.error.URLError("too many redirects")
        next_req = super().redirect_request(req, fp, code, msg, headers, newurl)
        if next_req is not None and origin_of(req.full_url) != origin_of(newurl):
            for k in list(next_req.headers.keys()):
                if k.lower() in SENSITIVE_HEADERS:
                    del next_req.headers[k]
            for k in list(next_req.unredirected_hdrs.keys()):
                if k.lower() in SENSITIVE_HEADERS:
                    del next_req.unredirected_hdrs[k]
        return next_req
opener = urllib.request.build_opener(LimitedRedirect(cfg["max_redirects"]))
data = cfg["body"].encode("utf-8") if cfg["body"] else None
req = urllib.request.Request(cfg["url"], data=data, method=cfg["method"], headers=cfg["headers"])
status_code = 0
final_url = cfg["url"]
resp_headers = {}
raw_body = b""
try:
    with opener.open(req, timeout=cfg["timeout_seconds"]) as resp:
        status_code = resp.status
        final_url = resp.geturl()
        resp_headers = {k: v for k, v in list(resp.headers.items())[:32]}
        raw_body = resp.read(cfg["max_response_bytes"] + 1)
except urllib.error.HTTPError as exc:
    status_code = exc.code
    final_url = exc.geturl()
    resp_headers = {k: v for k, v in list(exc.headers.items())[:32]}
    raw_body = exc.read(cfg["max_response_bytes"] + 1)
except (TimeoutError, socket.timeout) as exc:
    print(json.dumps({"timeout": True, "error": str(exc)}, ensure_ascii=False))
    sys.exit(0)
except urllib.error.URLError as exc:
    reason = getattr(exc, "reason", None)
    if isinstance(reason, (TimeoutError, socket.timeout)) or "timed out" in str(reason).lower():
        print(json.dumps({"timeout": True, "error": str(reason)}, ensure_ascii=False))
        sys.exit(0)
    raise
truncated = len(raw_body) > cfg["max_response_bytes"]
if truncated:
    raw_body = raw_body[:cfg["max_response_bytes"]]
body_text = raw_body.decode("utf-8", errors="replace")
max_json = int(cfg.get("max_json_bytes", 0))
def encode_payload(text, is_trunc):
    return json.dumps({
        "status_code": status_code,
        "url": final_url,
        "headers": resp_headers,
        "body": text,
        "truncated": is_trunc,
        "duration_ms": int((time.monotonic() - started) * 1000),
    }, ensure_ascii=False)
encoded = encode_payload(body_text, truncated)
if max_json > 0 and len(encoded.encode("utf-8")) > max_json:
    truncated = True
    lo, hi = 0, len(body_text)
    best = encode_payload("", True)
    while lo <= hi:
        mid = (lo + hi) // 2
        cand = encode_payload(body_text[:mid], True)
        if len(cand.encode("utf-8")) <= max_json:
            best = cand
            lo = mid + 1
        else:
            hi = mid - 1
    encoded = best
print(encoded)`

func (r *OpenSandboxRunner) execHTTP(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	var args struct {
		Method         string            `json:"method"`
		URL            string            `json:"url"`
		Headers        map[string]string `json:"headers"`
		Body           string            `json:"body"`
		TimeoutSeconds int               `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
	default:
		return businessError("unsupported http method: %s", method), nil
	}
	parsed, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return businessError("url must be a valid http(s) URL"), nil
	}
	if len(args.Headers) > openSandboxMaxHTTPHeaders {
		return businessError("too many request headers: %d", len(args.Headers)), nil
	}
	headerBytes := 0
	cleanHeaders := make(map[string]string, len(args.Headers))
	for k, v := range args.Headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return businessError("request header is invalid"), nil
		}
		headerBytes += len(k) + len(v)
		cleanHeaders[k] = v
	}
	if headerBytes > openSandboxMaxHTTPHeaderBytes {
		return businessError("request headers exceed the size limit"), nil
	}
	effective := capTimeoutSeconds(timeout, args.TimeoutSeconds)
	// 预留 JSON 包装与转义开销，确保输出永不突破 sandboxrunner 1 MiB 响应上限或 1280 KiB stdout 截断导致非法 JSON。
	maxJSONBytes := int(r.config.MaxResponseBytes) - 64*1024
	if maxJSONBytes < 64*1024 {
		maxJSONBytes = int(r.config.MaxResponseBytes)
	}
	if maxJSONBytes > 768*1024 {
		maxJSONBytes = 768 * 1024
	}
	cfgJSON, _ := json.Marshal(map[string]any{
		"method":             method,
		"url":                parsed.String(),
		"headers":            cleanHeaders,
		"body":               args.Body,
		"timeout_seconds":    max(1, int(effective/time.Second)),
		"max_response_bytes": r.config.MaxResponseBytes,
		"max_json_bytes":     maxJSONBytes,
		"max_redirects":      openSandboxMaxRedirects,
	})
	execution, err := instance.RunCommand(ctx, opensandbox.RunCommandRequest{
		Argv:    []string{"python3", "-c", sandboxHTTPPythonScript},
		Cwd:     r.config.WorkspaceDir,
		Timeout: effective.Milliseconds(),
		Envs:    map[string]string{"HARNESS_HTTP_CFG": string(cfgJSON)},
	})
	readOnlyMethod := method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
	if err != nil {
		if isOpenSandboxNotFound(err) {
			return Response{}, fmt.Errorf("%w: http request in sandbox: %w", ErrSandboxUnavailable, err)
		}
		if !readOnlyMethod {
			return Response{}, fmt.Errorf("%w: %w: %w", ErrToolOutcomeUnknown, ErrSandboxUnavailable, err)
		}
		return Response{}, fmt.Errorf("%w: %w: http request in sandbox: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
	}
	if execution != nil && execution.Error != nil {
		if strings.EqualFold(execution.Error.Name, "CommandTimeout") {
			return Response{}, fmt.Errorf("%w: http_request timed out inside sandbox", ErrToolOutcomeUnknown)
		}
		return businessError("http_request failed: %s", truncateUTF8(collectRawError(execution), 256)), nil
	}
	raw := strings.TrimSpace(execution.Text())
	if !json.Valid([]byte(raw)) {
		return businessError("http_request returned invalid output: %s", truncateUTF8(collectRawError(execution), 256)), nil
	}
	var timeoutProbe struct {
		Timeout bool `json:"timeout"`
	}
	if json.Unmarshal([]byte(raw), &timeoutProbe) == nil && timeoutProbe.Timeout {
		// Python urllib 读超时代表请求可能已送达服务端产生副作用，必须上报 ErrToolOutcomeUnknown 禁止静默重放。
		return Response{}, fmt.Errorf("%w: http_request timed out inside sandbox", ErrToolOutcomeUnknown)
	}
	return Response{Output: json.RawMessage(raw)}, nil
}

func (r *OpenSandboxRunner) resolveWorkspacePath(raw string) (string, string, error) {
	return r.resolveSubPath(r.config.WorkspaceDir, raw)
}

func (r *OpenSandboxRunner) resolveSubPath(root, raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return root, ".", nil
	}
	if strings.HasPrefix(trimmed, "/") || strings.ContainsRune(trimmed, 0) || strings.Contains(trimmed, "\\") {
		return "", "", fmt.Errorf("path must be a relative path inside the workspace")
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "", fmt.Errorf("path escapes workspace boundary")
	}
	if cleaned == "." {
		return root, ".", nil
	}
	joined := path.Join(root, cleaned)
	if joined != root && !strings.HasPrefix(joined, root+"/") {
		return "", "", fmt.Errorf("path escapes workspace boundary")
	}
	return joined, cleaned, nil
}

func capTimeoutSeconds(base time.Duration, requestedSeconds int) time.Duration {
	if requestedSeconds > 0 {
		requested := time.Duration(requestedSeconds) * time.Second
		if requested < base {
			base = requested
		}
	}
	if base <= 0 {
		return 30 * time.Second
	}
	return base
}

func collectExecutionOutput(execution *opensandbox.Execution, maxBytes int) (string, bool) {
	if execution == nil {
		return "", false
	}
	var b strings.Builder
	writePart := func(text string) {
		if text == "" {
			return
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") && !strings.HasSuffix(b.String(), "\r") {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	if stdout := execution.Text(); stdout != "" {
		writePart(stdout)
	}
	for _, msg := range execution.Stderr {
		writePart(msg.Text)
	}
	raw := strings.ToValidUTF8(b.String(), "\uFFFD")
	if len(raw) <= maxBytes {
		return raw, false
	}
	return truncateUTF8(raw, maxBytes), true
}

func collectRawError(execution *opensandbox.Execution) string {
	if execution == nil {
		return "unknown sandbox error"
	}
	if execution.Error != nil && strings.TrimSpace(execution.Error.Value) != "" {
		return execution.Error.Value
	}
	if len(execution.Stderr) > 0 {
		var parts []string
		for _, msg := range execution.Stderr {
			parts = append(parts, msg.Text)
		}
		return strings.Join(parts, "\n")
	}
	return execution.Text()
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	trimmed := s[:maxBytes]
	return strings.ToValidUTF8(trimmed, "")
}

func marshalResponse(payload map[string]any) (Response, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return Response{}, fmt.Errorf("%w: encode sandbox response: %v", ErrSandboxUnavailable, err)
	}
	return Response{Output: encoded}, nil
}

func businessError(format string, args ...any) Response {
	return Response{
		ErrorCode: "tool_business_error",
		Message:   fmt.Sprintf(format, args...),
	}
}

func isOpenSandboxNotFound(err error) bool {
	if err == nil {
		return false
	}
	// 仅信任 SDK 结构化错误的状态码，不再按错误文本匹配，避免把脚本输出里的 "not found" 误判为沙箱回收。
	var apiErr *opensandbox.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusGone
	}
	return false
}

func isOpenSandboxAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *opensandbox.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "already exists") || strings.Contains(lower, "file exists")
}

func isOpenSandboxTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *opensandbox.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusRequestTimeout || apiErr.StatusCode == http.StatusGatewayTimeout
	}
	return errors.Is(err, context.DeadlineExceeded)
}

var _ LifecycleRunner = (*OpenSandboxRunner)(nil)
