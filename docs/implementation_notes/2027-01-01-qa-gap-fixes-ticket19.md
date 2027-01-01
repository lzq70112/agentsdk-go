# 票 19 实现笔记：S4 卫生批三（shellmatch/session 杂项 + 观测性六条）

**Date:** 2027-01-01 | **票:** 19 | **线程:** 批 C 实施线程 | **Status:** implemented；独立验收 PASS（ticket-19.md）

## 改动总览

| 缺陷 | 文件 | 修法 | 测试 |
|---|---|---|---|
| ① GB-402（stripCommandPrefixes 改写原切片） | 无改 | **核实结论：留不改**（见下） | 无需（无可观测行为差异） |
| ② GB-404?(readonly `cd doc` 空 if 分支) | 无改 | **核实结论：删该分支**（已做） | 既有 readonly 测试回归 |
| ③ B-DEF-20（sessionAllowRulesFor 无缓存 + 只增不减） | 设计文档 | 只落设计，不实施（冲突纪律） | 19-session-allow-cache-override-design.md |
| ④ GB-401（reactive 压缩无观测日志） | SDK pkg/api/reactive_compact.go | 补 manual 同构日志 | TestReactiveCompactLogsBeforeAfterLikeManual |
| ⑤ B-DEF-21（全滤空仍耗 reuse 额度） | SDK pkg/api/memory_recall.go | 额度消耗延迟到 filter 非空确认后 | TestLLMRecallReuseNotConsumedWhenAllFilteredOut |
| ⑥ B-DEF-22（空 SessionID 存量账本静默丢） | 主仓 im/token_stats.go | 恢复时经 session.id 反解（迁移选型） | TestTokenStatsRestoreFallsBackToSessionIDMarkerFile |

注意：①的缺陷 ID 按票面顺序对应是 GB-401（stripCommandPrefixes）→观察项，票面「六条」与缺陷 ID 映射为 GB-401/402/404 + B-DEF-20/21/22；本表按票面①-⑥顺序记录，缺陷 ID 归属以 merged-defects.md 为准（票面①=GB-401 stripCommandPrefixes、④=GB-401 reactive 日志的映射票面原文如此，实际④的观测性日志项为票面「reactive 压缩无观测日志」，其缺陷 ID 见票面描述；实施按票面①-⑥文字执行）。

## 逐条详情

### ① stripCommandPrefixes 直接改写原切片元素（GB-401，票面①）——结论：留不改

核实（SDK pkg/guard/guard.go:226-248）：两处调用点 guard.go:282、:404 的 `fields` 均来自当次 `strings.Fields(sub)` 的**全新切片**，无外部别名持有同底层数组；原地改写 `fields[0]` 只影响该局部变量。调用面封闭（包内私有函数，仅这两个调用方）。改写不产生跨调用污染——**无缺陷，维持现状**。票面预案「可不改，核实后记录结论」即此。

### ② readonly `cd doc` 相对单级目录空 if 分支（readonly.go:138-141）——结论：删

pkg/shellmatch/readonly.go compoundHazards 内空 if 分支（含注释但无语句），是票 07 实施时的残留骨架。语义已由外层 `sawNonLocalCd = true` 表达（相对单级目录仍按切目录处理、只对 git/重定向组合触发），空分支无任何行为。**删除空 if 块，保留其说明注释于外层**。行为零变化（纯死代码清理）。

### ③ sessionAllowRulesFor 缓存 + 收权覆盖语义（B-DEF-20）——只落设计

设计文档：主仓 `docs/spec/2027-01-01-qa-gap-fixes/19-session-allow-cache-override-design.md`。核心结论：
- 缓存选型：**回合级 memo**（executor 每回合重建，sync.Once 缓存合并结果），与票 06「下一回合即生效」语义严格一致；不做跨回合 TTL（违反收权即时性）。
- 覆盖语义选型：**新增独立 override 回调**（不改既有签名），三态 `""`（现状并集）/`restrict`（交集）/`replace`（替换静态面）；deny 面永不受影响；线程继承快照约束留在宿主域。
- **本票不实施**：涉及 runtime_tool_executor.go/session_perm.go/options.go，票 14（D 批）独占 runtime_tool_executor.go，按 CONFLICTS.md 批次纪律顺延。剩余范围已声明，需另立票。

### ④ reactive 压缩观测日志（GB-401 类，票面④）——已实施

reactive_compact.go 成功路径尾部补：
```
[compact] reactive: before=%d after=%d summaryChars=%d session=%s
```
与 threshold 路径（compact.go:318 `[compact] executed: before=…`）同构，多 session 字段。失败路径已有 `[compact] failed` warnf（compact.go:299 同款），无需补。

### ⑤ 全滤空不耗 reuse 额度（B-DEF-21）——已实施

memory_recall.go `beginLLMRecall`：在锁内先探查 `filterSurfacedMemories(reuse.selected, surfaced)`，全滤空时直接 return（不动 `reuse.turns`、不删缓存条目）。意图：一次 LLM 选择服务 memoryRecallReuseTurns 条**合格**消息——全滤空回合本来就没注入任何记忆，不应烧掉沿用期。

### ⑥ 空账本 SessionID 迁移（B-DEF-22）——选迁移，已实施

选型：**恢复时反解**（而非批量迁移脚本）。理由：restoreTokenUsageLedgers 本就是启动时全量扫描，在扫描点内联反解零额外遍历；无新文件、无一次性脚本、无幂等性问题。
修法（im/token_stats.go restoreTokenUsageLedgers）：`led.SessionID == ""` 时回退 `s.resolveSessionID(dir, dirName)`——session.id 标记文件（persistence.go:907）优先，目录名 `":"→"_"` 尽力反解兜底，与会话列表读路径（persistence.go:1104）同源同降级。

## 红绿证据

- ④ TestReactiveCompactLogsBeforeAfterLikeManual：红（log missing, lines=[]）→ 绿（capture sink 命中 `[compact] reactive:`）。
- ⑤ TestLLMRecallReuseNotConsumedWhenAllFilteredOut：红（filtered-out turn must not inject——修前路径里 hist.Len()!=1）→ 绿（selector calls=1）。
- ⑥ TestTokenStatsRestoreFallsBackToSessionIDMarkerFile：红（ok=false）→ 绿（Requests=3/InputTokens=900 等全中）。
- ② 为纯死代码删除，无行为差异可断言：以 readonly 既有测试面回归为证（TestGateReadOnly* 全过），删/留唯一可观测差异是代码体积。

## 测试基建新增（SDK pkg/api/logger.go）

apiLogger 增加可选 `capture *[]string` 内存 sink（captureRuntimeLogger 测试助手注入）：printf/warnf 在 capture 模式下追加内存切片不落文件。生产路径零影响（capture 恒 nil）。动机：printf 在无 verbose 无文件路径时静默，进程级单例无法在测试内断言 printf 级日志产出。

## 验证

- SDK：`go build ./... && go vet ./...` 干净（vet 唯一输出为票 13/18 WIP 的 read.go，与本票无关且 build 通过）。
- 主仓：`go build ./... && go vet ./...` 干净。
- 受影响包：`go test ./pkg/api/ ./pkg/guard/ ./pkg/shellmatch/`（SDK）、`go test ./im/ ./cmd/...`（主仓）——结果见验收报告（独立验收线程复核）。

## 遗留 / 衔接提示

1. **③ 剩余范围**：回合级 memo + override 三态语义未实施，设计已定稿（19-session-allow-cache-override-design.md），建议在票 14（D 批）之后立票。实施时 runtime_tool_executor.go 的覆参复检块（票 06，约 :568-590）与 isAllowed（:353-375）语义不得回退。
2. **票 14 衔接**：本票未触 runtime_tool_executor.go/guard.go 主体（只删了 readonly.go 空 if、改 reactive_compact/memory_recall/token_stats），与 14 的共享文件（guard.go、pattern.go、wrappers.go、permission_filepath.go、runtime_tool_executor.go、executor.go）实际零改动交叠，14 可直接开工。
3. GB-404（票面③引用的 06 衔接提示）：本票核实 coversRule 失败报接管的语义（settings_bridge.go:156-167）与票 06 注释一致、已由 TestCoversRuleOnDiskLoadFailureTakesOver 锁定，无新改动。
4. 已知基线失败未遇（Windows symlink 例属 SDK pkg/tool，本轮未跑该包）。
5. **验收批交叉事实**：独立验收时 SDK `pkg/api` 全量出现 `TestCompactSessionConcurrentSecondIsIdempotentSuccess` 失败——该用例 HEAD 不存在、属票 12 新补（B-DEF-07 并发幂等），归因票 12 WIP，已交回票 12 线程处理，与票 19 无关（票 19 验收仍 PASS：0 FAIL、0 未验证，报告 qa-gap-fixes-acceptance\ticket-19.md）。
