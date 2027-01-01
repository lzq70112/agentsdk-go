# 实现笔记 · QA 差异修复批次（qa-gap-fixes-2027-01-01）

特征：qa-gap-fixes（22 票，批 A 并行，本线程只负责票 04）

## 票 04：disabled server re-register 幂等短路（S2-01）

### 设计决策
1. **修复位置选在 Runtime.AddMCPServer（pkg/api/agent.go），不在 registry.RegisterMCPServerWithOptions**。
   理由：幂等短路判定存在于 AddMCPServer（票14 语义：同 serverID 已注册即 return nil）；重建路径最省的做法是在命中幂等分支时先检查 `registry.IsMCPServerDisabled(serverID)`，disabled 则先 `RemoveMCPServer`（清除旧会话/工具/disabled 标记）再走正常注册。registry 层的 `RegisterMCPServerWithOptions` 不做同名替换（其 `registerMCPSession` 遇同名工具直接报错），保持 registry 语义不变，改动面最小。
2. **清除标记走既有 RemoveMCPServer 路径**：移除旧 mcpSessionInfo 即连 disabled 标记（挂在 info.reconnect 上）一并消失，随后正常注册建全新 info——无需在 mcpReconnectState 上新增 ClearDisabled 出口，避免双口径。
3. **非 disabled 幂等语义不变**：命中且非 disabled 仍 return nil（回归测试锁定，票14 TestAddMCPServerIdempotent 继续 pass）。
4. **注册失败时的降级**：重建路径若 RemoveMCPServer 失败（正常不可能，serverID 刚从 List 命中）或后续 RegisterMCPServerWithOptions 失败，错误原样返回；旧 server 已被移除属预期（disabled 本就是终态、无可用会话），不回滚——回滚会重新引入死循环面。

### 偏离之处
- 无。票面「清除旧 server 状态后正常注册」按上述最小实现落实。

### 权衡取舍
- 备选：在 remoteTool.Execute 的 disabled 文案层改成提示「先 RemoveMCPServer 再 Add」——否决：用户照做成本高且票面要求错误文案指引真正可达（Add 即恢复）。
- 备选：registry 提供 ReplaceMCPServer 原子替换——否决：过度设计，Remove+Register 已满足且复用被测路径。

### 待定问题
- 无。

### 实施证据（2027-01-01）
- 改动：pkg/api/agent.go（AddMCPServer 幂等分支 +20/-1）、pkg/tool/mcp_reconnect.go（+18：mcpSessionInfo.ReconnectState / mcpReconnectState.MarkDisabledForTest）、pkg/api/mcp_disabled_reregister_test.go（新增 2 测试）。
- 红绿：TestAddMCPServerReregistersDisabledServer 修复前 FAIL（disabled flag must be cleared）、修复后 PASS；TestAddMCPServerIdempotentUnchangedForHealthyServer 回归 PASS。
- `go test ./pkg/api/ ./pkg/tool/ -run 'MCPServer|Register' -count=1` → 双 ok；两包全量 -count=1 → 双 ok；`go build ./... && go vet ./...` 干净。
- 对抗性审查子 agent 结论：验收 3 条全成立、无越界改动、锁序无死锁、重建失败可自愈；2 个低风险观察项（幂等判定与 Remove 非原子的既有竞态窗口、rebuild 中 evict 先于注册失败时丢 deferred 激活态）均不阻塞、与既有语义一致，记录备查。

### 对票 06（agent.go）/ 票 11/13/17（registry.go）的衔接说明
- agent.go 本次改动位置：AddMCPServer 幂等命中循环（约 :866-897，原 :868-872 的 4 行 return nil 扩为 disabled 判定 + rebuildDisabled 分支），其余未动。
- 本票未改 pkg/tool/registry.go 主体逻辑（仅 mcp_reconnect.go 加两个测试/诊断导出面），registry.go:1388 disabled 文案未动——文案指引「re-register the server to recover」现在真正可达。

## 票 07（GB-208/209/203 guard 保护面）— 批 A 实施线程

### 设计决策
- **GB-208 git config**：从 `gitReadOnlySubcommands` 移除 "config"，新增 `isGitConfigQuery(args)`（readonly.go）白名单查询 flag（--get/--get-all/--get-regexp/--list/--show-origin 等展示类）+ 位置参数 ≤1（仅 key，出现第二个即 value=写形态）；其他 flag（--unset/--file/--edit 等）一律 Dangerous。选型理由：票面允许「移出或仅查询形态直通」，取后者，保留 `git config --get user.name` 类日常查询的直通体验（readonly_test.go:39 既有用例不回归）。
- **GB-209 写命令族**：guard.go 新增 `writerCommands`（tee/cp/mv/ln/sed/chmod）与 `segmentWriterTarget`：逐段（SplitSegments）剥 env/子壳后取词，flag 跳过（`--target=x` 的 = 后值仍判），位置参数全量过 isProtectedPath；变量/命令替换目标（$VAR/`...`/$(...)）按命中处理（宁严勿松，与 critical rm 变量目标同口径）。sed 不区分是否带 -i：sed 落保护路径即拦（sed 本就常带 -i，且对保护文件无合法读改场景），避免 -i 形态枚举遗漏（-i.bak、--in-place=、紧贴短 flag）。cp/mv 来源参数也判：mv 语义是移动，cp 从严口径下来源不影响正确性但零成本，不细分。
- **GB-203 多目标重定向**：`redirectTarget` → `redirectTargets`（复数），收集段内全部引号外 `>`/`>>` 目标逐一过 isProtectedPath，fd/黑洞（>&1、>/dev/null）跳过；遇到目标后 `i = k-1` 继续扫描，不再 return。

### 验证
- TDD 红：新增 `TestClassifyReadOnlyGitConfig`（8 例）与 `TestProtectedWriterCommandsAndMultiRedirect`（12 hit + 7 miss）修复前全部红（见执行记录），修复后绿。
- `go test ./pkg/guard/ ./pkg/shellmatch/ -count=1` 全过；`go build ./...` 过；`go vet ./...` 对本票包过（pkg/tool/builtin 有票 18 并行 WIP 编译错 `notebook_edit.go:197 warnDuplicates undefined`，连带 pkg/api 全量测试 build failed——非本票范围，已披露）。

### 对票 08（guard.go）/ 票 19（readonly.go）的衔接说明
- guard.go 本次改动位置：Evaluate bash 分支（约 :108-121，redirectTargets 循环 + segmentWriterTarget 循环）、文件尾部新增 redirectTargets / writerCommands / segmentWriterTarget（约 :783-895），原 redirectTarget 单数函数已删除（唯一调用方已改）。
- readonly.go 本次改动位置：gitReadOnlySubcommands 移除 "config"（:44）、classifySegment git 分支新增 config 查询特判（约 :207-215）、文件新增 isGitConfigQuery（dangerousFlag 前）。
