# 压缩与修剪语义（Compaction & Pruning）

> 面向 SDK 集成者与维护者的随码文档（用户故事 9）：三条压缩路径的语义、修剪
> 状态模型、宿主侧 sidecar 持久化契约。本文描述的是 2026-12「Transcript/Context
> 分离」重构后的稳态行为；代码是唯一事实源，本文与代码冲突时以代码为准。

## 1. 核心模型：Transcript/Context 分离

一个会话历史扮演三个角色，本体系把它们的写入路径彻底分开：

| 角色 | 承载物 | 写入纪律 |
|------|--------|----------|
| transcript（落盘持久层） | 宿主 history.json（SDK History 的序列化投影） | **append-only，本体永不被改写**；修剪/压缩只反映在账本与归档上 |
| context（给模型看什么） | `pkg/api` 组装层每次模型调用前动态产出 | 按「消息 UID × 修剪状态」纯函数过滤，跨请求稳定复用 |
| UI（给用户看什么） | 宿主读路径 | 从 transcript 渲染，保留段永远完整（图片通知不断链） |

关键推论：

- **消息稳定 UID**：`message.Message.UID` 由 `History.Append` 分配（追加时已有
  值则保留），是修剪账本的键。经 `Replace` 装载的存量消息无 UID，一律**豁免
  修剪**（保守兼容：旧会话行为等价于全量保留）。
- **修剪 = 记账，不是改写**：SDK 侧任何「裁内容省 token」的动作都不碰消息本体，
  只向 `PruneState` 账本记一条 `UID → 动作`。
- **组装层**（`context_assembler.go`）是唯一的模型上下文出口：阈值压缩、反应式
  压缩、微压缩（空闲修剪）三条路径的产物都经同一组装点生效——历史本体是唯一
  事实源，组装层只定义「给模型看什么」（修一处生效三处）。

组装公式（`contextAssembler.assemble`）：

```text
模型可见上下文 = [压缩摘要消息（水位线锚，原样通过）]
              + [水位线后消息按修剪状态过滤]
              + [自上次组装后的增量]
```

## 2. 三条压缩路径

### 2.1 阈值压缩（全量，compact.go）

- **触发**：每次模型调用前的预检。`ratio = (hist.TokenCount + 系统提示与工具
  定义 overhead) / effectiveLimit ≥ Threshold`（默认 0.8）且消息数 >
  PreserveCount（默认 5）。`effectiveLimit = limit − OutputReservationTokens
  (默认 20000) − SafetyBufferTokens (默认 13000)`，下限 limit/2。token 估算为
  本地 NaiveCounter 口径（无 API usage 回填）。
- **动作**：裁头 + 摘要 + 归档。保留最近 PreserveCount 条原文，其前的区间经
  `stripToolIO` 后送模型生成摘要，`hist.Replace([摘要消息] + 保留段)`，再经
  `notifyArchive` 把被替换区间递给宿主归档。
- **对前缀缓存的影响**：整段前缀重置。这是低频事件，与 Claude 全量压缩同性质，
  不可避免、可接受；其余两条路径都为避开这种重置而设计。
- **摘要消息形态**：assistant 角色，Content 以 `compactSummaryWrapper` 前缀
  开始。它出现在历史头部即全量压缩水位线，组装层原样放行（UID 为空天然免修剪）。
- **修剪决策穿透压缩存活**：Replace 重建历史时保留段消息的 UID 原样保留，
  账本记录继续生效——被剥的图不会因为压缩而回弹。

### 2.2 反应式压缩（reactive_compact.go）

- **触发**：模型调用返回 `prompt_too_long` / HTTP 413 时兜底，纯被动。
- **动作**：与阈值压缩同语义但更激进——保留段取 `PreserveCount / 2`（最少 1
  条），切点不切断工具事务 span（`toolTransactionSpans`）；裁头区间同样经
  `stripToolIO` 后送模型生成摘要，`Replace([摘要消息] + 保留段)` 后经
  `notifyArchive` 归档（trigger 标记为反应式），然后重试请求。爆窗时上下文已经
  超限，摘要调用是断崖回收的一部分。
- **重试请求经组装层产出**：摘要消息在头部，被剥图块等修剪决策照常生效。

### 2.3 微压缩 → 空闲修剪（micro_compact.go，记账式）

微压缩不再改写历史本体，也不再按消息条数触发（`MicroPreserveCount` 已退役，
字段仅为宿主配置 JSON 兼容保留）。现行语义对齐 comate ADR-0031 空闲修剪：

- **触发时机**：会话空闲 ≥ `IdlePruneGap`（默认 3 小时，零值取默认，负值显式
  禁用）之后的下一轮开始前、先于压缩预检，一次性显式边界事件。空闲起算点 =
  最近一次回合结束时刻。**热缓存期间绝不修剪**——热会话的上下文增长由阈值压
  缩（token 水位）与反应式压缩（prompt_too_long）兜底。
- **候选区间**：从历史头部到当前回合起点（最后一条真实 user 消息）之前。回合
  内的工作材料（工具图、tool 结果全文、思考内容）在回合结束前原样保留
  （preserve_turn 语义）。扫描不到真实 user 消息（无锚状态）时放弃整轮修剪。
- **豁免**：合成消息（`api.synthetic` 环境事实类注入）与无 UID 消息不参与。
- **收益门槛**（token 沿 NaiveCounter 口径）：单条消息修剪收益 ≥ 200 token 才
  入账；一次事件总收益 ≥ 5000 token 才提交，不足则整体放弃（一条不记，
  all-or-nothing）——避免为碎收益打掉一次前缀缓存尾部。
- **保留窗口**：从历史尾部数的最近 5 条工具结果永不截断。
- **动作集合**（单条消息按尚未记录的动作计算）：`ReasoningContent` 非空则清
  （**无 ReasoningContent 可清时不产生该动作**——幂等语义）；含图片/文档块则
  剥离；tool 结果非占位符则截断。bash 输出溢写占位符（携带落盘路径）不再二次
  截断。
- **失败语义**：记账写入失败仅记日志不中断回合；缺失的决策由下一次空闲事件补记。

## 3. 修剪状态模型（prune_state.go）

`PruneState` 是内存账本：`UID → 动作集合`，会话粒度挂载
（`sessionPruneStates`，随 ClearSession/会话淘汰释放）。三类动作：

| 动作 | 语义 | 组装层呈现 |
|------|------|-----------|
| `image_blocks_stripped` | 图片/文档块已从上下文移除 | 块剥离 + 「已看过」注记（见 §4） |
| `tool_result_truncated` | 超长 tool 结果已截断（全文在 transcript） | 结果替换为 `[output truncated, N chars]` |
| `reasoning_cleared` | 思考内容已清 | `ReasoningContent` 清空 |

模型不变量：

- **幂等**：重复 `Record` 同一动作只保留一条目。
- **单调**：无移除路径，决策一旦做出永存（不回弹的状态层保证）。
- **UID 豁免**：空 UID `Record` 拒绝（`ErrPruneUIDRequired`）、`Has` 恒 false。
- **动作枚举封闭**：`Record` 拒绝未知动作（fail fast）；`RestorePruneState` 则
  保留未来版本写入的未知动作（降级/升级往返不丢决策、不回弹）。

## 4. 组装层过滤与「已看过」注记

`contextAssembler.assemble` 对每条消息调 `applyPruneDecisions`：按账本已记录
的动作生成模型可见形态（上表右列）。决策是 UID 的纯函数——`Has` 单调稳定，
同一消息的可见形态跨请求逐字节稳定复用，绝不回弹。

**「已看过」注记**（对齐 Claude「Claude is told whether it has already seen a
dropped image」）：账本记 `image_blocks_stripped` 的消息，在组装产物中于该消息
位置得到一个 text 注记块（原位「图片→注记」替换）：

```text
[已看过] 本条消息中的图片/文件已从上下文移除——你此前已看过这些内容，无需重新读取。
```

- 目的：模型因上下文缺图而看不到图时，明确知道「已看过、已被移除」，不再重复
  `view_image`/重读。
- 注记是**组装层产物**：只存在于发给模型的请求里，落盘 History 与 transcript
  字节零改写、零泄漏。
- 每条消息修剪至多一次：注记一旦出现恒定出现（账本单调 + 纯函数），重复组装
  不叠加；触发轮之后组装产物重新稳定（非触发轮恢复「前缀稳定 + 尾部追加」）。
- 注记文本计入组装产物 token（NaiveCounter 按 text 块 len/4），进度条口径
  （`SessionContextUsage/Breakdown`）同样按组装产物估算，不虚高。

## 5. sidecar 契约（宿主持久化）

SDK 不碰磁盘：`PruneState` 的持久化是宿主的职责，接缝只有两个 API——
`Snapshot()`（导出字节）与 `RestorePruneState(data)`（重建账本）。

**文件约定**（主仓 im/prunestate.go 现行实现）：

- 文件名 `prune_state.json`，与 `history.json` 同目录同生命周期（整目录删除
  自动覆盖）。
- 写入时机挂在历史落盘（SaveSessionHistory）旁：尽力而为，写失败静默跳过
  （快照丢的只是重启后的缓存经济性，不影响正确性）。
- 账本为空（无任何决策）时不写文件：旧会话无 sidecar 即无修剪，不给存量会话
  平添写放大。
- 前置条件：会话目录已存在（history.json 已落盘），不为已删除的会话凭空创建
  目录。
- 会话删除时联动清内存账本条目：同 ID 重建的新会话不得继承旧账本。

**JSON 形态**（`pruneStateSnapshot`，version 1）：

```json
{
  "version": 1,
  "entries": {
    "uid-abc": ["image_blocks_stripped", "reasoning_cleared"],
    "uid-def": ["tool_result_truncated"]
  }
}
```

- `entries`：消息 UID → 动作字符串数组。动作按字典序排列，Go map 键序稳定，
  同一内存态两次快照字节相同（落盘无抖动 diff）。
- **兼容语义**（`RestorePruneState`）：文件缺失/损坏 → 空账本（等价无修剪）；
  `version` 不识别 → 报错拒绝；未知动作字符串 → 保留（跨版本往返）；空 UID
  条目 → 跳过；空动作数组条目 → 跳过。
- **恢复时机**（主仓）：进程重启后首次访问该会话时从 sidecar 恢复到内存账本，
  之后组装层照常按账本过滤——重启前后决策一致，被剥内容不「回来又消失」。

## 6. KV cache 约束与行为测试 seam

组装/修剪体系的一切设计服务于前缀缓存经济性（Claude prompt caching 与
DeepSeek context caching 均按前缀命中）：

1. 只追加：transcript 落盘 append-only；
2. 裁剪决策稳定复用且单调向前：账本无移除路径；
3. 绝不回弹、绝不中段改写：组装产物是 UID × 账本的纯函数；
4. 全量压缩为低频前缀重置：豁免（低频、不可避免、可接受）。

非触发轮相邻两次请求的组装产物严格「前缀稳定 + 尾部追加/尾部裁剪」；空闲修剪
触发轮的差异恰为一次性、单调的修剪点集合，之后重新稳定不回弹。

Runtime 级行为测试 seam（`pkg/api/runtime_prune_behavior_test.go`）以 fake
model 驱动完整多轮回合，固化五条外部可观察行为：① transcript 完整性；② 组装
单调性（含全量压缩触发轮前缀重置豁免）；③ 修剪不可逆；④ 回合内材料保留；⑤
告知语义（图被剥后模型可见「已看过」注记）。六套 compactor 单元测试
（compact / compact_archive / compact_preserve / compact_strip_tool_io /
micro_compact / reactive_compact）按同套语义适配。

## 7. 代码地图

| 关注点 | 位置 |
|--------|------|
| 修剪账本（内存模型 + 快照/恢复 API） | `pkg/api/prune_state.go` |
| 组装层（组装公式 + 决策过滤 + 注记） | `pkg/api/context_assembler.go` |
| 阈值压缩（触发 + 摘要 + 归档） | `pkg/api/compact.go` |
| 反应式压缩（prompt_too_long 兜底） | `pkg/api/reactive_compact.go` |
| 空闲修剪（记账式微压缩） | `pkg/api/micro_compact.go` |
| 组装点接线（runLoop 每次模型调用前） | `pkg/api/runtime_internal.go` |
| 进度条口径（按组装产物估算） | `pkg/api/agent.go`（SessionContextUsage/Breakdown） |
| sidecar 落盘/恢复（宿主参考实现） | 主仓 `im/prunestate.go` |
| 行为测试 seam（五断言） | `pkg/api/runtime_prune_behavior_test.go` |
