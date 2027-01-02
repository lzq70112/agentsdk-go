package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMeasureUsageRemovedFakeLimits 票 14 / GB-309 → 残留收口票 08：虚假
// measureUsage 面已删除（恒零值 usage 让 sandbox.Enforce 限流恒通过，等于
// 无资源限流却呈现限流假象——删除即收口，虚设面无可锁运行时行为）。本测试
// 锁两点：① 虚设方法不再存在（compile-time 由方法缺失保证，运行时锁 grep
// 口径）；② TODO(GB-309) 保留在唯一位置且明示「无资源限流」现状，为未来
// 真实采样（cgroup/job object）回填留锚点。
func TestMeasureUsageRemovedFakeLimits(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("runtime_tool_executor.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "measureUsage") {
		t.Fatal("measureUsage 虚设面必须已删除（恒零值usage=无资源限流的假象面）")
	}
	if !strings.Contains(string(src), "TODO(GB-309)") {
		t.Fatal("TODO(GB-309) 必须保留在唯一位置明示无资源限流现状")
	}
}
