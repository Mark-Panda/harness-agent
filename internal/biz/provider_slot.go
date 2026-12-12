package biz

import (
	"context"
	"sync"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/google/uuid"
)

// providerSlotRenewInterval 控制后台 LLM 任务持有可续租并发槽位时的续租周期。
const providerSlotRenewInterval = 30 * time.Second

// acquireProviderSlot 获取供应商级并发舱壁槽位；当限流器支持可续租租约时在槽位释放前自动续租，
// 避免多轮分块摘要等长后台任务超过初始 lease 后槽位被提前回收。
// 限流存储不可用时按失败开放策略放行，与 ExecutionWorker 保持一致。
func acquireProviderSlot(ctx context.Context, limiter model.ConcurrencyLimiter, providerID uuid.UUID) (func(), bool) {
	if limiter == nil || providerID == uuid.Nil {
		return func() {}, true
	}
	key := "provider:" + providerID.String()
	if renewable, ok := limiter.(model.RenewableConcurrencyLimiter); ok {
		lease, acquired, err := renewable.TryAcquireLease(ctx, key)
		if err != nil {
			return func() {}, true
		}
		if !acquired {
			return nil, false
		}
		renewCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(providerSlotRenewInterval)
			defer ticker.Stop()
			for {
				select {
				case <-renewCtx.Done():
					return
				case <-ticker.C:
					_ = lease.Renew(renewCtx)
				}
			}
		}()
		var once sync.Once
		return func() {
			once.Do(func() {
				cancel()
				<-done
				lease.Release()
			})
		}, true
	}
	release, acquired, err := limiter.TryAcquire(ctx, key)
	if err != nil {
		return func() {}, true
	}
	if !acquired {
		return nil, false
	}
	if release == nil {
		return func() {}, true
	}
	return release, true
}
