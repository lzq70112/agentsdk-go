# 票 05 实现笔记：Checkpoint / 回滚（文件快照 + rewind）

日期：2026-12-30　提交：406c46c　状态：完成（测试全绿，未 push）

## 设计要点

- **自实现文件快照 + WAL，不绑定 git**（用户拍板）：宿主工作目录不要求是 git 仓。存储为 `快照库目录/<session>/<id>/meta.json + files/*.bin`，meta 记录每个文件的路径、内容拷贝文件名、权限位与是否快照时点不存在（deleted）。快照生命周期（Create/List/Restore/Cleanup）语义参照 gocode `internal/checkpoint`，代码为重写。
- **快照挂点**：`runtimeToolExecutor.execute` 在 PreToolUse 合并参数之后、Executor 执行之前调用 `snapshotBeforeWrite`——write/edit 命中时按目标 file_path 建快照（`pkg/api/runtime_tool_executor.go`）。旁路语义：快照失败仅 warn 日志，不阻塞正常写入（一次快照故障不应放大成工具故障）。
- **Rewind 语义**（`pkg/api/checkpoint_runtime.go`）：恢复文件内容/权限；快照时点不存在的文件恢复时删除；该快照之后的快照全部作废，后续 ID 重新计数。恢复涉及的文件从会话文件状态表（FileState）整条作废——缓存指纹/已读视图随回滚失效，强制模型重新 read 再 edit/write，避免 stale 指纹误拒。
- **会话生命周期**：ClearSession 与历史容量淘汰（onEvict）都会 release 快照管理器并删除磁盘快照，防快照库无限增长。
- **路径基准**：相对路径按 sandbox root 解析（New() 内 `opts.checkpointWorkdir = sbRoot`），与 write/edit 的写入面同源；Sandbox.Root ≠ ProjectRoot 时快照仍按 Sandbox.Root 解析，属有意行为（与写入面一致）。

## 官方限制对齐（对照 checkpointing 7 项限制的裁剪）

- 每会话保留最近 100 个快照（官方 turn 粒度同值），超限淘汰最旧。
- 大文件（>1 MiB，与写入面沙箱上限同源）与二进制文件（含 NUL 或非法 UTF-8 前缀，前 8KB 判定）跳过不快照，记入 `Snapshot.Skipped`；rewind 时这些文件不回滚。
- 只快照写入面明确指定的文件路径，不做全目录扫描。

## 使用方式（宿主侧）

```go
rt, _ := api.New(ctx, api.WithCheckpointStore(filepath.Join(root, ".agents", "checkpoints")))
// 写类工具自动快照；宿主按需：
snaps, _ := rt.ListCheckpoints(sessionID)
snap, _ := rt.Rewind(sessionID, snaps[0].ID)
```
未设置 `WithCheckpointStore` 时全部挂点短路，行为与历史版本一致（零开销）。

## 测试

- `pkg/checkpoint/checkpoint_test.go`：Create/List/Restore/Cleanup、上限淘汰、大文件/二进制跳过、deleted 恢复（rewind 后新文件被删除）、rewind 后 ID 重新计数、并发安全。
- `pkg/api/checkpoint_runtime_test.go`：Runtime 级编辑→快照→再编辑→rewind→文件内容断言；未配置时短路；Rewind 后 FileState 条目作废（再次 edit 前必须重新 read）；ClearSession 清盘。

## 遗留 / 边界

- 快照为同步文件 IO，在工具执行前串行发生；1 MiB 上限保证单文件开销可控。
- 无 oplog/undo 命令：SDK 不做 /rewind 斜杠命令（对齐宿主形态，暴露 ListCheckpoints/RewindTo API 由宿主接入）。

## 回炉修复（bsk E2E 验收发现的 P0）

- `sanitizeSession` 原收敛条件只对含 `/\` 或 `.` 前缀的 ID 走白名单替换，`ui:2e1630c50c14658c` 这类 `ui:` 前缀会话（admin UI 全部会话）的 `:` 原样进目录名，Windows mkdir 报 "The directory name is invalid"——写前快照永远生成不出来，rewind 实际不可用。SDK 测试全用 `s1` 这类干净 ID，测不出。
- 修法（改为白名单制）：无条件按 `a-zA-Z0-9-_` 白名单收敛，其余字符（含 Windows 非法的 `<>:"/\|?*`、控制字符、点号）替换为 `_`；发生替换时追加原 ID 的 FNV-1a base36 短哈希，防不同原 ID 碰撞（`ui:1` 与 `ui_1` 收敛到不同目录）。空/纯点 ID 仍返回空串报错。
- 新增测试：含 `:` 会话 ID 全链路 Create→Rewind（真实落盘非 skip）；碰撞防护与非法字符不动点断言。
