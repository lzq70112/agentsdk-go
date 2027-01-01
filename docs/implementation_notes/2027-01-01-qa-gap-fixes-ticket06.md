# 实现笔记 · 票 06：判权链三洞（GB-206/207/210）

日期：2027-01-01 | 范围：SDK 仓 pkg/api | Status：**独立验收 PASS**（2027-01-01，报告 E:\project\exe\charger\qa-2026-12-31\qa-gap-fixes-acceptance\ticket-06.md）

## GB-206：coversRule 磁盘加载失败固化静态基线

- 位置：`pkg/api/settings_bridge.go` coversRule / loadDiskAllowStatus。
- 修法：`loadDiskAllow` 拆出 `loadDiskAllowStatus() (allow, failed)`；`coversRule` 在 `failed=true` 时返回 true（视为 reloader 接管，New 期不静态编译）。失败面由既有 `currentAllowRules` 产空编译面 → 回合期从严收权（`session_perm.go` 现编译链已接好，零改动）。`loadDiskAllow` 保留旧签名供 currentAllowRules 消费。
- 理由：stale 放行比漏放行更危险；失败时回 false 会把磁盘规则静态固化，删规则/文件损坏后收不了权（复现已修的洞）。
- agent.go:207-216 调用面零改动（coversRule 语义变化自动生效）；未碰票 04 的 AddMCPServer 段。

## GB-207：hook UpdatedInput 覆参后复检 deny/guard

- 位置：`pkg/api/runtime_tool_executor.go` execute 主链，`if params != nil { call.Arguments = params }` 之后、mode 判定之前。
- 修法：覆参后重跑 `matchDeny(t.deny, call.Name, call.Arguments, t.root)`（命中走既有 `deniedCallResult`，文案标注 re-checked after hook parameter override）+ `t.guardPaths.Evaluate`（命中复用 heldDecision 强制审批通道，allowHit 清零；heldDecision 已非 pass 时不降级）。
- 选型：不整链重跑 allow/沙箱/mode——票面要求即 deny+guard 两道安全闸；hook 的 ask/allow 决议不作废，覆盖后参数经审批桥人工确认。matchDeny 现签名 `(rules, toolName, params, workdir)`，票 01 的 strict 改动在 mcpParamMatches 层，未回退。

## GB-210：isAllowed 显式空 whitelist 全禁

- 位置：`pkg/api/runtime_tool_executor.go` isAllowed。
- 修法：`t.allow == nil` = 未配置（全放行，既有语义）；`t.allow != nil && len==0` = 显式空白名单（全禁）。subagent 交集分支同步改 `if t.allow == nil`。
- 信号链核实：`combineToolWhitelists`（request_helpers.go:111）交集为空返回非 nil 空 map，nil/空上游可区分，修复完全落在 executor 内。未动 `pkg/runtime/subagents/context.go` 的 `Context.Allows`（空即全放是其注释明示的向后兼容契约，属相邻语义，记遗留）。

## 测试（TDD 红→绿）

文件：`pkg/api/perm_chain_ticket06_test.go`（新增）
- `TestHookUpdatedInputRecheckedAgainstDeny`：hook 覆参把 file_path 改写 C:/Windows/win.ini → 修复前红（sandbox 拒但非 deny 拦，安全闸被旁路）、修复后绿（ErrToolUseDenied + deny 规则命中，工具未执行）。
- `TestHookUpdatedInputRecheckedAgainstGuard`：hook 覆参改写 .env 保护路径 → guard 强制审批，无审批桥即拒（修复前靠工具层 content 校验失败「碰巧」未执行，安全断言不成立；修复后由 guard 拒）。
- `TestExplicitEmptyWhitelistDeniesAll`：显式空 map 全禁 + nil 放行回归（修复前红：空 map 放行）。
- `TestCoversRuleOnDiskLoadFailureTakesOver`：磁盘正常→coversRule true；文件移走（加载失败）→仍 true 且 currentAllowRules 空面（修复前红：失败回 false 固化）。

## 验证

- 红证据（修复前 4 用例 3 红 1 假绿，见上）；绿证据：4 用例全 PASS。
- `go test ./pkg/api/ -count=1` → **ok**（289s 全量，无失败，含票 01/04/07/15/18 批 A WIP 共存）。
- `go test ./pkg/guard/ ./pkg/shellmatch/ ./pkg/runtime/subagents/ -count=1` → 全 ok。
- `go build ./...` 干净；`go vet ./...` 干净。
- 已知基线 flaky 未复现（TestInteractiveApprovalApproveUnblocksTurn 本轮全量未超时）。

## 衔接说明（后续票）

- runtime_tool_executor.go 复检点在 execute 主链 PreToolUse 覆参块（约 :568-590）：票 08/14/19 改 deny/guard/mode 判定时注意该块新增的 20 行复检逻辑，勿误删。
- settings_bridge.go：loadDiskAllow 拆为 loadDiskAllowStatus + 薄壳，票 19 的 GB-404（会话收权覆盖语义）如需改 coversRule 语义以本票注释为准。
- agent.go：本票零改动（coversRule 语义内聚 settings_bridge.go），票 04 段（:866-897）未触碰。

## 遗留与风险

- `subagents.Context.Allows` 空 whitelist 全放行语义未动（向后兼容契约），若与 GB-210 语义统一需另行立票。
- hook ask/allow 决议在覆参复检命中 guard 时仍保留（覆盖后参数转审批桥确认），极端场景下 hook allow + guard 命中 = 转审批而非直通，比修复前更严，非回归。
