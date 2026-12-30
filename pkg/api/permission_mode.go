package api

import (
	"fmt"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// permissionMode 判定结果。
type permissionDecision int

const (
	permissionPass         permissionDecision = iota // 放行
	permissionNeedApproval                           // 需审批（走 ToolApprovalBridge，无桥则拒）
	permissionDenyMode                               // 模式直接拒
)

// modeDecisionFor 判定工具在指定权限模式下的处置。只读事实源是
// tool.MetadataOf(...).IsReadOnly（与并发调度同源）。
// 语义（对照官方 permission-modes）：
//   - askBeforeRunningTools（=官方 default）：只读直通，其余转审批
//   - acceptReadOnly：只读直通，其余拒
//   - acceptEdits：edit/write 直通，只读直通，其余转审批
//   - bypassPermissions / 空串：全直通
//   - plan（票 09）：只读直通，写类一律拒（进出经 EnterPlanMode/ExitPlanMode
//     工具，在 handlePlanModeTool 特判，不走本矩阵）
func modeDecisionFor(mode, toolName string, readOnly bool) permissionDecision {
	switch mode {
	case "", "bypassPermissions":
		return permissionPass
	case "plan":
		if readOnly {
			return permissionPass
		}
		return permissionDenyMode
	case "acceptEdits":
		canon := canonicalToolName(toolName)
		if canon == "write" || canon == "edit" || canon == "notebookedit" {
			return permissionPass
		}
		if readOnly {
			return permissionPass
		}
		return permissionNeedApproval
	case "acceptReadOnly":
		if readOnly {
			return permissionPass
		}
		return permissionDenyMode
	case "askBeforeRunningTools":
		if readOnly {
			return permissionPass
		}
		return permissionNeedApproval
	default:
		// validator 已拦未知值；此处防御性放行并视为未配置。
		return permissionPass
	}
}

// modeHoldError 构造 mode 分支的拒绝错误（bridge 缺席或拒绝时）。plan 模式
// 是只读研究态而非审批通道缺失，给专用文案说明拦截语义（票 09 / TC-0905）。
func modeHoldError(mode, toolName string) error {
	if mode == "plan" {
		return fmt.Errorf("tool %q is not available in plan mode: plan mode allows read-only tools only; exit plan mode (via ExitPlanMode approval) before running write operations", toolName)
	}
	return fmt.Errorf("tool %q requires approval under permission mode %q: no approval channel connected (tool approval bridge is not configured)", toolName, mode)
}

// metadataReadOnly 返回注册表内工具的只读元数据；工具不存在按非只读处理
// （未知工具在 mode 下从严，由 allow 白名单与注册表兜底报错）。
func metadataReadOnly(reg *tool.Registry, toolName string) bool {
	if reg == nil {
		return false
	}
	impl, err := reg.Get(toolName)
	if err != nil || impl == nil {
		return false
	}
	return tool.MetadataOf(impl).IsReadOnly
}
