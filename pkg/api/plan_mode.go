package api

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 09：plan 模式。settings permissions.defaultMode=plan 让会话进入只读
// 研究态（复用票 01 的 mode 拦截链），EnterPlanMode/ExitPlanMode 工具提供
// 运行期进出：EnterPlanMode 从任意模式激活 plan 只读态；ExitPlanMode 产出
// 计划并走审批桥（票 02 通道），批准后恢复进入前的模式。

// planModeState 是单个会话的 plan 态：active 表示当前处于只读研究态；
// restoreMode 记录进入 plan 前的生效模式，批准退出后恢复（plan 配置的
// runtime 恢复为空串 = 未配置不拦截，即切回执行模式）。
type planModeState struct {
	active      bool
	restoreMode string
}

// planModeStates 是 Runtime 级的会话 plan 态登记表：同一 Runtime 的多个
// 会话各自独立，互不可见。
type planModeStates struct {
	mu       sync.Mutex
	sessions map[string]*planModeState
}

func newPlanModeStates() *planModeStates {
	return &planModeStates{sessions: map[string]*planModeState{}}
}

func (p *planModeStates) get(sessionID string) (planModeState, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.sessions[sessionID]
	if !ok {
		return planModeState{}, false
	}
	return *st, true
}

// enter 激活会话 plan 态。已激活时保持原 restoreMode 不变（幂等），返回
// false；首次激活记录 restoreMode 并返回 true。
func (p *planModeStates) enter(sessionID, restoreMode string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.sessions[sessionID]
	if ok && st.active {
		return false
	}
	p.sessions[sessionID] = &planModeState{active: true, restoreMode: restoreMode}
	return true
}

// exit 结束会话 plan 态（保留登记，restoreMode 决定恢复到哪个模式：配置
// plan 起步的会话存空串 = 不拦截，EnterPlanMode 进入的存原配置模式）；
// 会话无 plan 态时返回 false。
func (p *planModeStates) exit(sessionID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.sessions[sessionID]
	if !ok || !st.active {
		return false
	}
	st.active = false
	return true
}

// EnterPlanModeToolName / ExitPlanModeToolName 是 plan 模式的出入口工具名。
const (
	EnterPlanModeToolName = "EnterPlanMode"
	ExitPlanModeToolName  = "ExitPlanMode"
)

// enterPlanModeTool / exitPlanModeTool 只负责注册（进模型下发列表与白名单）；
// 真实语义由 runtimeToolExecutor 在权限拦截链处理（需要 plan 态与审批桥，
// 工具自身无从访问）。直连 Executor 误调时返回明确引导。
type enterPlanModeTool struct{}

func newEnterPlanModeTool() tool.Tool { return enterPlanModeTool{} }

func (enterPlanModeTool) Name() string { return EnterPlanModeToolName }

func (enterPlanModeTool) Description() string {
	return "进入计划模式：切换为只读研究态，仅只读工具（read/glob/grep/webfetch 等）可用；" +
		"完成研究后调用 ExitPlanMode 提交计划，经用户批准后恢复执行模式。"
}

func (enterPlanModeTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object", Properties: map[string]interface{}{}}
}

func (enterPlanModeTool) Execute(_ context.Context, _ map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: false, Output: "EnterPlanMode 只能在 Runtime 会话内由权限链处理，直连 Executor 调用不受支持"}, nil
}

type exitPlanModeTool struct{}

func newExitPlanModeTool() tool.Tool { return exitPlanModeTool{} }

func (exitPlanModeTool) Name() string { return ExitPlanModeToolName }

func (exitPlanModeTool) Description() string {
	return "退出计划模式：提交计划文本等待用户审批；批准后恢复进入 plan 前的执行模式，拒绝则保持 plan 只读态继续研究。"
}

func (exitPlanModeTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"plan": map[string]interface{}{"type": "string", "description": "提交给用户审批的完整计划"},
		},
		Required: []string{"plan"},
	}
}

func (exitPlanModeTool) Execute(_ context.Context, _ map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: false, Output: "ExitPlanMode 只能在 Runtime 会话内由权限链处理，直连 Executor 调用不受支持"}, nil
}

// effectivePermMode 返回当前会话的生效权限模式：plan 态覆盖为 plan；
// 退出 plan 后不回放进入时快照（票 06 #22：plan 期间宿主经 SessionPermMode
// 改档收权，回放旧快照会绕过新档），回落现解析 sessionPermModeFor()。
// settings plan 起步的会话（restoreMode=""）例外：其"执行模式"是非 plan
// ——批准退出后须能执行计划（票 09 验收语义）；现解析值仍为静态 plan
//（无会话回调覆盖改档）时回落为未配置 ""，否则会被重新拉回 plan 只读态。
func (t *runtimeToolExecutor) effectivePermMode() string {
	if t.planModes != nil {
		if st, ok := t.planModes.get(t.sessionID); ok {
			if st.active {
				return "plan"
			}
			if st.restoreMode == "" {
				if resolved := t.sessionPermModeFor(); resolved != "plan" {
					return resolved
				}
				return ""
			}
		}
	}
	return t.sessionPermModeFor()
}

// handlePlanModeTool 在 deny 之后、mode 拦截之前处理 EnterPlanMode/ExitPlanMode：
//   - EnterPlanMode：激活 plan 只读态（幂等）；
//   - ExitPlanMode：无 plan 态时拒绝并引导先 EnterPlanMode；有 plan 态时
//     产出计划走审批桥（无桥按票 01 语义拒绝），批准后恢复原模式。
//
// 返回 handled=true 时 res/err 即本调用的最终结果。
func (t *runtimeToolExecutor) handlePlanModeTool(
	ctx context.Context,
	call model.ToolCall,
	denied func(error) (*tool.CallResult, error),
	appendResult func(string),
) (bool, *tool.CallResult, error) {
	if t.planModes == nil {
		return false, nil, nil
	}
	switch canonicalToolName(call.Name) {
	case "enterplanmode":
		restore := t.effectivePermMode()
		t.planModes.enter(t.sessionID, restore)
		appendResult("已进入 plan 模式：仅只读工具可用。完成研究后调用 ExitPlanMode 提交计划等待批准。")
		now := time.Now()
		return true, &tool.CallResult{
			Call:        tool.Call{Name: call.Name, Params: call.Arguments, SessionID: t.sessionID},
			Result:      &tool.ToolResult{Success: true, Output: "已进入 plan 模式：仅只读工具可用，完成研究后调用 ExitPlanMode 提交计划。"},
			StartedAt:   now,
			CompletedAt: now,
		}, nil
	case "exitplanmode":
		st, ok := t.planModes.get(t.sessionID)
		if !ok || !st.active {
			res, err := denied(fmt.Errorf("%w: %q requires an active plan session: call EnterPlanMode first", ErrToolUseDenied, ExitPlanModeToolName))
			return true, res, err
		}
		request, hasChannel := t.requestApproval(ctx, ExitPlanModeToolName, call.Arguments)
		if !hasChannel {
			res, err := denied(fmt.Errorf("%w: %v", ErrToolUseDenied, modeHoldError(t.permMode, ExitPlanModeToolName)))
			return true, res, err
		}
		// 票 G：plan 审批等待期间回合 deadline 暂停计时（与工具审批同款），
		// 决议后恢复；父取消（手动停止）穿透暂停仍生效。
		tool.PauseTurnDeadline(ctx)
		approved, err := func() (bool, error) {
			defer tool.ResumeTurnDeadline(ctx)
			return request()
		}()
		switch {
		case err != nil:
			res, err := denied(fmt.Errorf("%w: plan approval failed: %v", ErrToolUseDenied, err))
			return true, res, err
		case approved:
			t.planModes.exit(t.sessionID)
			planText, _ := call.Arguments["plan"].(string)
			output := "计划已批准，已退出 plan 模式，恢复执行模式。"
			if planText != "" {
				output = "计划已批准：\n" + planText + "\n\n已退出 plan 模式，恢复执行模式。"
			}
			appendResult(output)
			now := time.Now()
			return true, &tool.CallResult{
				Call:        tool.Call{Name: call.Name, Params: call.Arguments, SessionID: t.sessionID},
				Result:      &tool.ToolResult{Success: true, Output: output},
				StartedAt:   now,
				CompletedAt: now,
			}, nil
		default:
			res, err := denied(fmt.Errorf("%w: plan rejected by user; staying in plan mode (read-only tools only)", ErrToolUseDenied))
			return true, res, err
		}
	}
	return false, nil, nil
}
