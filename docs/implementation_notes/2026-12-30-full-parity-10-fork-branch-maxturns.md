# 票 10：会话 fork/branch + Agent 工具 maxTurns 参数

日期：2026-12-30
状态：完成
SDK 仓：E:\project\运维\go\devops项目\平台\claude-go\agentsdk-go-sdk

## 改了什么

### ① fork/branch（主会话任意历史点分支）

新增 `pkg/api/session_fork.go`：

- `Runtime.ForkSession(sourceSessionID string) (string, error)`——从源会话完整历史复制出独立新会话，新 ID 格式 `{源会话ID}-fork-{uuid}`（与 subagent 子会话 `-sub-` 中缀同风格，宿主可按前缀识别派生来源）。
- `Runtime.ForkSessionAt(sourceSessionID string, keepMessages int)`——只保留源历史开头 keepMessages 条消息作为分叉点；keepMessages<=0 表示全部。

历史副本走 `historyStore.Fork`（`pkg/api/runtime_helpers.go`）：

- 克隆保留消息 UID，修剪账本（`prunes.fork`）按 UID 连带复制——被裁剪过的工具结果不会在新会话里复活，上下文口径与源会话一致。
- 源会话经 `Get` 惰性加载：已被 LRU 逐出/仅存在于宿主持久化的会话也能 fork。
- fork 的新会话 ID 对宿主 HistoryLoader 是全新标识，fork 后历史在缓存内自洽；宿主须按既有保存链路把 fork 会话落盘，会话列表与重启恢复才可见（文档约束，见"宿主职责"）。

**存在性判定修复**（本票调试中发现的关键缺陷）：`historyStore.Get` 对未知会话会惰性创建空历史并缓存，直接用它判断"源会话存在"会把 fork 不存在的会话变成成功返回空副本。修法：fork 前先查缓存中是否已有源会话；未缓存且 loader 为 nil → 直接 ok=false；未缓存且 loader 拿到空内容 → 清掉 Get 刚创建的空历史并返回 ok=false。

### ② subagent 工具 max_turns 参数

`pkg/api/subagent_tool.go`：

- Schema 新增 `max_turns`（integer）：子 agent 的最大轮次预算（1-200）。
- `parseSubagentMaxTurns`：未传返回 0（沿用主 agent 迭代上限）；负数报错拒绝且不派发；超过 200 封顶到 200（对齐 claude-code-go 的封顶语义，防无界预算伪装成有限值）；接受 int 与整数 float64（JSON 反序列化口径）。
- `maxTurns > 0` 时覆盖 `subOpts.MaxIterations`；到限语义完全复用 dispatch 既有 `ErrMaxIterations` 路径：partial 标记 + 子会话历史缓存，凭 sub_session_id 可续跑（对齐 Claude Code maxTurns→partial，宽容语义——不硬报错中断，而是标记未完成可续）。

## 测试

新增（TDD 红绿）：

- `TestForkSession_CopiesHistoryNewID_OriginalUntouched`——fork 历史=源副本（含 UID），新 ID，源会话字节不动，fork 上继续 Run 请求= fork 历史+新 prompt。
- `TestForkSessionAt_PrefixBranchPoint`——keepMessages=N 前缀分支。
- `TestForkSession_MissingSourceFails`——源不存在明确报错（守住惰性加载坑）。
- `TestForkSession_CopiesPruneState`——修剪账本随历史复制。
- `TestForkSession_RunAfterForkKeepsHistory`——fork 会话不回 loader 拿空历史。
- `TestSubagentTool_MaxTurnsPartialAndResumable`——到限 partial 输出（含 sub_session_id 续跑指引）、模型调用数恰好=maxTurns、凭 ID 续跑带完整工作记忆再次到限再次 partial（宽容语义闭环）。
- `TestSubagentTool_MaxTurnsNegativeRejected`——负数在参数校验层被拒，不派发。

测试设计要点：`subtaskLoopModel` 对子任务请求永远返回工具调用，逼出真实的到限路径。**续跑派发必须让主 agent 带有限 MaxIterations（本测试=2）**——MaxIterations=0 是不限次，mock 死循环会把测试进程喂爆内存（实施过程中实测踩坑：fatal out of memory）。

## 验证

- `go build ./...` 通过。
- `go test ./pkg/api/ -run 'TestForkSession|TestSubagentTool_MaxTurns'` 全过。
- 全量回归见最终汇报。

## 宿主职责（票面验收 3：Admin 会话列表可见）

fork 出的会话 ID 是宿主存储里的全新标识：宿主须按既有保存链路落盘 fork 会话（与普通会话同一持久化路径），会话列表与重启恢复才可见。SDK 侧已在 session_fork.go 头注释写明该契约；Admin 前端无 SDK 侧改动（fork 会话 ID 天然走既有会话列表接口，无新增字段）。H5/APK 双端评估：本票是 SDK 能力，无用户端消息流/交互改动，双端无需对齐（理由：fork 是后端会话派生，前端只按会话 ID 展示，无新事件类型）。

## 遗留问题

无阻塞项。注意事项：
1. fork 的 LRU 逐出窗口：fork 会话历史在缓存内自洽，但若宿主不落盘 fork 会话且其被 LRU 逐出，重启后 fork 会话不可恢复——依赖宿主落盘职责（已在注释与笔记中写明）。
2. max_turns 到限后子会话历史已入缓存，同会话可反复续跑；每轮续跑重新消耗继承的迭代预算，无跨轮预算合并（与 Claude Code 语义一致）。
