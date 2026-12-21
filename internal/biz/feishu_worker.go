package biz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/feishu"
	"github.com/Mark-Panda/harness-agent/pkg/logging"
	"github.com/google/uuid"
)

// FeishuRunCreator 是事件 Worker 创建 Run 的端口，生产实现为 RunService。
type FeishuRunCreator interface {
	// Create 按会话所有者身份创建 Run。
	Create(ctx context.Context, principal Principal, input CreateRunInput) (Run, error)
}

// FeishuApprovalDecider 是事件 Worker 处理交互卡片审批回调的端口，生产实现为 RunService。
type FeishuApprovalDecider interface {
	// DecideApproval 按操作人身份审批或拒绝指定 Run 的待审批工具调用（底层严格校验 user_id 归属）。
	DecideApproval(ctx context.Context, principal Principal, runID, approvalID uuid.UUID, rawDecision string) (ToolApproval, error)
}

type feishuGroupRunCreator interface {
	CreateFeishuGroup(ctx context.Context, principal Principal, policyID uuid.UUID, input CreateRunInput) (Run, error)
}

// FeishuNoticeRoute 是与 Run 无关的系统提示的投递路由，复用入站事件验签时的机器人身份。
type FeishuNoticeRoute struct {
	// AppID 接收消息的飞书应用。
	AppID string
	// BotID 已登记机器人 ID；零值表示默认应用。
	BotID uuid.UUID
	// DefaultRoute 是否使用默认应用机器人。
	DefaultRoute bool
	// ChatID 目标会话。
	ChatID string
	// ThreadID 目标话题；p2p 或空值表示普通回复。
	ThreadID string
	// ReplyToMessageID 触发提示的原始消息 ID。
	ReplyToMessageID string
}

// FeishuNoticeSender 发送与 Run 无关的系统提示（如额度不足、消息类型不支持）。
// 实现必须自行完成机器人路由与凭据校验；失败由调用方记录日志，不影响事件终态。
type FeishuNoticeSender interface {
	SendNotice(ctx context.Context, route FeishuNoticeRoute, text string) error
}

// FeishuSharedChat 显式授权某个飞书应用在指定租户和群中为群成员执行模型对话。
type FeishuSharedChat struct {
	AppID, TenantKey, ChatID string
	PolicyID                 uuid.UUID
}

type feishuChatScope struct{ appID, tenantKey, chatID string }

// FeishuEventWorkerConfig 是事件 Worker 的轮询、租约与业务策略配置。
type FeishuEventWorkerConfig struct {
	// WorkerID 实例标识，写入任务租约。
	WorkerID string
	// Concurrency 单实例并发消费数。
	Concurrency int
	// PollInterval 无任务时的轮询间隔。
	PollInterval time.Duration
	// Lease 任务租约时长。
	Lease time.Duration
	// DefaultAgentID 飞书事件默认使用的已发布 Agent。
	DefaultAgentID *uuid.UUID
	// DefaultAgentVersion 默认 Agent 版本。
	DefaultAgentVersion *int
	// DefaultAgentOwnerID 默认助手所属用户，只有该用户可以使用默认助手的执行配置。
	DefaultAgentOwnerID *uuid.UUID
	// DefaultAppID 将默认应用的群聊授权绑定到真实 App ID。
	DefaultAppID string
	// SharedChats 是管理员授权的共享群聊范围。
	SharedChats []FeishuSharedChat
	// Mode 默认编排模式。
	Mode AgentMode
	// BotOpenID 机器人 open_id，用于精确判断是否被 @。
	BotOpenID string
	// BotName 机器人显示名，open_id 未配置时用于 @ 判断。
	BotName string
	// RequireTopic 群聊必须按话题建会话。
	RequireTopic bool
	// AllowRootReplyFallback 群聊无话题能力时允许按根消息创建过渡会话。
	AllowRootReplyFallback bool
	// MaxMessageBytes 单条消息正文上限。
	MaxMessageBytes int
}

// normalize 补齐事件 Worker 默认配置。
func (c FeishuEventWorkerConfig) normalize() FeishuEventWorkerConfig {
	if c.Concurrency <= 0 {
		c.Concurrency = 1
	}
	if c.PollInterval <= 0 {
		c.PollInterval = time.Second
	}
	if c.Lease <= 0 {
		c.Lease = 2 * time.Minute
	}
	if c.Mode == "" {
		c.Mode = AgentModeReact
	}
	if c.MaxMessageBytes <= 0 {
		c.MaxMessageBytes = 64 * 1024
	}
	return c
}

// FeishuEventWorkerDependencies 聚合事件 Worker 所需依赖。
type FeishuEventWorkerDependencies struct {
	// Jobs 持久化任务队列。
	Jobs JobQueue
	// Events 事件回执仓储。
	Events FeishuEventStore
	// Identities 飞书身份映射。
	Identities FeishuIdentityStore
	// Conversations 话题绑定仓储。
	Conversations FeishuConversationRepository
	// Sessions 会话读取端口，用于校验归属与状态。
	Sessions SessionRepository
	// Messages 入站消息幂等写入端口。
	Messages      FeishuInboundMessageStore
	GroupMessages FeishuGroupMessageStore
	// Runs Run 创建端口。
	Runs FeishuRunCreator
	// Approvals 可选交互式审批决策端口；为空时自动尝试从 Runs 断言获取。
	Approvals FeishuApprovalDecider
	// Outbound 外发回复仓储。
	Outbound FeishuOutboundStore
	// Notices 与 Run 无关的系统提示发送器；为空时只记录日志。
	Notices FeishuNoticeSender
	// HotMessages 会话热消息缓存；入站消息落库后清理，确保下一次 Run 能读到新消息。
	HotMessages HotMessageStore
	// Bots 机器人注册与绑定解析端口；为空时退化为配置中的默认机器人。
	Bots FeishuBotRouter
	// SpeakerFacts 群聊发言人事实提取触发器；为空表示不提取个人事实。
	SpeakerFacts FactTrigger
	// Logger 结构化日志。
	Logger *slog.Logger
	// Clock 当前时间函数。
	Clock func() time.Time
}

// FeishuEventWorker 认领事件任务并完成身份解析、话题绑定、消息入库与 Run 创建。
type FeishuEventWorker struct {
	jobs          JobQueue
	events        FeishuEventStore
	identities    FeishuIdentityStore
	conversations FeishuConversationRepository
	sessions      SessionRepository
	messages      FeishuInboundMessageStore
	groupMessages FeishuGroupMessageStore
	groupRuns     feishuGroupRunCreator
	sharedChats   map[feishuChatScope]uuid.UUID
	runs          FeishuRunCreator
	approvals     FeishuApprovalDecider
	outbound      FeishuOutboundStore
	notices       FeishuNoticeSender
	hotMessages   HotMessageStore
	bots          FeishuBotRouter
	config        FeishuEventWorkerConfig
	clock         func() time.Time
	logger        *slog.Logger
	speakerFacts  FactTrigger
}

// NewFeishuEventWorker 构造事件 Worker；缺少关键依赖时返回错误。
func NewFeishuEventWorker(dependencies FeishuEventWorkerDependencies, config FeishuEventWorkerConfig) (*FeishuEventWorker, error) {
	if dependencies.Jobs == nil || dependencies.Events == nil || dependencies.Identities == nil ||
		dependencies.Conversations == nil || dependencies.Sessions == nil || dependencies.Messages == nil ||
		dependencies.Runs == nil || dependencies.Outbound == nil {
		return nil, invalid("feishu event worker requires jobs, events, identities, conversations, sessions, messages, runs and outbound")
	}
	if strings.TrimSpace(config.WorkerID) == "" {
		return nil, invalid("feishu event worker id is required")
	}
	groupRuns, groupRunsAvailable := dependencies.Runs.(feishuGroupRunCreator)
	if len(config.SharedChats) > 0 {
		_, appScoped := dependencies.Conversations.(FeishuConversationAppScopedRepository)
		if dependencies.GroupMessages == nil || !groupRunsAvailable || !appScoped {
			return nil, invalid("shared feishu chats require group projection, group runs and app-scoped conversations")
		}
	}
	sharedChats := make(map[feishuChatScope]uuid.UUID, len(config.SharedChats))
	for _, chat := range config.SharedChats {
		scope := feishuChatScope{strings.TrimSpace(chat.AppID), strings.TrimSpace(chat.TenantKey), strings.TrimSpace(chat.ChatID)}
		if scope.appID == "" || scope.tenantKey == "" || scope.chatID == "" || chat.PolicyID == uuid.Nil {
			return nil, invalid("shared feishu chats require app, tenant, chat and policy IDs")
		}
		if _, exists := sharedChats[scope]; exists {
			return nil, invalid("duplicate shared feishu chat")
		}
		sharedChats[scope] = chat.PolicyID
	}
	logger := dependencies.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := dependencies.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	approvals := dependencies.Approvals
	if approvals == nil {
		approvals, _ = dependencies.Runs.(FeishuApprovalDecider)
	}
	return &FeishuEventWorker{
		jobs: dependencies.Jobs, events: dependencies.Events, identities: dependencies.Identities,
		conversations: dependencies.Conversations, sessions: dependencies.Sessions,
		messages: dependencies.Messages, runs: dependencies.Runs, approvals: approvals, outbound: dependencies.Outbound,
		notices:       dependencies.Notices,
		groupMessages: dependencies.GroupMessages, groupRuns: groupRuns, sharedChats: sharedChats,
		hotMessages: dependencies.HotMessages,
		bots:        dependencies.Bots,
		config:      config.normalize(), clock: clock, logger: logger, speakerFacts: dependencies.SpeakerFacts,
	}, nil
}

// Start 启动配置数量的消费协程并在上下文取消后返回。
func (w *FeishuEventWorker) Start(ctx context.Context) {
	var workers sync.WaitGroup
	for index := 0; index < w.config.Concurrency; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			w.loop(ctx)
		}()
	}
	workers.Wait()
}

// loop 持续认领事件任务；无任务时按轮询间隔等待。
func (w *FeishuEventWorker) loop(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if _, err := func() (bool, error) {
			// 单次迭代 panic 不得终止消费协程：记录堆栈后继续处理下一个任务。
			defer func() {
				if recovered := recover(); recovered != nil {
					w.logger.Error("feishu event worker iteration panicked",
						"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
				}
			}()
			return w.ProcessOne(ctx)
		}(); err != nil && ctx.Err() == nil {
			w.logger.Warn("claim feishu event job failed", "error", err)
		}
		timer.Reset(w.config.PollInterval)
	}
}

// ProcessOne 认领并处理至多一个飞书事件任务。
func (w *FeishuEventWorker) ProcessOne(ctx context.Context) (bool, error) {
	if IsDraining() {
		return false, nil
	}
	job, claimed, err := w.jobs.Claim(ctx, w.config.WorkerID, FeishuEventJobType, w.config.Lease, w.clock())
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, nil
	}
	w.handle(ctx, job)
	return true, nil
}

// handle 解析任务并处理事件；业务忽略直接完成，可重试错误进入退避或死信。
func (w *FeishuEventWorker) handle(ctx context.Context, job Job) {
	ctx, endSpan := startJobSpan(ctx, "job.feishu_event", job)
	defer endSpan()
	finishJob := beginJob()
	jobOutcome := "success"
	defer func() { finishJob(jobOutcome) }()
	heartbeat := w.config.Lease / 3
	if heartbeat < 5*time.Second {
		heartbeat = 5 * time.Second
	}
	runCtx, lease := beginJobLease(ctx, w.jobs, job, w.config.WorkerID, w.config.Lease, heartbeat, w.clock)
	leaseStopped := false
	stopLease := func() bool {
		if leaseStopped {
			return lease.check() != nil
		}
		leaseStopped = true
		if err := lease.stop(); err != nil {
			w.logger.Warn("feishu event job lease lost; aborting settlement", "job_id", job.ID, "error", err)
			return true
		}
		return false
	}
	defer func() {
		if !leaseStopped {
			_ = lease.stop()
		}
	}()
	// 单次 panic 不得终止进程：把任务退回重试（耗尽预算后进入死信），避免事件停留在租约中。
	defer func() {
		if recovered := recover(); recovered != nil {
			jobOutcome = "failure"
			w.logger.Error("feishu event handling panicked", "job_id", job.ID,
				"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
			retryAt := w.clock().Add(w.config.PollInterval)
			if err := w.jobs.Fail(context.WithoutCancel(ctx), job.ID, w.config.WorkerID, job.FencingToken,
				retryAt, "feishu event handling panicked", w.clock()); err != nil {
				w.logger.Warn("fail feishu event job after panic failed", "job_id", job.ID, "error", err)
			}
		}
	}()
	eventID, err := decodeFeishuEventJob(job)
	if err != nil {
		// 载荷损坏无法定位事件：不能直接完成丢弃，否则事件永久消失；
		// 交给失败重试并在预算耗尽后进入死信，保留现场供排查。
		jobOutcome = "failure"
		w.logger.Error("invalid feishu event job payload", "job_id", job.ID, "error", err)
		retryAt := w.clock().Add(w.config.PollInterval)
		if failErr := w.jobs.Fail(context.WithoutCancel(ctx), job.ID, w.config.WorkerID, job.FencingToken,
			retryAt, "invalid feishu event job payload: "+err.Error(), w.clock()); failErr != nil {
			w.logger.Warn("fail invalid feishu event job failed", "job_id", job.ID, "error", failErr)
		}
		return
	}
	record, err := w.events.GetEvent(runCtx, eventID)
	if err != nil {
		jobOutcome = "failure"
		if stopLease() {
			return
		}
		w.failJob(ctx, job, eventID, err)
		return
	}
	if record.Status == FeishuEventProcessed || record.Status == FeishuEventIgnored || record.Status == FeishuEventDead {
		if !stopLease() {
			_ = w.jobs.Complete(context.WithoutCancel(ctx), job.ID, w.config.WorkerID, job.FencingToken)
		}
		return
	}
	if err := w.events.MarkEventStatus(runCtx, eventID, FeishuEventProcessing, "", w.clock()); err != nil {
		// 状态未落库时继续处理会在后续写入失败时丢失进度，交给任务重试。
		jobOutcome = "failure"
		if stopLease() {
			return
		}
		w.failJob(ctx, job, eventID, err)
		return
	}

	outcome, err := w.process(runCtx, record)
	if err != nil {
		jobOutcome = "failure"
		if stopLease() {
			return
		}
		w.failJob(ctx, job, eventID, err)
		return
	}
	if stopLease() {
		jobOutcome = "failure"
		return
	}
	if outcome != "" {
		if err := w.events.MarkEventStatus(context.WithoutCancel(ctx), eventID, outcome, "", w.clock()); err != nil {
			// 终态未落库时任务不能完成，否则事件会停留在 processing 且无法再被去重。
			jobOutcome = "failure"
			w.failJob(context.WithoutCancel(ctx), job, eventID, err)
			return
		}
	}
	_ = w.jobs.Complete(context.WithoutCancel(ctx), job.ID, w.config.WorkerID, job.FencingToken)
}

// process 返回 processed/ignored 表示终态；返回错误表示可重试失败。
func (w *FeishuEventWorker) process(ctx context.Context, record FeishuEventRecord) (string, error) {
	body, _ := record.Payload["body"].(string)
	if body == "" {
		return FeishuEventIgnored, nil
	}
	envelope, err := feishu.DecodeEnvelope([]byte(body))
	if err != nil {
		return "", err
	}
	switch envelope.Header.EventType {
	case feishu.EventTypeMessageRecalled, feishu.EventTypeMessageUpdated:
		// 撤回与编辑不作为新的对话输入，避免重复触发 Run 或产生乱序上下文。
		return FeishuEventIgnored, nil
	case feishu.EventTypeCardAction, feishu.EventTypeMessageReceive:
	default:
		return FeishuEventIgnored, nil
	}
	// 使用验签后的回执路由。注册机器人被停用、删除或重建后，包括卡片审批回调在内的所有旧事件都不得继续执行。
	if envelope.Header.AppID != "" && envelope.Header.AppID != record.AppID {
		return FeishuEventIgnored, nil
	}
	registeredBotID, registeredRoute := record.Payload["bot_id"]
	defaultRoute, _ := record.Payload["default_route"].(bool)
	botOpenID := w.config.BotOpenID
	botName := w.config.BotName
	var routedBot *FeishuBot
	if registeredRoute {
		if defaultRoute || w.bots == nil || record.AppID == "" {
			return FeishuEventIgnored, nil
		}
		bot, found, err := w.bots.LookupFeishuBot(ctx, record.AppID)
		if err != nil {
			return "", err
		}
		if !found || bot.ID == uuid.Nil || bot.AppID != record.AppID || bot.Status != FeishuBotEnabled || registeredBotID != bot.ID.String() {
			return FeishuEventIgnored, nil
		}
		routedBot = &bot
		botOpenID = bot.BotOpenID
		botName = bot.Name
	} else if !defaultRoute || record.AppID != w.config.DefaultAppID {
		return FeishuEventIgnored, nil
	}
	if envelope.Header.EventType == feishu.EventTypeCardAction {
		return w.processCardAction(ctx, record, envelope)
	}
	messageEvent, err := feishu.ParseMessageEvent(envelope.Event)
	if err != nil {
		return "", err
	}
	if messageEvent.SenderType != "" && messageEvent.SenderType != "user" {
		return FeishuEventIgnored, nil
	}
	if messageEvent.SenderOpenID == "" {
		return FeishuEventIgnored, nil
	}
	botID := uuid.Nil
	if routedBot != nil {
		botID = routedBot.ID
	}
	groupPolicyID := uuid.Nil
	if messageEvent.ChatType == feishu.ChatTypeGroup {
		groupPolicyID = w.sharedChats[feishuChatScope{record.AppID, record.TenantKey, messageEvent.ChatID}]
		if groupPolicyID != uuid.Nil {
			// 共享群聊只信任准确的机器人标识，拒绝未知应用和同名 mention。
			if botOpenID == "" || !messageEvent.Triggered(botOpenID, "") {
				return FeishuEventIgnored, nil
			}
		} else if !messageEvent.Triggered(botOpenID, botName) {
			return FeishuEventIgnored, nil
		}
	}
	text := messageEvent.TextForBot(botOpenID, botName)
	if len(text) > w.config.MaxMessageBytes {
		text = truncateUTF8Bytes(text, w.config.MaxMessageBytes)
	}
	threadID, rootMessageID, ignored := w.threadKey(messageEvent)
	if ignored {
		return FeishuEventIgnored, nil
	}
	// 无法进入模型对话的消息（图片、文件、纯 @ 等）给出明确反馈，避免用户 @ 机器人后毫无响应。
	if text == "" {
		w.sendNotice(ctx, record, messageEvent, threadID, botID, feishuUnsupportedNotice(messageEvent))
		return FeishuEventIgnored, nil
	}
	// 先校验机器人绑定与属主资格，再决定是否解析/自动建号，防止未授权用户给私有/未绑定机器人发消息静默创建垃圾用户。
	var routeAgentID *uuid.UUID
	var routeAgentVersion *int
	var routeOwnerID uuid.UUID
	routeMode := w.config.Mode
	if routedBot != nil {
		binding, found, err := w.bots.FindFeishuBotBinding(ctx, routedBot.ID)
		if err != nil {
			return "", err
		}
		if !found || binding.AgentStatus != AgentPublished {
			return FeishuEventIgnored, nil
		}
		agentID, agentVersion := binding.AgentID, binding.AgentVersion
		routeAgentID, routeAgentVersion = &agentID, &agentVersion
		routeMode = binding.AgentMode
		routeOwnerID = binding.UserID
	} else {
		if w.config.DefaultAgentID == nil || w.config.DefaultAgentVersion == nil || w.config.DefaultAgentOwnerID == nil {
			// 未登记机器人且未配置默认助手或属主时直接忽略，避免事件无限重试或未授权建号。
			return FeishuEventIgnored, nil
		}
		routeAgentID, routeAgentVersion = w.config.DefaultAgentID, w.config.DefaultAgentVersion
		routeOwnerID = *w.config.DefaultAgentOwnerID
	}
	var identity FeishuIdentity
	if groupPolicyID == uuid.Nil {
		// 非授权共享群聊仅允许既有属主触发：优先使用只读 Find，未注册或非属主直接忽略，绝不自动建号。
		if finder, ok := w.identities.(FeishuIdentityFinder); ok {
			foundIdentity, found, findErr := finder.Find(ctx, record.TenantKey, messageEvent.SenderOpenID)
			if findErr != nil {
				if errors.Is(findErr, ErrForbidden) {
					return FeishuEventIgnored, nil
				}
				return "", findErr
			}
			if !found || foundIdentity.UserID != routeOwnerID {
				return FeishuEventIgnored, nil
			}
			identity = foundIdentity
		} else {
			resolved, resolveErr := w.identities.Resolve(ctx, record.TenantKey, messageEvent.SenderOpenID)
			if resolveErr != nil {
				return "", resolveErr
			}
			if resolved.UserID != routeOwnerID {
				return FeishuEventIgnored, nil
			}
			identity = resolved
		}
	} else {
		resolved, resolveErr := w.identities.Resolve(ctx, record.TenantKey, messageEvent.SenderOpenID)
		if resolveErr != nil {
			if errors.Is(resolveErr, ErrForbidden) {
				return FeishuEventIgnored, nil
			}
			return "", resolveErr
		}
		identity = resolved
	}
	// 鉴权通过后再回填事件归属用户；账号删除据此清理可能包含正文的原始事件载荷。
	if err := w.events.BindUser(ctx, record.EventID, identity.UserID); err != nil {
		return "", err
	}
	if routeAgentID == nil || routeAgentVersion == nil {
		return FeishuEventIgnored, nil
	}
	if groupPolicyID != uuid.Nil {
		return w.processSharedChat(ctx, record, messageEvent, identity.UserID, routeOwnerID, groupPolicyID, text, threadID, rootMessageID, botID)
	}
	// 未登记机器人使用默认应用，沿用迁移前的空 app_id 绑定，避免历史会话被拆成新话题。
	conversationAppID := record.AppID
	if routedBot == nil {
		conversationAppID = ""
	}
	binding, found, err := w.findConversation(ctx, conversationAppID, record.TenantKey, messageEvent.ChatID, threadID, rootMessageID)
	if err != nil {
		return "", err
	}
	if !found {
		binding, err = w.createConversation(ctx, identity.UserID, conversationAppID, record.TenantKey, routeAgentID, messageEvent, threadID, rootMessageID)
		if err != nil {
			return "", err
		}
	}
	// 会话归属校验：话题会话的所有者是首次绑定的用户，默认应用（未登记机器人）同样适用。
	// 群聊中其他成员不得以会话所有者身份驱动 Agent、工具与预算。
	if binding.UserID != identity.UserID {
		w.logger.Warn("feishu sender is not conversation owner",
			"session_id", binding.SessionID, "chat_id", messageEvent.ChatID)
		return FeishuEventIgnored, nil
	}
	// closed/archived 绑定不再触发自动回复，需通过显式恢复接口重新启用；
	// unbound 绑定不会出现在查询结果中，同一话题的下一轮 @ 会创建全新 Session。
	if binding.Status != FeishuBindingActive {
		return FeishuEventIgnored, nil
	}
	session, err := w.sessions.GetSession(ctx, binding.UserID, binding.SessionID)
	if err != nil {
		return "", err
	}
	if session.Status != SessionActive {
		return FeishuEventIgnored, nil
	}
	// 旧话题可能创建于机器人绑定解析完成前；补齐 Agent 绑定后 Web 端才能继续该会话。
	if session.AgentID == nil && routeAgentID != nil {
		if binder, ok := w.sessions.(SessionAgentBinder); ok {
			if err := binder.BindSessionAgent(ctx, session.UserID, session.ID, *routeAgentID, w.clock()); err != nil {
				w.logger.Warn("bind feishu session agent failed", "session_id", session.ID, "error", err)
			} else {
				session.AgentID = routeAgentID
			}
		}
	}
	// 乱序保护：消息时间取飞书 create_time，而不是任务实际处理时间；
	// 这样旧事件晚到时仍按发生时间落库，上下文与摘要顺序不会被投递顺序打乱。
	occurredAt := messageEvent.CreatedAt(w.clock())
	// 单聊的发言人就是会话所有者本人，不能写 speaker_open_id：
	// 否则上下文组装会给单聊消息加上群聊发言人前缀，模型会把私有对话误判成群聊。
	speakerOpenID := ""
	if messageEvent.ChatType == feishu.ChatTypeGroup {
		speakerOpenID = messageEvent.SenderOpenID
	}
	inbound := Message{
		ID: uuid.New(), SessionID: session.ID, UserID: binding.UserID, Role: MessageUser,
		Content: text, ExternalMessageID: messageEvent.MessageID, SpeakerOpenID: speakerOpenID,
		CreatedAt: occurredAt,
	}
	stored, created, err := w.messages.AppendInbound(ctx, inbound, mutationEvent(binding.UserID, "message.created", "message", uuid.New()))
	if err != nil {
		return "", err
	}
	// 飞书重推同一消息时消息已存在，但首次处理可能在上一步之后失败；此处不能提前返回，
	// 否则消息落库成功而 Run 创建失败的事件会被永久丢弃。Run 与外发记录都按幂等键去重。
	// 入站消息只写 PostgreSQL；必须清理 Redis 热窗口，否则下一次 Run 会命中旧缓存而看不到本轮问题。
	// 冷缓存或 Redis 重启后，清理也能让下一次 Run 从数据库重建完整历史。
	// 重推事件同样需要清理：上次处理可能停在清理之前，缓存里仍是旧窗口。
	if w.hotMessages != nil {
		if err := w.hotMessages.Invalidate(ctx, binding.UserID, session.ID); err != nil {
			w.logger.Warn("invalidate hot messages after inbound failed", "session_id", session.ID, "error", err)
		}
	}
	if created && messageEvent.ChatType == feishu.ChatTypeGroup && w.speakerFacts != nil {
		// 群聊话题中个人事实只写入发言人私有记忆：消息归属会话所有者，但提取与写入身份切换为发言人本人。
		// 失败不影响回复链路，仅记录日志等待下一轮重试。
		if err := w.speakerFacts.MaybeEnqueueSpeaker(ctx, binding.UserID, session.ID, identity.UserID, messageEvent.SenderOpenID); err != nil {
			w.logger.Warn("enqueue speaker fact extraction failed", "session_id", session.ID, "speaker_open_id", messageEvent.SenderOpenID, "error", err)
		}
	}
	principal, err := NewPrincipal(binding.UserID, RoleUser)
	if err != nil {
		return "", err
	}
	idempotencyKey := "feishu:" + messageEvent.MessageID
	if record.AppID != "" {
		// 按飞书应用维度区分幂等键，避免同一用户的多个机器人在同群同时被 @ 时互相冲突丢回复。
		idempotencyKey = "feishu:" + record.AppID + ":" + messageEvent.MessageID
	}
	run, err := w.runs.Create(ctx, principal, CreateRunInput{
		SessionID: session.ID, AgentID: routeAgentID, AgentVersion: routeAgentVersion,
		Mode: routeMode, IdempotencyKey: idempotencyKey,
		TriggerMessageID: &stored.ID,
	})
	if err != nil {
		// 预算超限、会话失效等确定性业务错误不会因重试自行恢复：
		// 直接给出提示并结束事件，避免无效退避重试最终进入死信。
		if notice, terminal := feishuBusinessNotice(err); terminal {
			w.sendNotice(ctx, record, messageEvent, threadID, botID, notice)
			return FeishuEventIgnored, nil
		}
		return "", err
	}
	if run.UserID != binding.UserID || run.SessionID != session.ID ||
		run.TriggerMessageID == nil || *run.TriggerMessageID != stored.ID {
		return "", fmt.Errorf("%w: Feishu run does not match the triggering message", ErrResourceConflict)
	}
	ctx = logging.WithRunID(ctx, run.ID.String())
	// 先创建外发记录占位，Run 完成后由回复 Worker 增量更新卡片。
	return w.createReply(ctx, record.AppID, botID, messageEvent, threadID, binding.UserID, session.ID, run.ID)
}

func (w *FeishuEventWorker) createReply(ctx context.Context, appID string, botID uuid.UUID, messageEvent feishu.MessageEvent, threadID string, userID, sessionID, runID uuid.UUID) (string, error) {
	err := w.outbound.CreateOutbound(ctx, FeishuOutbound{
		ID: uuid.New(), UserID: userID, SessionID: sessionID, RunID: runID, AppID: appID, BotID: botID, DefaultRoute: botID == uuid.Nil,
		ChatID: messageEvent.ChatID, ThreadID: threadID, ReplyToMessageID: messageEvent.MessageID,
		Kind: "card", Status: "pending", DedupeKey: "feishu.run:" + runID.String(),
	})
	if err != nil {
		return "", err
	}
	return FeishuEventProcessed, nil
}

// feishuUnsupportedNotice 为无法进入模型对话的消息生成用户提示。
func feishuUnsupportedNotice(event feishu.MessageEvent) string {
	switch event.MessageType {
	case "image":
		return "当前机器人暂不支持图片消息，请用文字描述图片内容或直接提问。"
	case "file":
		return "当前机器人暂不支持文件消息，请粘贴文件中的关键文字后再提问。"
	case "audio":
		return "当前机器人暂不支持语音消息，请改用文字发送。"
	case "media":
		return "当前机器人暂不支持视频消息，请用文字描述视频内容。"
	case "sticker":
		return "当前机器人暂不支持表情消息，请直接输入问题。"
	case "post":
		return "没有读取到富文本正文，请改用纯文字发送。"
	default:
		return "没有读取到文字内容，请补充要咨询的问题。"
	}
}

// feishuBusinessNotice 把确定性业务错误映射为用户提示；第二个返回值表示是否应立即终止重试。
func feishuBusinessNotice(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrBudgetExceeded):
		return "今天的可用额度已用完，请明天再试或联系管理员。", true
	case errors.Is(err, ErrForbidden):
		return "当前身份无权继续该会话，请联系管理员。", true
	case errors.Is(err, ErrResourceConflict):
		return "会话状态已变化，请重新发送消息开始新对话。", true
	case errors.Is(err, ErrInvalidConfig):
		return "机器人配置不完整，请联系管理员。", true
	default:
		return "", false
	}
}

// sendNotice 尽力发送与 Run 无关的系统提示；失败只记录日志，不影响事件终态。
func (w *FeishuEventWorker) sendNotice(ctx context.Context, record FeishuEventRecord, event feishu.MessageEvent, threadID string, botID uuid.UUID, text string) {
	if w.notices == nil {
		w.logger.Info("feishu notice skipped: sender is not configured",
			"event_id", record.EventID, "message_type", event.MessageType)
		return
	}
	route := FeishuNoticeRoute{
		AppID: record.AppID, BotID: botID, DefaultRoute: botID == uuid.Nil,
		ChatID: event.ChatID, ThreadID: threadID, ReplyToMessageID: event.MessageID,
	}
	if err := w.notices.SendNotice(ctx, route, text); err != nil {
		w.logger.Warn("send feishu notice failed",
			"event_id", record.EventID, "chat_id", event.ChatID, "error", err)
	}
}

// threadKey 计算话题键与根消息别名；单聊固定 p2p，群聊无话题时按策略忽略或使用根消息过渡别名。
// 根消息别名同时用于话题创建后的追问回退查找，保证主时间线 @ 与话题内追问复用同一 Session。
func (w *FeishuEventWorker) threadKey(event feishu.MessageEvent) (string, string, bool) {
	if event.ChatType != feishu.ChatTypeGroup {
		return "p2p", "", false
	}
	if key := event.ThreadKey(); key != "" {
		rootAlias := event.RootID
		if event.ThreadID == "" && event.RootID == "" {
			// parent_id 只能作为过渡别名，仍需记录 root_message_id 便于后续合并。
			rootAlias = event.ParentID
		}
		return key, rootAlias, false
	}
	if !w.config.AllowRootReplyFallback {
		// 禁止回退为群级共享 Session；没有话题键时直接忽略并等待用户在新话题中 @ 机器人。
		return "", "", true
	}
	// 主时间线 @ 机器人：先以根消息 ID 作为过渡话题键建会话，首条卡片回复再由飞书创建真实话题。
	return event.MessageID, event.MessageID, false
}

// findConversation 优先使用按应用隔离的检索能力，兼容未实现该能力的历史测试替身。
func (w *FeishuEventWorker) findConversation(ctx context.Context, appID, tenantKey, chatID, threadID, rootMessageID string) (FeishuConversationBinding, bool, error) {
	if scoped, ok := w.conversations.(FeishuConversationAppScopedRepository); ok {
		return scoped.FindConversationForApp(ctx, appID, tenantKey, chatID, threadID, rootMessageID)
	}
	return w.conversations.FindConversation(ctx, tenantKey, chatID, threadID, rootMessageID)
}

// createConversation 在同一事务创建 Session、所有者成员与话题绑定。
func (w *FeishuEventWorker) createConversation(ctx context.Context, userID uuid.UUID, appID, tenantKey string, agentID *uuid.UUID, event feishu.MessageEvent, threadID, rootMessageID string) (FeishuConversationBinding, error) {
	sessionID := uuid.New()
	// 群聊话题禁止注入个人长期记忆与画像，单聊保持私有记忆策略。
	memoryPolicy := SessionMemoryPrivate
	if event.ChatType == feishu.ChatTypeGroup {
		memoryPolicy = SessionMemoryGroup
	}
	session := Session{
		ID: sessionID, UserID: userID, AgentID: agentID, Title: feishuTitle(event.ChatID), Source: SessionSourceFeishu,
		MemoryPolicy: memoryPolicy, Status: SessionActive, Version: 1,
	}
	binding := FeishuConversationBinding{
		ID: uuid.New(), UserID: userID, Provider: "feishu", TenantKey: tenantKey, AppID: appID,
		ChatID: event.ChatID, ThreadID: threadID, RootMessageID: rootMessageID,
		SessionID: sessionID, Status: FeishuBindingActive,
	}
	created, createdSession, err := w.conversations.EnsureConversation(ctx, binding, session,
		mutationEvent(userID, "session.created", "session", sessionID))
	if err != nil {
		return FeishuConversationBinding{}, err
	}
	_ = createdSession
	return created, nil
}

// failJob 记录回执失败并让 Job 退避重试或进入死信。
// processCardAction 处理飞书交互卡片审批按钮回调（card.action.trigger）。
// 仅当操作人映射的内部 user_id 与目标 Run 归属一致时审批才会生效，防止群内其他成员越权批准工具执行。
func (w *FeishuEventWorker) processCardAction(ctx context.Context, record FeishuEventRecord, envelope feishu.Envelope) (string, error) {
	if w.approvals == nil {
		return FeishuEventIgnored, nil
	}
	if envelope.Header.AppID != "" && envelope.Header.AppID != record.AppID {
		return FeishuEventIgnored, nil
	}
	cardEvent, err := feishu.ParseCardActionEvent(envelope.Event)
	if err != nil {
		w.logger.Warn("ignore invalid feishu card action", "event_id", record.EventID, "error", err)
		return FeishuEventIgnored, nil
	}
	action, _ := cardEvent.ActionValue["action"].(string)
	if action != "tool_approval" {
		return FeishuEventIgnored, nil
	}
	runIDRaw, _ := cardEvent.ActionValue["run_id"].(string)
	approvalIDRaw, _ := cardEvent.ActionValue["approval_id"].(string)
	decision, _ := cardEvent.ActionValue["decision"].(string)
	runID, err := uuid.Parse(strings.TrimSpace(runIDRaw))
	if err != nil {
		return FeishuEventIgnored, nil
	}
	approvalID, err := uuid.Parse(strings.TrimSpace(approvalIDRaw))
	if err != nil {
		return FeishuEventIgnored, nil
	}
	decision = strings.ToLower(strings.TrimSpace(decision))
	if decision != string(ApprovalDecisionApprove) && decision != string(ApprovalDecisionDeny) {
		return FeishuEventIgnored, nil
	}
	tenantKey := strings.TrimSpace(record.TenantKey)
	if tenantKey == "" {
		tenantKey = strings.TrimSpace(cardEvent.TenantKey)
	}
	if tenantKey == "" {
		return FeishuEventIgnored, nil
	}
	// 审批回调只允许已绑定且启用的内部用户操作；使用只读查询，防止未注册群成员误点按钮静默创建垃圾用户。
	finder, ok := w.identities.(FeishuIdentityFinder)
	if !ok {
		w.logger.Warn("feishu card approval ignored because identity store does not support read-only lookup", "event_id", record.EventID)
		return FeishuEventIgnored, nil
	}
	identity, found, err := finder.Find(ctx, tenantKey, cardEvent.OperatorOpenID)
	if err != nil {
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrInvalidConfig) {
			w.logger.Warn("feishu card approval ignored for disabled or invalid operator",
				"event_id", record.EventID, "run_id", runID, "approval_id", approvalID, "error", err)
			return FeishuEventIgnored, nil
		}
		return "", err
	}
	if !found || identity.UserID == uuid.Nil {
		w.logger.Warn("feishu card approval ignored for unregistered operator",
			"event_id", record.EventID, "run_id", runID, "approval_id", approvalID)
		return FeishuEventIgnored, nil
	}
	principal := Principal{UserID: identity.UserID, Role: RoleUser}
	if _, err := w.approvals.DecideApproval(ctx, principal, runID, approvalID, decision); err != nil {
		if errors.Is(err, ErrResourceNotFound) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrResourceConflict) || errors.Is(err, ErrInvalidConfig) {
			w.logger.Warn("feishu card approval rejected or already settled",
				"event_id", record.EventID, "run_id", runID, "approval_id", approvalID, "user_id", identity.UserID, "error", err)
			return FeishuEventIgnored, nil
		}
		return "", err
	}
	w.logger.Info("feishu card approval decided",
		"event_id", record.EventID, "run_id", runID, "approval_id", approvalID, "user_id", identity.UserID, "decision", decision)
	return FeishuEventProcessed, nil
}

func (w *FeishuEventWorker) failJob(ctx context.Context, job Job, eventID string, err error) {
	reason := feishuErrorCode(err)
	w.logger.Warn("feishu event processing failed", "job_id", job.ID, "event_id", eventID, "error", reason)
	status := FeishuEventFailed
	if job.Attempts >= job.MaxAttempts {
		status = FeishuEventDead
	}
	_ = w.events.MarkEventStatus(context.WithoutCancel(ctx), eventID, status, reason, w.clock())
	_ = w.jobs.Fail(context.WithoutCancel(ctx), job.ID, w.config.WorkerID, job.FencingToken,
		w.clock().Add(feishuBackoff(job.Attempts)), reason, w.clock())
}

// feishuBackoff 计算指数退避时间，最大 10 分钟。
func feishuBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := time.Duration(1<<min(attempts, 9)) * time.Second
	if delay > 10*time.Minute {
		delay = 10 * time.Minute
	}
	return delay
}

// decodeFeishuEventJob 从任务载荷读取事件 ID。
func decodeFeishuEventJob(job Job) (string, error) {
	value, _ := job.Payload["event_id"].(string)
	if value == "" {
		return "", invalid("feishu event job is missing event id")
	}
	return value, nil
}

// feishuTitle 生成会话标题，避免把消息正文写入标题。
func feishuTitle(chatID string) string {
	if len(chatID) > 60 {
		chatID = chatID[:60]
	}
	return "飞书会话 " + chatID
}
