# 实现笔记：剩余缺口票 01「skills allowed-tools 执行语义」

日期：2026-12-30 ｜ 票：docs/spec/2026-12-30-remaining-gaps-tickets/01-skill-allowed-tools-enforcement.md

## 设计决策

- **skill 收窄窗口挂在 runtimeToolExecutor 上**（`pkg/api/runtime_tool_executor.go` 新增 `skillAllowedTools` 字段）。executor 每个 Run 新建一个实例，窗口天然以「回合」为生命周期：skill 工具调用成功且结果 metadata 带 `allowed-tools` 时置位，回合结束 executor 丢弃，工具面自动恢复——无需显式清除逻辑。
- **skill 工具自身永不被窗口拒**：窗口在置位前评估（skill 不在清单时的调用先于置位发生），置位时强制加入 `skill` 键，防止清单遗漏 skill 本身后无法再调用任何工具。
- **拦截点在 deny 规则之后、权限模式之前**，走既有 `deniedCallResult` 通道（拒绝原因落 tool result 回给模型，回合不崩），复用 `ErrToolUseDenied`，不新造第二套拦截器。
- **subagent 收窄复用 Request.ToolWhitelist 白名单链**：`AgentType.AllowedTools` 非空时经 `Options.subagentToolWhitelist`（内部字段）传入 `dispatch` 的 `Request.ToolWhitelist`，由既有 `combineToolWhitelists`/`availableToolsForSession`/`isAllowed` 三点（下发、调用拦截）统一生效。空清单不设置 = 全量继承（回归红线）。

## 偏离之处

- 无有意偏离票面。官方语义「allowed-tools 限制 skill 执行期间可用的工具」落地为「skill 调用成功的同一回合内」——Run 粒度而非消息粒度，与"skill 结束后恢复"验收一致。

## 权衡取舍

- 曾考虑在 SkillTool.Execute 内直接改注册表/下发面：会跨 goroutine 改 runtime 状态且影响 KV cache 契约（tools 数组逐字节稳定），改为执行期拦截（工具仍下发但调用被拒），对 prompt cache 零影响。
- 修订了三条旧测试（`TestSubagentTool_TypeAllowedToolsNoLongerNarrowsTools`、`TestSubagentTool_ChildKeepsMCPAndFullBuiltinTools`、`TestSubagentTool_ResumeKeepsTypeConfig`）：它们断言的正是本票要消除的"不再收窄"缺陷语义（全量对齐票 12 的遗留决策），按新语义改写断言并保留各自的其余意图（MCP 工具与 builtin 同受清单约束、resume 沿用缓存类型的清单）。

## 待定问题

- 无。`allowed-tools` 的别名/通配符（如 `Bash(*)`）官方支持语法本票未扩展，SDK ToolList 仅存名字面量，不在票面范围。
