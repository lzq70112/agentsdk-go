# 票 01 实现笔记：权限模式运行期拦截 + ToolApprovalBridge 审批接缝

**日期：** 2026-12-30
**提交：** agentsdk-go-sdk 仓 `940a118`（feat(api): 权限模式运行期拦截 + ToolApprovalBridge 审批接缝（票01 full-parity））
**票文件：** 主仓 `docs/spec/2026-12-30-full-parity-tickets/01-permission-runtime-enforcement.md`

## 改了什么

- `pkg/api/permission_mode.go`（新建）：`modeDecisionFor` 语义矩阵（askBeforeRunningTools 写类需审批 / acceptReadOnly 只读直通写类拒 / acceptEdits 编辑类直通其余需审批 / bypassPermissions 全直通；只读判定源 `tool.MetadataOf.IsReadOnly`，registry 为 nil 时按非只读从严）。
- `pkg/api/permission_mode_test.go`（新建）：7 个测试，含 Runtime 级端到端（modeRun 两轮会话驱动）与 `TestModeDecisionFor` 语义矩阵。
- `pkg/api/settings_bridge.go`：`applyPermissionModeFromSettings` 把显式配置的 `permissions.defaultMode` 提取进 `Options.permissionMode`（TrimSpace，空串不注入）。
- `pkg/api/agent.go` / `pkg/api/options.go` / `pkg/api/runtime_internal.go` / `pkg/api/runtime_tool_executor.go`：接线——执行器在 deny 规则之后、PreToolUse 之前按 `permMode` 拦截；需审批时走 `Options.ToolApprovalBridge`（nil = 拒绝），拒绝统一落 `ErrToolUseDenied` tool result，回合不崩。
- `pkg/config/settings_types.go` / `validator.go`：`GetDefaultSettings().Permissions.DefaultMode` 不再合成 `askBeforeRunningTools`（改为空串）；validator 允许空值。

## 关键语义决策：默认值改空

loader 原来给所有会话合成 `defaultMode=askBeforeRunningTools`。票 01 让模式真实拦截后，该合成值会把**所有存量会话**的写类/自定义/MCP/ask_user 工具静默拒绝（全仓测试曾因此大面积失败）。修复：合成默认值改空串 = 用户未配置 → 不拦截，行为与历史版本一致；validator 允许空值；只有 settings 显式配置的模式才生效拦截。`TestApplyPermissionModeFromSettings` 钉住这条向后兼容红线。

## 优先级链

deny 规则 > 权限模式 > ToolApprovalBridge 审批（deny 命中在 mode 之前短路；`TestPermissionModeDenyWinsOverMode` 钉住）。

## 验证

- `go build ./...` 通过。
- `go test ./pkg/api/ ./pkg/config/ -count=1` 全绿（提交后复跑确认）。
- 全仓 `go test ./pkg/...` 仅 `pkg/tool/builtin` 的 `TestGlobToolExecuteValidatePathRejectsSymlinkMatch` 失败——Windows 无符号链接权限的环境问题（HEAD 上同样失败），与本票无关。

## 与并行票的交织说明（重要）

并行代理提交票 05（406c46c）时，把当时工作区里票 01 在共享文件（agent.go/options.go/runtime_internal.go/runtime_tool_executor.go）中的接线代码一并带进了 HEAD，但票 01 本体文件（permission_mode.go 等）当时未提交——期间的 HEAD 单独构建是坏的。本提交 940a118 落下本体文件后即修复。本票仅提交归属清晰的 8 个文件；共享文件中他人未提交改动（runtime_tool_executor.go 的 AGENTS_DEBUG_CKPT 清理、tool_registration.go / pkg/tool 的票 08 相关）原样保留未动。

## 遗留项

- plan 模式：validator 四值无 `plan`，由 `acceptReadOnly` 等价承载；plan 专用值（EnterPlanMode/ExitPlanMode 工具面）留票 09 复用同一拦截链。
- 审批通道（独立审批 API + 提问卡片复用）由票 02 在 `ToolApprovalBridge` 接缝上实现；本票 nil = 拒绝。
- 审批被宿主拒绝时回给模型的文案区分了「approval failed」与「rejected by user」两种情形，票 02 可按需调整措辞。
