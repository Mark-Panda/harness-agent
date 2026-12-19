package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	larkdispatcher "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// TestLongConnectionReconcilesBotsAndReportsHealth 验证新增、删除、凭据轮换与健康状态恢复。
func TestLongConnectionReconcilesBotsAndReportsHealth(t *testing.T) {
	aV1 := LongConnectionBot{ID: "bot-a", AppID: "cli-a", AppSecret: "secret-a-1"}
	bV1 := LongConnectionBot{ID: "bot-b", AppID: "cli-b", AppSecret: "secret-b-1"}
	bV2 := LongConnectionBot{ID: "bot-b", AppID: "cli-b", AppSecret: "secret-b-2"}
	var configMu sync.Mutex
	desired := []LongConnectionBot{aV1}
	var loadErr error
	connection, err := NewLongConnection(LongConnectionConfig{
		Bots: desired,
		LoadBots: func(context.Context) ([]LongConnectionBot, error) {
			configMu.Lock()
			defer configMu.Unlock()
			return append([]LongConnectionBot(nil), desired...), loadErr
		},
		RefreshInterval: 10 * time.Millisecond,
		Handler:         func(context.Context, string, string, []byte) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 16)
	cancelled := make(chan string, 16)
	key := func(bot LongConnectionBot) string { return bot.ID + ":" + bot.AppSecret }
	connection.worker = func(ctx context.Context, bot LongConnectionBot) {
		started <- key(bot)
		<-ctx.Done()
		cancelled <- key(bot)
	}
	setDesired := func(bots ...LongConnectionBot) {
		configMu.Lock()
		desired = append([]LongConnectionBot(nil), bots...)
		loadErr = nil
		configMu.Unlock()
	}
	assertEvent := func(channel <-chan string, want string) {
		t.Helper()
		select {
		case got := <-channel:
			if got != want {
				t.Fatalf("event = %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	waitHealth := func(wantError bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			err := connection.Health()
			if (err != nil) == wantError {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("health error = %v, wantError = %t", err, wantError)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		connection.Start(ctx)
		close(done)
	}()
	assertEvent(started, key(aV1))

	// 新增机器人不影响已有连接。
	setDesired(aV1, bV1)
	assertEvent(started, key(bV1))
	// 凭据轮换只重建对应机器人。
	setDesired(aV1, bV2)
	assertEvent(cancelled, key(bV1))
	assertEvent(started, key(bV2))
	// 停用或删除机器人会取消对应连接。
	setDesired(bV2)
	assertEvent(cancelled, key(aV1))

	connection.setBotError(bV2, errors.New("connection failed"))
	waitHealth(true)
	connection.setBotError(bV2, nil)
	waitHealth(false)
	configMu.Lock()
	loadErr = errors.New("database unavailable")
	configMu.Unlock()
	waitHealth(true)
	setDesired(bV2)
	waitHealth(false)

	cancel()
	assertEvent(cancelled, key(bV2))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("long connection did not stop")
	}
}

type fakeLongConnClient struct {
	start  func(ctx context.Context) error
	closed atomic.Int32
}

func (f *fakeLongConnClient) Start(ctx context.Context) error {
	return f.start(ctx)
}

func (f *fakeLongConnClient) Close() {
	f.closed.Add(1)
}

// TestLongConnectionRunBotShutdownDisconnectAndCardDispatch 验证阻塞式 Start 在取消时立即 Close 退出、断线后自动重连，以及卡片回调返回 toast。
func TestLongConnectionRunBotShutdownDisconnectAndCardDispatch(t *testing.T) {
	var receivedMu sync.Mutex
	var receivedBodies [][]byte
	conn, err := NewLongConnection(LongConnectionConfig{
		Bots: []LongConnectionBot{{ID: "bot-1", AppID: "cli_1", AppSecret: "sec_1"}},
		Handler: func(_ context.Context, botID, appID string, body []byte) error {
			if botID != "bot-1" || appID != "cli_1" {
				return errors.New("unexpected bot routing")
			}
			receivedMu.Lock()
			receivedBodies = append(receivedBodies, append([]byte(nil), body...))
			receivedMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	conn.initialBackoff = 5 * time.Millisecond

	// 验证 buildEventDispatcher 同时处理消息事件与交互卡片回调并返回即时 toast。
	dispatchCtx, dispatchCancel := context.WithCancel(context.Background())
	dispatcher := conn.buildEventDispatcher(dispatchCtx, LongConnectionBot{ID: "bot-1", AppID: "cli_1"})
	msgPayload := []byte(`{"schema":"2.0","header":{"event_id":"e1","event_type":"im.message.receive_v1","app_id":"cli_1"},"event":{}}`)
	if resp, err := dispatcher.Do(context.Background(), msgPayload); err != nil || resp != nil {
		t.Fatalf("message dispatch = (%v, %v)", resp, err)
	}
	cardPayload := []byte(`{"schema":"2.0","header":{"event_id":"e2","event_type":"card.action.trigger","app_id":"cli_1"},"event":{"operator":{"open_id":"ou_1"},"action":{"tag":"button","value":{"action":"tool_approval","decision":"approve"}}}}`)
	resp, err := dispatcher.Do(context.Background(), cardPayload)
	if err != nil {
		t.Fatalf("card dispatch error = %v", err)
	}
	cardResp, ok := resp.(*larkcallback.CardActionTriggerResponse)
	if !ok || cardResp == nil || cardResp.Toast == nil || cardResp.Toast.Content != "已提交批准请求，正在处理" {
		raw, _ := json.Marshal(resp)
		t.Fatalf("unexpected card dispatch response: %s", raw)
	}
	// 上下文取消后不得继续转发延迟到达的帧。
	dispatchCancel()
	if _, err := dispatcher.Do(context.Background(), cardPayload); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled dispatcher error = %v, want context.Canceled", err)
	}
	receivedMu.Lock()
	gotCount := len(receivedBodies)
	receivedMu.Unlock()
	if gotCount != 2 {
		t.Fatalf("received bodies = %d, want 2", gotCount)
	}

	// 验证 runBot 面对模拟 SDK 无条件 select{} 阻塞的客户端时：
	// 第 1 次建连后断线 -> 触发 Close 并退避重连；
	// 第 2 次启动返回错误 -> 退避重连；
	// 第 3 次建连后取消 ctx -> 触发 Close 并立即退出，不阻塞停机。
	var attempts atomic.Int32
	var clients []*fakeLongConnClient
	var clientsMu sync.Mutex
	thirdReady := make(chan struct{})
	conn.clientFactory = func(_ LongConnectionBot, _ *larkdispatcher.EventDispatcher, hooks longConnectionClientHooks) longConnectionClient {
		attempt := attempts.Add(1)
		blocker := make(chan struct{})
		client := &fakeLongConnClient{
			start: func(_ context.Context) error {
				switch attempt {
				case 1:
					hooks.onReady()
					go func() {
						time.Sleep(10 * time.Millisecond)
						hooks.onError(errors.New("socket broken"))
						hooks.onDisconnected()
					}()
					<-blocker // 模拟 larkws.Client.Start 内部无条件 select{}
					return nil
				case 2:
					return errors.New("bootstrap failed")
				default:
					hooks.onReady()
					close(thirdReady)
					<-blocker // 模拟 larkws.Client.Start 内部无条件 select{}
					return nil
				}
			},
		}
		clientsMu.Lock()
		clients = append(clients, client)
		clientsMu.Unlock()
		return client
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		conn.Start(runCtx)
		close(done)
	}()
	select {
	case <-thirdReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for reconnect attempt 3 (attempts=%d)", attempts.Load())
	}
	if err := conn.Health(); err != nil {
		t.Fatalf("expected healthy after reconnect onReady, got %v", err)
	}
	runCancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("LongConnection.Start hung on shutdown")
	}
	clientsMu.Lock()
	defer clientsMu.Unlock()
	if len(clients) < 3 {
		t.Fatalf("clients created = %d, want >= 3", len(clients))
	}
	if clients[0].closed.Load() == 0 {
		t.Fatal("expected Close() after disconnect on attempt 1")
	}
	if clients[2].closed.Load() == 0 {
		t.Fatal("expected Close() on shutdown for active attempt 3")
	}
}
