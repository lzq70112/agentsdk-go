package toolbuiltin

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 长线票子票 B 遗留：ChildEnvAllowlist 会话化。SetChildEnvAllowlist 是 bash
// 实例进程级全局设置，多会话共用一个 bash 工具实例的场景（im-robot 单
// runtime）下无法按会话收窄子进程环境。会话级入口
// SetChildEnvAllowlistForSession 按 ctx 会话 ID 覆盖：非 nil 覆盖优先于全
// 局名单，nil/未设置 = 用全局名单（零行为变化）。
func TestBashChildEnvAllowlistPerSession(t *testing.T) {
	skipIfNoBash(t)
	dir := cleanTempDir(t)
	b := NewBashToolWithRoot(dir)
	b.AllowShellMetachars(true)
	t.Setenv("AGENTSDK_TEST_SECRET", "topsecret")
	// 全局名单不放行任何测试变量；会话 s-allowed 放行公开变量。
	b.SetChildEnvAllowlist([]string{"AGENTSDK_TEST_GLOBAL_OK"})

	ctxDenied := tool.WithSessionID(context.Background(), "s-denied")
	ctxAllowed := tool.WithSessionID(context.Background(), "s-allowed")

	// 未覆盖会话：走全局名单，SECRET 被过滤。
	res, err := b.Execute(ctxDenied, map[string]any{"command": `printenv AGENTSDK_TEST_SECRET; echo "rc=$?"`})
	if err != nil || res == nil {
		t.Fatalf("denied session: res=%v err=%v", res, err)
	}
	if strings.Contains(res.Output, "topsecret") {
		t.Fatalf("denied session leaked secret: %q", res.Output)
	}

	// 会话覆盖放行 SECRET：该会话子进程可见，其余会话仍被过滤。
	b.SetChildEnvAllowlistForSession("s-allowed", []string{"AGENTSDK_TEST_SECRET"})
	res, err = b.Execute(ctxAllowed, map[string]any{"command": "printenv AGENTSDK_TEST_SECRET"})
	if err != nil || res == nil {
		t.Fatalf("allowed session: res=%v err=%v", res, err)
	}
	if !strings.Contains(res.Output, "topsecret") {
		t.Fatalf("allowed session should see secret, got %q", res.Output)
	}
	// 其他会话不受影响（覆盖是 per-session 的）。
	res, err = b.Execute(ctxDenied, map[string]any{"command": `printenv AGENTSDK_TEST_SECRET; echo "rc=$?"`})
	if err != nil || res == nil {
		t.Fatalf("denied session recheck: res=%v err=%v", res, err)
	}
	if strings.Contains(res.Output, "topsecret") {
		t.Fatalf("other session leaked secret after per-session override: %q", res.Output)
	}
}
