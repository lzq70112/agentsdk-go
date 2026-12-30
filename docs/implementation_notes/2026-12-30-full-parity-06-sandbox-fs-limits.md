# 票 06：沙箱 FS 边界 + 资源限流 —— 实现笔记

**日期：** 2026-12-30　**票：** 06-sandbox-fs-limits　**仓库：** agentsdk-go-sdk（主实现）
**提交：** ee30633 feat(sandbox): 沙箱 FS 边界 + 资源限流（票06 full-parity）

## 实现要点

1. **Windows junction/reparse point 逃逸**：Go `Lstat` 下 junction 带 `ModeIrregular` 不带 `ModeSymlink`，沿用 `os.OpenFile` + `FILE_FLAG_OPEN_REPARSE_POINT` 语义的 `openNoFollow` 自研替代实现（`pkg/sandbox/open_nofollow_windows.go`），路径解析与 FS 策略各补回归测试（`path_resolver_windows_test.go`、`fs_policy_test.go`）。
2. **资源限流生产接线**：`ResourceLimits.MaxProcesses` / `ResourceUsage.Processes` 新增；BashTool 以 `atomic.Int64` 计并发命令数，前台 `Execute`、流式 `StreamExecute`、后台 job 三条路径各自 Enter/Exit，超限拒绝并返回可诊断错误（`bash.go`、`bash_stream.go`、`bash_jobs.go`）。
3. **bash 写守卫**：`bash_write_guard.go` 从命令文本抽取写目标（`strings.Fields` 切段 + 段内扫描 `>` 重定向），三条执行路径在 workdir 解析后、子进程启动前经 FS 策略校验；`SetWriteGuard` 仅在受沙箱会话注入，普通会话旧行为不变（`bash_sandbox_guard_test.go` 钉住隔离）。
4. **api 桥接**：`Manager.FileSystemPolicy()` 提取口（`sandbox_bridge.go`）→ `Options.sandboxFS`（仅 New() 内部）→ `registerTools` 注入受限 bash 与进程上限；沙箱禁用不接线。

## 验证

- `go build ./...` 通过；`pkg/sandbox`、`pkg/tool`、`pkg/tool/builtin` 测试全绿。
- Runtime 级端到端（`sandbox_fs_e2e_test.go`，显式启用沙箱）：受限 bash 写界外被拒、write 工具同源边界。
- 并行约束遵守：仅动本票文件；共享文件（agent.go/options.go/tool_registration.go）以 hunk 级临时 index 提交，票 02/09/14 的 WIP 未混入、未回退。

## 遗留项

- 内存量限流（`MemoryBytes`）：ResourceLimiter 仅有进程数维度的生产接线，内存约束待后续票。
- 写目标抽取基于文本分段（`strings.Fields` + `>` 扫描），heredoc/tee 等复杂写法不覆盖；建议后续对高危元字符保守拒绝。
- 环境性预存失败（与本票无关）：`TestGlobToolExecuteValidatePathRejectsSymlinkMatch` 需 Windows symlink 特权；pkg/api 存在票 08 漏提交 read.go 的编译失败（在他人票范围内）。
- 实施过程因达最大迭代中断过一次，按用户授权以最小可提交闭环收口，细节从简。
