package model

import "context"

// ConcurrencyLimiter 是按作用域隔离的并发舱壁，用于限制全局、用户与供应商并发。
// 实现方通常使用 Redis；Acquire 阻塞等待，TryAcquire 立即返回是否获得槽位。
type ConcurrencyLimiter interface {
	// Acquire 获取一个并发槽位并返回释放函数；上下文取消时返回错误。
	Acquire(ctx context.Context, key string) (release func(), err error)
	// TryAcquire 非阻塞获取槽位；未获得时返回 false。
	TryAcquire(ctx context.Context, key string) (release func(), acquired bool, err error)
}

// ConcurrencyLease 表示支持主动续租的并发槽位，供长任务在心跳中刷新租约。
type ConcurrencyLease interface {
	// Renew 刷新当前槽位的租约时长。
	Renew(ctx context.Context) error
	// Release 释放当前槽位，重复调用幂等。
	Release()
}

// RenewableConcurrencyLimiter 是支持显式续租的并发舱壁可选扩展接口。
type RenewableConcurrencyLimiter interface {
	// TryAcquireLease 非阻塞获取可续租槽位；未获得时返回 false。
	TryAcquireLease(ctx context.Context, key string) (ConcurrencyLease, bool, error)
}
