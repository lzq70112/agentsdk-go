# 票 02-c 实施笔记：bash/powershell cwd/env-file 句柄化（GB-102 阶段 2 第三步）

**日期:** 2027-01-01 | **状态:** 已交付待验收 | **依赖:** 02-a（内核）+ 02-b（消费面与写侧，验收 PASS）

## 范围

只做 02-c「shell 工具 cwd/env-file 面」：bash/powershell 的 workdir 段、bash env file 读取、bash_write_guard 路径校验、cwd 探测回写判定。**不碰 runtime_tool_executor.go / permission_deny.go / settings_bridge.go**（票 14 并行域）；bash.go 改动仅两处函数体（ensureDirectory、bashClaudeEnvFileEntries），票 13 的 spool/Success 语义未触碰。

## 改动明细

### 1. bash ensureDirectory 句柄化（bash.go:750-780）

策略实现 `OpenValidatedPolicy` 时 cwd 段改走 `OpenValidated(path, true)` 目录句柄：校验+打开合一，检查后被换 symlink/junction 的 W1/W2 残窗在打开时刻拒绝。**Windows 无 chdir-by-handle**：目录句柄 Stat 验证后即关——执行期 SetCurrentDirectory 残窗按设计 §4.2/§8.2 已裁定口径接受（不放大）。旧策略/测试桩回落 Validate+Stat（行为不劣于现状，设计 §2.5）。

### 2. powershell resolveWorkdir 句柄化（powershell.go:305-345）

同口径：OpenValidatedPolicy → 目录句柄；否则回落。两工具对称。

### 3. bash env file 读取句柄化（bash.go:114-150）

`bashClaudeEnvFileEntries` 增 policy 参数；policy 实现 OpenValidatedPolicy 时以 `OpenValidated(filePath, false)` 原子打开读 env 文件（hooks 注入通道的读取面同样收口），文件缺失/越界按既有口径**静默跳过**（注入尽力而为，不阻断命令，行为不变）。旧策略回落 os.ReadFile。调用点 buildChildEnv（bash.go:295）。

### 4. sentinel 错误补包（sandbox 侧小改，02-b 遗留面）

`pkg/sandbox/path_resolver.go:152` 与 `open_resolved_windows.go:28` 的旧 `Resolve` 路径错误 "symlink rejected ..." 补 `%w: ErrSymlinkDetected` 包装——02-b 的 classifyResolverError 走 errors.Is 后，这两处文案型错误会被误分类为 ErrPathDenied（bash_write_guard 消费 Validate 路径时暴露）。纯包装新增，不改语义。

### 5. 未改的点（边界说明）

- bash_write_guard.checkPath（bash_write_guard.go:52）仍走 `g.policy.Validate`——**Validate 本身已逐段 Lstat+openNoFollow**，且 02-a 后其错误已带 sentinel；junction 盲区实测：Lstat 对 junction 返回 ModeSymlink 缺位但 openNoFollow 的 GetFileAttributes reparse 位检查能拦（见测试 TestBashWriteGuardHandlePolicyPath PASS）。未强行句柄化（guard 只做「校验」不产生 I/O 句柄，句柄化无收益）。
- cwd 探测回写（updateSessionCwd，bash_cwd.go:100）仍走 Validate：同上，reparse 位检查已覆盖 junction 面，测试 TestBashCwdProbeHandlePolicyPath 锁定 junction cwd 不记入。
- Unix f.Chdir 优化未做：当前实现是「校验后关句柄、子进程自行 chdir」，Windows/Unix 行为一致；Unix 侧逐段 openat 下钻时句柄已绑定真实 inode，校验与 chdir 之间残窗与 Windows 同级（§4.2 已接受）。如需进一步收窄（Unix 打开目录句柄 + fork 前 f.Chdir）属执行器结构改动，超出 02-c「cwd 校验面」范围，记为可选后续项。

## 测试（ticket02c_cwd_test.go 3 例 + ticket02c_cwd_windows_test.go 4 例，均 PASS）

| 用例 | 锁定意图 |
|---|---|
| TestBashEnsureDirectoryHandleBased | allowlist 内正常 cwd 放行（行为不变） |
| TestBashEnsureDirectoryRejectsOutside | allowlist 外 cwd 拒绝（回归，ErrPathDenied） |
| TestBashClaudeEnvFileHandleBased | env file 句柄读：allowlist 内正常注入；allowlist 外静默跳过 |
| TestBashEnsureDirectoryRejectsJunction（win） | cwd 段 junction → ErrSymlinkDetected（旧两段式盲区面封死） |
| TestPowerShellResolveWorkdirHandleBased（win） | powershell 对称：正常放行 + junction 拒绝 |
| TestBashWriteGuardHandlePolicyPath（win） | write guard 对 junction 中段写目标拒绝 + 正常路径不受影响 |
| TestBashCwdProbeHandlePolicyPath（win） | cwd 探测到 junction → 拒绝记入（"denied by sandbox policy"） |

## 验证命令与结果（Windows，go1.26.4）

- `go build ./...` → OK
- `go vet ./pkg/sandbox/ ./pkg/tool/...` → 无输出
- `go test ./pkg/sandbox/ ./pkg/tool/ ./pkg/api/ -count=1` → 全 ok
- `go test ./pkg/tool/builtin/ -count=1` → 1 失败 = 已知基线豁免 TestGlobToolExecuteValidatePathRejectsSymlinkMatch（symlink 特权，与本票无关）
- `GOOS=linux GOARCH=amd64 go build ./pkg/sandbox/ ./pkg/tool/...` + `GOOS=linux go vet ./pkg/sandbox/ ./pkg/tool/builtin/` → OK
- `go test -race`（02-c 定向）→ ok

## 与他票共享文件交叉披露

- 本票改：pkg/tool/builtin/{bash,powershell,bash_cwd 未见改}.go 实际为 bash.go（两函数体）+ powershell.go（一函数体）、pkg/sandbox/{path_resolver,open_resolved_windows}.go（两处 sentinel 包装，1 行级）；新增 2 测试文件。
- bash.go：票 13 的 spool init / Success 语义、票 06 writeGuard 结构、票 08 workdirOverride 均未触碰（diff 仅 ensureDirectory 与 bashClaudeEnvFileEntries 函数体及后者签名 +policy 参数）。
- sandbox 两文件 1 行级 sentinel 包装是 02-b classifyResolverError 的正确性补丁，评审时请与 02-b 一并看。
- runtime_tool_executor.go / permission_deny.go / settings_bridge.go（票 14 并行域）本票零触碰；未 commit、未 add。

## 票 02 整体收口建议（GB-102 闭环判定）

1. **代码面已闭环**：02-a 内核（OpenValidated/OpenResolve 双平台原子打开）→ 02-b 消费面（read/view_image/notebook/edit/write/grep_search 句柄化 + 写侧 OpenValidatedCreate/RenameValidated + executor 统一拒绝码）→ 02-c shell 面（cwd/env-file 句柄化）。设计 §3 工具清单逐行对照：read/write/edit/notebook_edit/view_image/grep=句柄化；glob=Validate-only（设计明定）；bash/powershell cwd/env-file=句柄化+残窗接受。
2. **已接受残留（不阻塞闭环）**：Windows 中段毫秒级 TOCTOU（02-a 验收裁定）；bash 子进程执行期 cwd 残窗（§4.2 裁定）；W3 rename 复检后毫秒级窗口（同级）。三者均无放大路径。
3. **建议验收点**：①两平台测试面复跑（含 Linux 实测——写侧与 cwd 链本机仅交叉编译验证）；②ticket-02-b/ticket-02-c 验收报告落 qa-2026-12-31；③票 14 开工（GB-305）直接消费 OpenValidated/CreateValidated/RenameValidated + 统一拒绝码，不再自建判定；④全部 PASS 后票面 Status 才可标 accepted。
4. **可选后续（不阻塞）**：Unix cwd 打开句柄 + fork 前 f.Chdir 收窄执行期窗口；FSCTL-on-handle 收紧 Windows 中段（02-a 验收 §二留的 ~20 行小项）。
