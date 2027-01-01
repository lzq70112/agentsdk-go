package api

import "testing"

// TestMeasureUsageNoFakeLimits 票 14 / GB-309：usage 面不再填进程 Alloc 的
// 虚假内存量——它不是工具子进程的真实用量，填进 sandbox.Enforce 会让
// MaxMemoryBytes 对进程堆误判限流（限流语义失真）。移除虚假面后 usage 恒
// 零值（Enforce 资源判定对零值恒通过，等价「无资源限流」）；真实可执行的
// bash 并发进程上限走 bash.go acquireCommandSlot，不经此面。
func TestMeasureUsageNoFakeLimits(t *testing.T) {
	var te runtimeToolExecutor
	usage := te.measureUsage()
	if usage.MemoryBytes != 0 || usage.CPUPercent != 0 || usage.DiskBytes != 0 {
		t.Fatalf("usage must be zero-valued (no fake limits), got %+v", usage)
	}
}
