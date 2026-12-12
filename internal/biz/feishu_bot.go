package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// FeishuBotStatus 飞书机器人启停状态。
type FeishuBotStatus string

const (
	// FeishuBotEnabled 机器人可用，可被助手绑定并接收事件。
	FeishuBotEnabled FeishuBotStatus = "enabled"
	// FeishuBotDisabled 机器人已停用，不再路由事件。
	FeishuBotDisabled FeishuBotStatus = "disabled"
)

// FeishuBotSecret 是机器人应用凭据明文，只在写入、验签和显式授权查看路径短暂存在，绝不落库；普通查询不返回。
type FeishuBotSecret struct {
	// AppSecret 飞书应用 App Secret。
	AppSecret string `json:"app_secret"`
	// VerificationToken 事件订阅 Verification Token，可为空。
	VerificationToken string `json:"verification_token"`
	// EncryptKey 事件加密密钥，可为空表示飞书不加密事件体。
	EncryptKey string `json:"encrypt_key"`
}

// FeishuBot 是登记的飞书机器人配置，仅保存凭据密文与元数据。
// 多租户 SaaS 模式下机器人归属单个用户（租户），只有归属用户与管理员可以绑定、更新或删除。
type FeishuBot struct {
	// ID 机器人唯一标识。
	ID uuid.UUID
	// Name 机器人展示名称。
	Name string
	// AppID 飞书应用 App ID，事件回执按此路由。
	AppID string
	// OwnerUserID 归属用户（租户），创建后不可转移。
	OwnerUserID uuid.UUID
	// BotOpenID 机器人 open_id，用于群聊 @ 判断。
	BotOpenID string
	// KeyVersion 凭据密文对应的密钥版本。
	KeyVersion string
	// Status 启停状态。
	Status FeishuBotStatus
	// BoundUserID 绑定助手的所属用户；未绑定时为空。
	BoundUserID *uuid.UUID
	// BoundUsername 绑定助手的所属用户名。
	BoundUsername string
	// BoundAgentID 绑定助手版本 ID；未绑定时为空。
	BoundAgentID *uuid.UUID
	// BoundAgentName 绑定助手名称。
	BoundAgentName string
	// BoundAgentVersion 绑定助手版本号。
	BoundAgentVersion *int
	// CreatedAt 创建时间（UTC）。
	CreatedAt time.Time
	// UpdatedAt 最后更新时间（UTC）。
	UpdatedAt time.Time
}

// FeishuBotInput 是机器人创建/更新入参；密钥字段留空表示更新时保留原值。
type FeishuBotInput struct {
	// Name 机器人展示名称。
	Name string
	// AppID 飞书应用 App ID。
	AppID string
	// AppSecret 应用密钥，创建时必填。
	AppSecret string
	// VerificationToken 事件订阅 Verification Token；长连接模式可为空。
	VerificationToken string
	// EncryptKey 事件加密密钥；长连接模式可为空。
	EncryptKey string
	// BotOpenID 机器人 open_id。
	BotOpenID string
	// Status 启停状态。
	Status FeishuBotStatus
	// OwnerUserID 归属用户；仅管理员创建时可指定他人，普通用户创建时强制为本人。
	OwnerUserID uuid.UUID
}

// FeishuBotRepository 定义机器人配置持久化契约，写操作与审计事件同事务提交。
type FeishuBotRepository interface {
	// CreateFeishuBot 创建机器人并写入加密凭据与审计事件。
	CreateFeishuBot(ctx context.Context, actorID uuid.UUID, bot FeishuBot, credential ProviderCredential, event OutboxEvent) (FeishuBot, error)
	// UpdateFeishuBot 更新机器人；credential 为 nil 时保留原密文。
	UpdateFeishuBot(ctx context.Context, actorID uuid.UUID, bot FeishuBot, credential *ProviderCredential, event OutboxEvent) (FeishuBot, error)
	// DeleteFeishuBot 删除机器人并解除其绑定。
	DeleteFeishuBot(ctx context.Context, actorID, botID uuid.UUID, event OutboxEvent) error
	// GetFeishuBot 按 ID 读取机器人元数据，不返回凭据。
	GetFeishuBot(ctx context.Context, botID uuid.UUID) (FeishuBot, error)
	// ListFeishuBots 列出全部机器人（管理员视图）。
	ListFeishuBots(ctx context.Context) ([]FeishuBot, error)
	// ListFeishuBotsForUser 列出归属指定用户的机器人（租户视图）。
	ListFeishuBotsForUser(ctx context.Context, userID uuid.UUID) ([]FeishuBot, error)
	// GetFeishuBotCredential 读取机器人元数据与加密凭据，仅供验签与服务端客户端构造使用。
	GetFeishuBotCredential(ctx context.Context, botID uuid.UUID) (FeishuBot, ProviderCredential, error)
}

// FeishuBotTester 抽象机器人应用凭据连通性测试，生产实现调用飞书开放平台换取 Token。
type FeishuBotTester interface {
	// TestBot 使用应用凭据获取 Tenant Access Token，验证 App ID/Secret 是否有效。
	TestBot(ctx context.Context, appID, appSecret string) error
}

// FeishuBotTestResult 是连通性测试结果，Message 已脱敏且可直接展示。
type FeishuBotTestResult struct {
	// OK 是否连通成功。
	OK bool
	// Message 成功或失败的简短说明。
	Message string
}

// FeishuBotService 实现机器人注册管理。
// 多租户 SaaS：机器人归属单个用户，归属用户与管理员可管理；普通用户可创建自己的机器人。
type FeishuBotService struct {
	repo        FeishuBotRepository
	cipher      CredentialCipher
	opener      CredentialOpener
	tester      FeishuBotTester
	revealAudit OutboxAppender
	// longConnection 为 true 表示事件通过长连接推送，无需 Webhook 验签凭据。
	longConnection bool
}

// NewFeishuBotService 构造机器人管理服务。
func NewFeishuBotService(repo FeishuBotRepository, cipher CredentialCipher, opener CredentialOpener) (*FeishuBotService, error) {
	if repo == nil || cipher == nil || opener == nil {
		return nil, invalid("feishu bot repository, credential cipher and opener are required")
	}
	return &FeishuBotService{repo: repo, cipher: cipher, opener: opener}, nil
}

// WithTester 启用机器人连通性测试能力。
func (s *FeishuBotService) WithTester(tester FeishuBotTester) *FeishuBotService {
	s.tester = tester
	return s
}

// WithLongConnection 标记事件接入模式为长连接；此时不再强制要求 Webhook 验签凭据。
func (s *FeishuBotService) WithLongConnection() *FeishuBotService {
	s.longConnection = true
	return s
}

// WithRevealAudit 启用显式凭据查看所需的审计写入。
func (s *FeishuBotService) WithRevealAudit(audit OutboxAppender) *FeishuBotService {
	s.revealAudit = audit
	return s
}

// requireOwnerOrAdmin 校验操作者是机器人归属用户或管理员。
func requireOwnerOrAdmin(principal Principal, bot FeishuBot) error {
	if principal.UserID == uuid.Nil {
		return ErrForbidden
	}
	if principal.Role == RoleAdmin || bot.OwnerUserID == principal.UserID {
		return nil
	}
	return ErrForbidden
}

// Create 创建机器人；应用密钥必填。
// Webhook 模式要求 Verification Token 与 Encrypt Key 至少一项；长连接模式不要求。
// 普通用户创建的机器人归属本人，管理员可通过 OwnerUserID 指定归属用户。
func (s *FeishuBotService) Create(ctx context.Context, principal Principal, input FeishuBotInput) (FeishuBot, error) {
	if principal.UserID == uuid.Nil {
		return FeishuBot{}, ErrForbidden
	}
	// 归属用户：管理员可指定，普通用户强制为本人。
	ownerID := principal.UserID
	if principal.Role == RoleAdmin && input.OwnerUserID != uuid.Nil {
		ownerID = input.OwnerUserID
	}
	input.OwnerUserID = ownerID
	bot, err := validateFeishuBot(uuid.New(), input)
	if err != nil {
		return FeishuBot{}, err
	}
	bot.OwnerUserID = ownerID
	if strings.TrimSpace(input.AppSecret) == "" {
		return FeishuBot{}, invalid("feishu bot app secret is required")
	}
	// Webhook 模式没有任何可验证凭据的回调只能 fail-open，必须在创建时拒绝；长连接模式无此要求。
	if !s.longConnection && strings.TrimSpace(input.VerificationToken) == "" && strings.TrimSpace(input.EncryptKey) == "" {
		return FeishuBot{}, invalid("feishu bot verification token or encrypt key is required")
	}
	secret := FeishuBotSecret{
		AppSecret: strings.TrimSpace(input.AppSecret), VerificationToken: strings.TrimSpace(input.VerificationToken),
		EncryptKey: strings.TrimSpace(input.EncryptKey),
	}
	credential, err := s.sealSecret(secret)
	if err != nil {
		return FeishuBot{}, err
	}
	bot.KeyVersion = credential.KeyVersion
	return s.repo.CreateFeishuBot(ctx, principal.UserID, bot, credential,
		mutationEvent(principal.UserID, "feishu_bot.created", "feishu_bot", bot.ID))
}

// Update 更新机器人元数据；凭据字段留空时保留原密文，填写时整体重建加密凭据。
// 仅归属用户或管理员可更新；OwnerUserID 不可转移。
func (s *FeishuBotService) Update(ctx context.Context, principal Principal, botID uuid.UUID, input FeishuBotInput) (FeishuBot, error) {
	current, credential, err := s.repo.GetFeishuBotCredential(ctx, botID)
	if err != nil {
		return FeishuBot{}, err
	}
	if err := requireOwnerOrAdmin(principal, current); err != nil {
		return FeishuBot{}, err
	}
	input.OwnerUserID = current.OwnerUserID
	bot, err := validateFeishuBot(botID, input)
	if err != nil {
		return FeishuBot{}, err
	}
	bot.OwnerUserID = current.OwnerUserID
	bot.KeyVersion = current.KeyVersion
	var updatedCredential *ProviderCredential
	if strings.TrimSpace(input.AppSecret) != "" || strings.TrimSpace(input.VerificationToken) != "" || strings.TrimSpace(input.EncryptKey) != "" {
		plaintext, err := s.opener.Open(credential.KeyVersion, credential.Encrypted)
		if err != nil {
			return FeishuBot{}, err
		}
		var secret FeishuBotSecret
		if err := json.Unmarshal(plaintext, &secret); err != nil {
			return FeishuBot{}, fmt.Errorf("%w: feishu bot credentials are invalid", ErrInvalidConfig)
		}
		if value := strings.TrimSpace(input.AppSecret); value != "" {
			secret.AppSecret = value
		}
		if value := strings.TrimSpace(input.VerificationToken); value != "" {
			secret.VerificationToken = value
		}
		if value := strings.TrimSpace(input.EncryptKey); value != "" {
			secret.EncryptKey = value
		}
		if strings.TrimSpace(secret.AppSecret) == "" {
			return FeishuBot{}, invalid("feishu bot app secret is required")
		}
		// Webhook 模式更新后同样必须保留至少一项回调验证凭据；长连接模式无此要求。
		if !s.longConnection && strings.TrimSpace(secret.VerificationToken) == "" && strings.TrimSpace(secret.EncryptKey) == "" {
			return FeishuBot{}, invalid("feishu bot verification token or encrypt key is required")
		}
		sealed, err := s.sealSecret(secret)
		if err != nil {
			return FeishuBot{}, err
		}
		updatedCredential = &sealed
		bot.KeyVersion = sealed.KeyVersion
	}
	return s.repo.UpdateFeishuBot(ctx, principal.UserID, bot, updatedCredential,
		mutationEvent(principal.UserID, "feishu_bot.updated", "feishu_bot", botID))
}

// Delete 删除机器人；绑定关系由外键级联解除。仅归属用户或管理员可删除。
func (s *FeishuBotService) Delete(ctx context.Context, principal Principal, botID uuid.UUID) error {
	current, err := s.repo.GetFeishuBot(ctx, botID)
	if err != nil {
		return err
	}
	if err := requireOwnerOrAdmin(principal, current); err != nil {
		return err
	}
	return s.repo.DeleteFeishuBot(ctx, principal.UserID, botID, mutationEvent(principal.UserID, "feishu_bot.deleted", "feishu_bot", botID))
}

// List 列出机器人及绑定信息：管理员看全部，普通用户只看自己归属的机器人。
func (s *FeishuBotService) List(ctx context.Context, principal Principal) ([]FeishuBot, error) {
	if principal.UserID == uuid.Nil {
		return nil, ErrForbidden
	}
	if principal.Role == RoleAdmin {
		return s.repo.ListFeishuBots(ctx)
	}
	return s.repo.ListFeishuBotsForUser(ctx, principal.UserID)
}

// ListMine 仅列出归属当前登录用户的机器人（即便管理员调用也只返回本人归属）。
func (s *FeishuBotService) ListMine(ctx context.Context, principal Principal) ([]FeishuBot, error) {
	if principal.UserID == uuid.Nil {
		return nil, ErrForbidden
	}
	return s.repo.ListFeishuBotsForUser(ctx, principal.UserID)
}

// ListAll 仅管理员可调用，跨租户列出平台全部机器人。
func (s *FeishuBotService) ListAll(ctx context.Context, principal Principal) ([]FeishuBot, error) {
	if err := RequireAdmin(principal); err != nil {
		return nil, err
	}
	return s.repo.ListFeishuBots(ctx)
}

// Get 读取单个机器人元数据，仅归属用户或管理员可用。
func (s *FeishuBotService) Get(ctx context.Context, principal Principal, botID uuid.UUID) (FeishuBot, error) {
	bot, err := s.repo.GetFeishuBot(ctx, botID)
	if err != nil {
		return FeishuBot{}, err
	}
	if err := requireOwnerOrAdmin(principal, bot); err != nil {
		return FeishuBot{}, err
	}
	return bot, nil
}

// RevealCredential 仅允许机器人归属人按字段显式查看已保存秘密，并写入不含秘密的审计事件。
// 跨租户管理员不得直接解密查看其他用户的私有飞书应用密钥。
func (s *FeishuBotService) RevealCredential(ctx context.Context, principal Principal, botID uuid.UUID, field string) (RevealedCredential, error) {
	if s.revealAudit == nil {
		return RevealedCredential{}, invalid("feishu bot credential reveal is not configured")
	}
	bot, credential, err := s.repo.GetFeishuBotCredential(ctx, botID)
	if err != nil {
		return RevealedCredential{}, err
	}
	if principal.UserID == uuid.Nil || bot.OwnerUserID != principal.UserID {
		return RevealedCredential{}, ErrForbidden
	}
	if field != "app_secret" && field != "verification_token" && field != "encrypt_key" {
		return RevealedCredential{}, invalid("unsupported feishu bot credential field")
	}
	plaintext, err := s.opener.Open(credential.KeyVersion, credential.Encrypted)
	if err != nil {
		return RevealedCredential{}, invalid("feishu bot credentials cannot be decrypted")
	}
	defer func() {
		for index := range plaintext {
			plaintext[index] = 0
		}
	}()
	var secret FeishuBotSecret
	if err := json.Unmarshal(plaintext, &secret); err != nil {
		return RevealedCredential{}, invalid("feishu bot credentials are invalid")
	}
	defer func() { secret = FeishuBotSecret{} }()
	result := RevealedCredential{}
	switch field {
	case "app_secret":
		result.Value = secret.AppSecret
	case "verification_token":
		result.Value = secret.VerificationToken
	case "encrypt_key":
		result.Value = secret.EncryptKey
	}
	result.Configured = result.Value != ""
	event := mutationEvent(principal.UserID, "feishu_bot.credential.revealed", "feishu_bot", botID)
	event.Payload["field"] = field
	if err := s.revealAudit.AppendOutboxEvent(ctx, event); err != nil {
		return RevealedCredential{}, err
	}
	return result, nil
}

// Test 使用机器人应用凭据请求飞书 Tenant Access Token，验证凭据与网络连通性。
// 仅归属用户或管理员可测试。
func (s *FeishuBotService) Test(ctx context.Context, principal Principal, botID uuid.UUID) (FeishuBotTestResult, error) {
	if s.tester == nil {
		return FeishuBotTestResult{}, fmt.Errorf("%w: feishu bot tester is not configured", ErrInvalidConfig)
	}
	bot, credential, err := s.repo.GetFeishuBotCredential(ctx, botID)
	if err != nil {
		return FeishuBotTestResult{}, err
	}
	if err := requireOwnerOrAdmin(principal, bot); err != nil {
		return FeishuBotTestResult{}, err
	}
	plaintext, err := s.opener.Open(credential.KeyVersion, credential.Encrypted)
	if err != nil {
		return FeishuBotTestResult{OK: false, Message: "应用凭据无法解密，请重新填写密钥。"}, nil
	}
	var secret FeishuBotSecret
	if err := json.Unmarshal(plaintext, &secret); err != nil {
		return FeishuBotTestResult{OK: false, Message: "应用凭据格式无效，请重新填写密钥。"}, nil
	}
	if strings.TrimSpace(secret.AppSecret) == "" {
		return FeishuBotTestResult{OK: false, Message: "应用密钥为空，请填写 App Secret。"}, nil
	}
	if err := s.tester.TestBot(ctx, strings.TrimSpace(bot.AppID), strings.TrimSpace(secret.AppSecret)); err != nil {
		// 只返回截断后的错误摘要，避免把上游响应中的长文本或凭据写入页面。
		return FeishuBotTestResult{OK: false, Message: truncateError("连通失败："+err.Error(), 512)}, nil
	}
	return FeishuBotTestResult{OK: true, Message: "已成功获取飞书访问令牌，应用凭据有效。"}, nil
}

// sealSecret 序列化并加密机器人凭据。
func (s *FeishuBotService) sealSecret(secret FeishuBotSecret) (ProviderCredential, error) {
	plaintext, err := json.Marshal(secret)
	if err != nil {
		return ProviderCredential{}, err
	}
	ciphertext, version, err := s.cipher.Seal(plaintext)
	if err != nil {
		return ProviderCredential{}, err
	}
	return ProviderCredential{Encrypted: ciphertext, KeyVersion: version}, nil
}

// validateFeishuBot 校验机器人名称、App ID、open_id 与状态。
func validateFeishuBot(id uuid.UUID, input FeishuBotInput) (FeishuBot, error) {
	name := strings.TrimSpace(input.Name)
	appID := strings.TrimSpace(input.AppID)
	openID := strings.TrimSpace(input.BotOpenID)
	if id == uuid.Nil || name == "" || len(name) > 128 {
		return FeishuBot{}, invalid("feishu bot id and a name of at most 128 characters are required")
	}
	if appID == "" || len(appID) > 128 || len(openID) > 128 {
		return FeishuBot{}, invalid("feishu bot app id is required and identifiers must not exceed 128 characters")
	}
	status := input.Status
	if status == "" {
		status = FeishuBotEnabled
	}
	if status != FeishuBotEnabled && status != FeishuBotDisabled {
		return FeishuBot{}, invalid("unsupported feishu bot status")
	}
	if len(strings.TrimSpace(input.VerificationToken)) > 512 || len(strings.TrimSpace(input.EncryptKey)) > 512 {
		return FeishuBot{}, invalid("feishu bot verification token and encrypt key must not exceed 512 characters")
	}
	return FeishuBot{ID: id, Name: name, AppID: appID, BotOpenID: openID, Status: status}, nil
}

// FeishuBotBinding 是机器人到助手版本的绑定，Worker 据此选择运行助手。
type FeishuBotBinding struct {
	// BotID 机器人 ID。
	BotID uuid.UUID
	// BotName 机器人名称。
	BotName string
	// BotOpenID 机器人 open_id。
	BotOpenID string
	// UserID 绑定助手的所属用户，只有该用户可以使用此助手的执行配置。
	UserID uuid.UUID
	// AgentID 绑定的助手版本 ID。
	AgentID uuid.UUID
	// AgentName 助手名称。
	AgentName string
	// AgentVersion 助手版本号。
	AgentVersion int
	// AgentStatus 助手生命周期状态。
	AgentStatus AgentStatus
	// AgentMode 助手编排模式。
	AgentMode AgentMode
}

// FeishuBotOption 是普通用户可见的机器人摘要，其他用户的绑定信息会被脱敏。
type FeishuBotOption struct {
	// ID 机器人 ID。
	ID uuid.UUID
	// Name 机器人名称。
	Name string
	// BotOpenID 机器人 open_id。
	BotOpenID string
	// Status 启停状态。
	Status FeishuBotStatus
	// BoundAgentID 当前用户已绑定的助手；未绑定时为空。
	BoundAgentID *uuid.UUID
	// BoundAgentName 当前用户已绑定的助手名称。
	BoundAgentName string
	// Available 是否可绑定：机器人启用且未被任何助手占用。
	Available bool
}

// FeishuBotBindingRepository 定义绑定持久化契约。
type FeishuBotBindingRepository interface {
	// ListFeishuBotsForUser 返回用户可见的启用机器人及脱敏绑定状态。
	ListFeishuBotsForUser(ctx context.Context, userID uuid.UUID) ([]FeishuBot, error)
	// BindFeishuBot 创建绑定；机器人已被占用时返回资源冲突。
	BindFeishuBot(ctx context.Context, binding FeishuBotBinding, event OutboxEvent) error
	// UnbindFeishuBot 解除助手的机器人绑定，返回受影响行数。
	UnbindFeishuBot(ctx context.Context, userID, agentID uuid.UUID, event OutboxEvent) (int, error)
}

// FeishuBotAgentLookup 是绑定服务校验助手归属与状态的窄接口。
type FeishuBotAgentLookup interface {
	// GetAgent 按用户与 ID 读取助手版本。
	GetAgent(ctx context.Context, userID, agentID uuid.UUID) (Agent, error)
}

// FeishuBotBindingService 提供用户侧机器人查询、绑定与解绑用例。
type FeishuBotBindingService struct {
	bots     FeishuBotRepository
	bindings FeishuBotBindingRepository
	agents   FeishuBotAgentLookup
}

// NewFeishuBotBindingService 构造机器人绑定服务。
func NewFeishuBotBindingService(bots FeishuBotRepository, bindings FeishuBotBindingRepository, agents FeishuBotAgentLookup) (*FeishuBotBindingService, error) {
	if bots == nil || bindings == nil || agents == nil {
		return nil, invalid("feishu bot binding service requires bots, bindings and agents")
	}
	return &FeishuBotBindingService{bots: bots, bindings: bindings, agents: agents}, nil
}

// List 返回当前用户可见的启用机器人；其他用户的绑定只显示“已占用”。
func (s *FeishuBotBindingService) List(ctx context.Context, principal Principal) ([]FeishuBotOption, error) {
	if principal.UserID == uuid.Nil {
		return nil, ErrForbidden
	}
	bots, err := s.bindings.ListFeishuBotsForUser(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	options := make([]FeishuBotOption, 0, len(bots))
	for _, bot := range bots {
		if bot.Status != FeishuBotEnabled {
			continue
		}
		occupied := bot.BoundUserID != nil
		option := FeishuBotOption{ID: bot.ID, Name: bot.Name, BotOpenID: bot.BotOpenID, Status: bot.Status, Available: bot.Status == FeishuBotEnabled && !occupied}
		if occupied && *bot.BoundUserID == principal.UserID {
			option.BoundAgentID = bot.BoundAgentID
			option.BoundAgentName = bot.BoundAgentName
		}
		options = append(options, option)
	}
	return options, nil
}

// Bind 把已发布助手绑定到启用且未占用的机器人；一个机器人只能绑定一个助手。
// 多租户隔离：普通用户只能绑定归属自己的机器人，管理员可绑定任意机器人。
func (s *FeishuBotBindingService) Bind(ctx context.Context, principal Principal, agentID, botID uuid.UUID) error {
	if principal.UserID == uuid.Nil {
		return ErrForbidden
	}
	if agentID == uuid.Nil || botID == uuid.Nil {
		return invalid("agent id and bot id are required")
	}
	agent, err := s.agents.GetAgent(ctx, principal.UserID, agentID)
	if err != nil {
		return err
	}
	if agent.Status != AgentPublished {
		return fmt.Errorf("%w: only published agents can bind a feishu bot", ErrResourceConflict)
	}
	bot, err := s.bots.GetFeishuBot(ctx, botID)
	if err != nil {
		return err
	}
	if bot.Status != FeishuBotEnabled {
		return fmt.Errorf("%w: the feishu bot is disabled", ErrResourceConflict)
	}
	// 租户隔离：机器人必须归属当前用户，防止跨租户劫持事件流。
	if principal.Role != RoleAdmin && bot.OwnerUserID != principal.UserID {
		return fmt.Errorf("%w: feishu bot belongs to another tenant", ErrForbidden)
	}
	binding := FeishuBotBinding{
		BotID: botID, BotName: bot.Name, BotOpenID: bot.BotOpenID, UserID: principal.UserID,
		AgentID: agent.ID, AgentName: agent.Name, AgentVersion: agent.Version,
		AgentStatus: agent.Status, AgentMode: agent.Mode,
	}
	return s.bindings.BindFeishuBot(ctx, binding,
		mutationEvent(principal.UserID, "feishu_bot.bound", "agent", agentID))
}

// Unbind 解除助手当前绑定的机器人；未绑定时幂等返回 nil。
func (s *FeishuBotBindingService) Unbind(ctx context.Context, principal Principal, agentID uuid.UUID) error {
	if principal.UserID == uuid.Nil {
		return ErrForbidden
	}
	if agentID == uuid.Nil {
		return invalid("agent id is required")
	}
	if _, err := s.agents.GetAgent(ctx, principal.UserID, agentID); err != nil {
		return err
	}
	_, err := s.bindings.UnbindFeishuBot(ctx, principal.UserID, agentID,
		mutationEvent(principal.UserID, "feishu_bot.unbound", "agent", agentID))
	return err
}

// FeishuBotRouter 是事件 Worker 解析机器人与其绑定的端口。
type FeishuBotRouter interface {
	// LookupFeishuBot 按 App ID 读取机器人配置；未登记时 found 为 false。
	LookupFeishuBot(ctx context.Context, appID string) (FeishuBot, bool, error)
	// FindFeishuBotBinding 按机器人 ID 查找绑定助手。
	FindFeishuBotBinding(ctx context.Context, botID uuid.UUID) (FeishuBotBinding, bool, error)
}

// FeishuBotCredentialReader 是事件接入按机器人 ID 读取验签凭据的端口。
type FeishuBotCredentialReader interface {
	// GetFeishuBotCredential 返回机器人元数据与加密凭据。
	GetFeishuBotCredential(ctx context.Context, botID uuid.UUID) (FeishuBot, ProviderCredential, error)
}

// FeishuReplySenderResolver 解析接收事件的注册机器人使用的飞书客户端。
type FeishuReplySenderResolver interface {
	// ResolveSender 校验机器人当前身份和状态，并使用其最新凭据。
	ResolveSender(ctx context.Context, botID uuid.UUID, appID string) (FeishuReplySender, error)
}
