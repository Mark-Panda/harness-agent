// 飞书长连接：由服务主动与飞书建立 WebSocket，适合无法暴露公网回调的部署。
package feishu

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	larkdispatcher "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// LongConnectionBot 是一条长连接使用的机器人应用凭据。
type LongConnectionBot struct {
	// ID 系统内机器人 ID，用于事件入库与审计。
	ID string
	// AppID 飞书应用 App ID。
	AppID string
	// AppSecret 飞书应用 App Secret，仅保存在内存。
	AppSecret string
}

// LongConnectionHandler 接收长连接事件原始载荷。
type LongConnectionHandler func(ctx context.Context, botID, appID string, body []byte) error

// LongConnectionLoader 读取当前应启用的机器人凭据，供运行期周期性协调。
type LongConnectionLoader func(ctx context.Context) ([]LongConnectionBot, error)

// LongConnectionConfig 是长连接运行配置。
type LongConnectionConfig struct {
	// Bots 启动时需要建立长连接的机器人。
	Bots []LongConnectionBot
	// LoadBots 非空时周期性加载最新机器人，处理新增、停用、删除与凭据轮换。
	LoadBots LongConnectionLoader
	// RefreshInterval 动态配置刷新间隔，默认 10 秒。
	RefreshInterval time.Duration
	// Handler 处理收到的原始事件。
	Handler LongConnectionHandler
	// Logger 运行日志；为空时使用默认 logger。
	Logger *slog.Logger
}

// longConnectionBotState 记录单条连接的运行句柄与最近一次错误。
type longConnectionBotState struct {
	bot     LongConnectionBot
	cancel  context.CancelFunc
	lastErr error
}

// longConnectionClient 抽象单条飞书 WebSocket 客户端，便于测试并在退出时显式关闭连接。
type longConnectionClient interface {
	Start(ctx context.Context) error
	Close()
}

// longConnectionClientHooks 将底层 WebSocket 生命周期回调透传给 runBot。
type longConnectionClientHooks struct {
	onReady        func()
	onDisconnected func()
	onError        func(error)
}

type longConnectionClientFactory func(bot LongConnectionBot, dispatcher *larkdispatcher.EventDispatcher, hooks longConnectionClientHooks) longConnectionClient

// LongConnection 为每个机器人维持一条飞书 WebSocket 长连接，并支持运行期协调。
type LongConnection struct {
	initialBots     []LongConnectionBot
	loadBots        LongConnectionLoader
	refreshInterval time.Duration
	initialBackoff  time.Duration
	handler         LongConnectionHandler
	logger          *slog.Logger
	// worker 与 clientFactory 可在包内测试中替换，避免建立真实飞书连接。
	worker        func(context.Context, LongConnectionBot)
	clientFactory longConnectionClientFactory

	mu          sync.Mutex
	bots        map[string]*longConnectionBotState
	lastLoadErr error
	workers     sync.WaitGroup
}

// NewLongConnection 构造长连接运行器；没有机器人且未配置加载器时 Start 立即返回。
func NewLongConnection(config LongConnectionConfig) (*LongConnection, error) {
	if config.Handler == nil {
		return nil, fmt.Errorf("feishu long connection handler is required")
	}
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}
	refreshInterval := config.RefreshInterval
	if refreshInterval <= 0 {
		refreshInterval = 10 * time.Second
	}
	return &LongConnection{
		initialBots: sanitizeLongConnectionBots(config.Bots), loadBots: config.LoadBots,
		refreshInterval: refreshInterval, handler: config.Handler, logger: logger,
		bots: make(map[string]*longConnectionBotState),
	}, nil
}

// Start 运行连接协调器，直到上下文取消；加载器非空时即使没有初始机器人也持续等待配置。
func (l *LongConnection) Start(ctx context.Context) {
	if len(l.initialBots) == 0 && l.loadBots == nil {
		l.logger.Warn("feishu long connection has no enabled bots")
		return
	}
	l.reconcile(ctx, l.initialBots)
	if l.loadBots == nil {
		<-ctx.Done()
		l.stopAll()
		l.wait()
		return
	}
	ticker := time.NewTicker(l.refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			l.stopAll()
			l.wait()
			return
		case <-ticker.C:
			bots, err := l.loadBots(ctx)
			if err != nil {
				if ctx.Err() == nil {
					l.mu.Lock()
					l.lastLoadErr = err
					l.mu.Unlock()
					l.logger.Warn("refresh feishu long connection bots failed", "error", err)
				}
				continue
			}
			l.mu.Lock()
			l.lastLoadErr = nil
			l.mu.Unlock()
			l.reconcile(ctx, bots)
		}
	}
}

// sanitizeLongConnectionBots 过滤无效凭据并按机器人 ID 去重，最后一次配置生效。
func sanitizeLongConnectionBots(bots []LongConnectionBot) []LongConnectionBot {
	byID := make(map[string]LongConnectionBot, len(bots))
	for _, bot := range bots {
		if strings.TrimSpace(bot.ID) == "" || strings.TrimSpace(bot.AppID) == "" || strings.TrimSpace(bot.AppSecret) == "" {
			continue
		}
		byID[bot.ID] = bot
	}
	result := make([]LongConnectionBot, 0, len(byID))
	for _, bot := range byID {
		result = append(result, bot)
	}
	return result
}

// reconcile 只启动新增或凭据变化的连接，只停止删除或变化的连接，未变化的连接保持不动。
func (l *LongConnection) reconcile(ctx context.Context, bots []LongConnectionBot) {
	desiredList := sanitizeLongConnectionBots(bots)
	desired := make(map[string]LongConnectionBot, len(desiredList))
	for _, bot := range desiredList {
		desired[bot.ID] = bot
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, state := range l.bots {
		bot, keep := desired[id]
		if keep && state.bot == bot {
			continue
		}
		state.cancel()
		delete(l.bots, id)
	}
	for id, bot := range desired {
		if _, exists := l.bots[id]; exists {
			continue
		}
		workerContext, cancel := context.WithCancel(ctx)
		state := &longConnectionBotState{bot: bot, cancel: cancel}
		l.bots[id] = state
		worker := l.worker
		if worker == nil {
			worker = l.runBot
		}
		l.workers.Add(1)
		go func(bot LongConnectionBot, workerContext context.Context) {
			defer l.workers.Done()
			worker(workerContext, bot)
		}(bot, workerContext)
	}
}

// stopAll 取消全部连接；实际退出由 wait 等待。
func (l *LongConnection) stopAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, state := range l.bots {
		state.cancel()
	}
}

// wait 等待所有已启动的连接退出。
func (l *LongConnection) wait() {
	l.workers.Wait()
}

// setBotError 更新仍然活跃的连接的最近错误，已删除连接的旧 goroutine 不得污染新状态。
func (l *LongConnection) setBotError(bot LongConnectionBot, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if state, exists := l.bots[bot.ID]; exists && state.bot == bot {
		state.lastErr = err
	}
}

// Health 返回配置刷新或长连接重试状态；没有启用机器人属于正常空配置。
func (l *LongConnection) Health() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastLoadErr != nil {
		return fmt.Errorf("feishu long connection configuration refresh failed")
	}
	for id, state := range l.bots {
		if state.lastErr != nil {
			return fmt.Errorf("feishu long connection bot %s is unavailable", id)
		}
	}
	return nil
}

func defaultLongConnectionClientFactory(bot LongConnectionBot, dispatcher *larkdispatcher.EventDispatcher, hooks longConnectionClientHooks) longConnectionClient {
	return larkws.NewClient(bot.AppID, bot.AppSecret,
		larkws.WithEventHandler(dispatcher),
		// 禁用 SDK 内部无限重连，改由 runBot 结合 ctx.Done() 与退避策略统一托管，
		// 避免机器人删除、停用或服务停机时连接无法退出。
		larkws.WithAutoReconnect(false),
		larkws.WithOnReady(hooks.onReady),
		larkws.WithOnDisconnected(hooks.onDisconnected),
		larkws.WithOnError(hooks.onError),
		larkws.WithLogLevel(larkcore.LogLevelInfo),
	)
}

// buildEventDispatcher 构造单个机器人的事件与交互卡片回调分发器。
func (l *LongConnection) buildEventDispatcher(ctx context.Context, bot LongConnectionBot) *larkdispatcher.EventDispatcher {
	eventDispatcher := larkdispatcher.NewEventDispatcher("", "")
	// 订阅对话消息事件，其余事件由入库后的 Worker 统一忽略。
	for _, eventType := range []string{EventTypeMessageReceive, EventTypeMessageRecalled, EventTypeMessageUpdated} {
		eventType := eventType
		eventDispatcher.OnCustomizedEvent(eventType, func(handlerCtx context.Context, request *larkevent.EventReq) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			l.setBotError(bot, nil)
			return l.handler(handlerCtx, bot.ID, bot.AppID, request.Body)
		})
	}
	// 交互卡片回调（card.action.trigger）必须通过 OnP2CardActionTrigger 注册，
	// 才能向飞书客户端立即返回 toast 提示并保持协议兼容。
	eventDispatcher.OnP2CardActionTrigger(func(handlerCtx context.Context, event *larkcallback.CardActionTriggerEvent) (*larkcallback.CardActionTriggerResponse, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		l.setBotError(bot, nil)
		var body []byte
		if event != nil && event.EventReq != nil {
			body = event.EventReq.Body
		}
		if err := l.handler(handlerCtx, bot.ID, bot.AppID, body); err != nil {
			return nil, err
		}
		var actionValue map[string]any
		if event != nil && event.Event != nil && event.Event.Action != nil {
			actionValue = event.Event.Action.Value
		}
		toast := CardActionAckToast(actionValue)
		return &larkcallback.CardActionTriggerResponse{
			Toast: &larkcallback.Toast{Type: toast.Type, Content: toast.Content},
		}, nil
	})
	return eventDispatcher
}

// runBot 建立单条连接；连接异常退出或断开后按退避重试，上下文取消时主动关闭底层连接并立即返回。
func (l *LongConnection) runBot(ctx context.Context, bot LongConnectionBot) {
	initialBackoff := l.initialBackoff
	if initialBackoff <= 0 {
		initialBackoff = 5 * time.Second
	}
	const healthyResetWindow = 30 * time.Second
	const closeWaitLimit = 2 * time.Second
	factory := l.clientFactory
	if factory == nil {
		factory = defaultLongConnectionClientFactory
	}
	backoff := initialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		l.logger.Info("feishu long connection starting", "bot_id", bot.ID, "app_id", bot.AppID)
		eventDispatcher := l.buildEventDispatcher(ctx, bot)
		ready := make(chan struct{})
		var readyOnce sync.Once
		disconnected := make(chan struct{}, 1)
		client := factory(bot, eventDispatcher, longConnectionClientHooks{
			onReady: func() {
				readyOnce.Do(func() { close(ready) })
				if ctx.Err() == nil {
					l.setBotError(bot, nil)
				}
			},
			onDisconnected: func() {
				select {
				case disconnected <- struct{}{}:
				default:
				}
			},
			onError: func(err error) {
				if err != nil && ctx.Err() == nil {
					l.setBotError(bot, err)
				}
			},
		})
		started := time.Now()
		// oapi-sdk-go v3 的 ws.Client.Start 在建连成功后以无条件 select{} 阻塞且不监听 ctx.Done()；
		// 放在独立协程中运行，由外层 select 统一响应 ctx 取消与断线回调并显式 Close() 释放连接。
		errCh := make(chan error, 1)
		go func() {
			errCh <- client.Start(ctx)
		}()

		var err error
		select {
		case <-ctx.Done():
			select {
			case <-ready:
				client.Close()
			case <-errCh:
			case <-time.After(closeWaitLimit):
				go func() {
					select {
					case <-ready:
						client.Close()
					case <-errCh:
					}
				}()
			}
			return
		case <-disconnected:
			client.Close()
			err = fmt.Errorf("feishu long connection disconnected")
		case err = <-errCh:
			if err == nil {
				err = fmt.Errorf("connection stopped unexpectedly")
			}
		}

		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= healthyResetWindow {
			backoff = initialBackoff
		}
		l.setBotError(bot, err)
		l.logger.Warn("feishu long connection stopped, retrying", "bot_id", bot.ID, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}
