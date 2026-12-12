package biz

import "sync/atomic"

// inflightJobs 记录当前进程内在途的后台任务数。
var inflightJobs atomic.Int64

// draining 标记进程是否进入停机排水期：排水期间后台 Worker 不再领取新任务，仅等待在途任务收敛。
var draining atomic.Bool

// BeginDraining 标记所有后台 Worker 停止领取新任务。
func BeginDraining() {
	draining.Store(true)
}

// IsDraining 返回进程是否处于停机排水期。
func IsDraining() bool {
	return draining.Load()
}

// ResetDraining 重置排水标记（仅供测试使用）。
func ResetDraining() {
	draining.Store(false)
}

// beginJob 标记一个后台任务开始，返回结束回调以递减在途计数；outcome 仅用于调用方保留语义。
func beginJob() func(outcome string) {
	inflightJobs.Add(1)
	return func(string) {
		inflightJobs.Add(-1)
	}
}

// InflightJobs 返回当前在途后台任务数，用于优雅停机等待任务收敛。
func InflightJobs() int64 {
	return inflightJobs.Load()
}
