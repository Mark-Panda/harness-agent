package data

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// runEventChannelPrefix 是 Run 事件通知频道前缀，频道名为前缀加 Run ID。
const runEventChannelPrefix = "harness:run-events:"

// runEventReconnectDelay Redis 订阅断开后的重连间隔。
const runEventReconnectDelay = time.Second

// RunEventBus 基于 Redis Pub/Sub 向本实例的 SSE 连接广播「Run 有新事件」通知。
// 订阅端按 Run ID 扇出到本地等待者；通知只承载信号，不承载事件内容，事件仍从 PostgreSQL 读取。
type RunEventBus struct {
	// client Redis 客户端，支持单机与集群。
	client redis.UniversalClient
	// instanceID 本进程唯一标识，用于过滤自发自收的 Redis 广播，避免本地 fanout + PSUBSCRIBE 双倍查库。
	instanceID string
	// pubCh 异步有界发布队列，防止 Redis 抖动时 1s 同步 Publish 阻塞 ExecutionWorker 流式写入。
	pubCh chan uuid.UUID
	// mu 保护 subscribers 与 activePubSub。
	mu sync.Mutex
	// subscribers Run ID 到等待者集合。
	subscribers map[uuid.UUID]map[chan struct{}]struct{}
	// activePubSub 当前活跃的 Redis 订阅连接，供 Close 及时中断读取。
	activePubSub *redis.PubSub
	// ctx / cancel 取消在途订阅与重连请求。
	ctx    context.Context
	cancel context.CancelFunc
	// stop 关闭信号。
	stop chan struct{}
	// wg 追踪 publishLoop 与 subscribeLoop，保证 Close 返回后所有后台协程已完全退出。
	wg sync.WaitGroup
	// once 保证 Close 幂等。
	once sync.Once
}

// NewRunEventBus 构造事件总线并启动订阅与异步发布协程；client 为空时返回 nil，调用方按无通知模式降级。
func NewRunEventBus(client redis.UniversalClient) *RunEventBus {
	if client == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	bus := &RunEventBus{
		client:      client,
		instanceID:  uuid.NewString(),
		pubCh:       make(chan uuid.UUID, 1024),
		subscribers: map[uuid.UUID]map[chan struct{}]struct{}{},
		ctx:         ctx,
		cancel:      cancel,
		stop:        make(chan struct{}),
	}
	bus.wg.Add(2)
	go bus.publishLoop()
	go bus.subscribeLoop()
	return bus
}

// Publish 通知指定 Run 有新事件；先本地扇出保证同实例即时可见，再非阻塞入队异步广播到其他实例。
// 队列满或 Redis 抖动时静默丢弃加速信号，绝不阻塞 ExecutionWorker，SSE 3 秒兜底轮询仍可覆盖。
func (b *RunEventBus) Publish(_ context.Context, runID uuid.UUID) {
	if b == nil || runID == uuid.Nil {
		return
	}
	b.fanout(runID)
	select {
	case b.pubCh <- runID:
	default:
	}
}

// publishLoop 异步消费发布队列并批量合并不重复的 Run 通知，通过单次 Pipeline 广播隔离 Redis 延迟。
func (b *RunEventBus) publishLoop() {
	defer b.wg.Done()
	for {
		select {
		case <-b.stop:
			return
		case runID := <-b.pubCh:
			select {
			case <-b.stop:
				return
			default:
			}
			// 合并队列中短时间内堆积的同 Run 信号，降低高频 256B delta 下的 Redis 压力。
			batch := map[uuid.UUID]struct{}{runID: {}}
		drain:
			for len(batch) < 64 {
				select {
				case <-b.stop:
					return
				case nextID := <-b.pubCh:
					batch[nextID] = struct{}{}
				default:
					break drain
				}
			}
			pubCtx, cancel := context.WithTimeout(b.ctx, time.Second)
			pipe := b.client.Pipeline()
			for id := range batch {
				pipe.Publish(pubCtx, runEventChannelPrefix+id.String(), b.instanceID)
			}
			_, _ = pipe.Exec(pubCtx)
			cancel()
		}
	}
}

// Subscribe 订阅指定 Run 的通知；返回信号通道与退订函数。
func (b *RunEventBus) Subscribe(runID uuid.UUID) (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)
	if b == nil {
		return channel, func() {}
	}
	b.mu.Lock()
	waiters := b.subscribers[runID]
	if waiters == nil {
		waiters = map[chan struct{}]struct{}{}
		b.subscribers[runID] = waiters
	}
	waiters[channel] = struct{}{}
	b.mu.Unlock()
	var once sync.Once
	return channel, func() {
		once.Do(func() {
			b.mu.Lock()
			if current := b.subscribers[runID]; current != nil {
				delete(current, channel)
				if len(current) == 0 {
					delete(b.subscribers, runID)
				}
			}
			b.mu.Unlock()
		})
	}
}

// Close 停止订阅与发布协程、关闭活跃 PubSub 连接并等待全部后台协程退出；重复调用安全。
func (b *RunEventBus) Close() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		if b.cancel != nil {
			b.cancel()
		}
		close(b.stop)
		b.mu.Lock()
		active := b.activePubSub
		b.activePubSub = nil
		b.mu.Unlock()
		if active != nil {
			_ = active.Close()
		}
		b.wg.Wait()
	})
}

// fanout 向本实例等待者发送非阻塞信号；通道缓冲为 1，重复通知会被合并。
func (b *RunEventBus) fanout(runID uuid.UUID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for channel := range b.subscribers[runID] {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}

// subscribeLoop 维护 Redis 订阅；连接断开后按固定间隔重连，直到总线关闭。
func (b *RunEventBus) subscribeLoop() {
	defer b.wg.Done()
	for {
		select {
		case <-b.stop:
			return
		default:
		}
		pubsub := b.client.PSubscribe(b.ctx, runEventChannelPrefix+"*")
		b.mu.Lock()
		select {
		case <-b.stop:
			b.mu.Unlock()
			_ = pubsub.Close()
			return
		default:
			b.activePubSub = pubsub
		}
		b.mu.Unlock()
		// Receive 等待订阅确认，避免把确认前的事件当作已订阅。
		subscribeCtx, cancel := context.WithTimeout(b.ctx, 5*time.Second)
		_, err := pubsub.Receive(subscribeCtx)
		cancel()
		if err != nil {
			b.clearPubSub(pubsub)
			_ = pubsub.Close()
			if !b.waitReconnect() {
				return
			}
			continue
		}
		channels := pubsub.Channel()
	loop:
		for {
			select {
			case <-b.stop:
				b.clearPubSub(pubsub)
				_ = pubsub.Close()
				return
			case message, ok := <-channels:
				if !ok {
					break loop
				}
				// 忽略本实例自己发出的通知（Publish 已执行过本地 fanout），避免单事件触发双倍 PG 查库。
				if message.Payload == b.instanceID {
					continue
				}
				runID := strings.TrimPrefix(message.Channel, runEventChannelPrefix)
				if parsed, parseErr := uuid.Parse(runID); parseErr == nil {
					b.fanout(parsed)
				}
			}
		}
		b.clearPubSub(pubsub)
		_ = pubsub.Close()
		if !b.waitReconnect() {
			return
		}
	}
}

func (b *RunEventBus) clearPubSub(pubsub *redis.PubSub) {
	b.mu.Lock()
	if b.activePubSub == pubsub {
		b.activePubSub = nil
	}
	b.mu.Unlock()
}

// waitReconnect 等待重连间隔；总线已关闭时返回 false。
func (b *RunEventBus) waitReconnect() bool {
	timer := time.NewTimer(runEventReconnectDelay)
	defer timer.Stop()
	select {
	case <-b.stop:
		return false
	case <-timer.C:
		return true
	}
}
