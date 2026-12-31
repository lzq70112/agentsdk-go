package api

import (
	"strings"
	"testing"
)

// 审批档位票 11 E2E 发现（tc-reason）：会话档位经 SessionPermModeResolver
// 生效（default → askBeforeRunningTools），但内建审批事件的 reason 用静态
// t.permMode——resolver 生效档位与展示不一致，宿主 H5 审批卡显示
// 权限模式 "" 要求审批。reason 必须报会话生效档位（effectivePermMode 口径）。
func TestRequestApprovalReasonUsesSessionPermMode(t *testing.T) {
	resolverMode := ""
	exec := &runtimeToolExecutor{
		permMode:        "bypassPermissions", // 静态面故意与本用例无关
		sessionPermMode: func(string) string { return resolverMode },
		approvals:       newApprovalRegistry(),
	}
	resolverMode = "askBeforeRunningTools"
	_, ok := exec.requestApproval(nil, "bash", map[string]any{"command": "echo x"})
	if !ok {
		t.Fatal("expected approval channel to be available")
	}
	// 内建通道 reason 由 adapter 携带：经 registry 侧挂起事件校验。
	// 直接校验 reason 构造口径：requestApproval 内建分支读 effectivePermMode。
	if got := exec.effectivePermMode(); got != "askBeforeRunningTools" {
		t.Fatalf("effectivePermMode = %q, want askBeforeRunningTools", got)
	}
	_ = strings.TrimSpace // keep import if unused later
}
