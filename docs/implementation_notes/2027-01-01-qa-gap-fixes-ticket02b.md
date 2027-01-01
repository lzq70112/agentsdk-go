# 票 02-b 实施笔记：沙箱 FS OpenValidated 工具消费面（GB-102 阶段 2 第二步）

**日期:** 2027-01-01 | **状态:** 已交付待验收 | **依赖:** 02-a（OpenValidated 内核，验收 PASS）

## 范围

只做 02-b「文件工具消费面 + 写侧补齐 + executor 统一拒绝码」。**不动 02-c（bash/powershell cwd/env-file）**。

## 交付项（对应协调者裁定的 02-a 残留 1-3）

### 1. 写侧句柄接口（残留 1 主项）

`pkg/sandbox/interface.go:37-51` 新增可选能力接口 `CreateValidatedPolicy`：
- `OpenValidatedCreate(path, create bool) (*os.File, error)`：create=true 排他创建（Unix `openat(O_WRONLY|O_CREAT|O_EXCL|O_NOFOLLOW)`，Windows `CREATE_NEW`）；create=false 以 GENERIC_WRITE 打开既有文件。目录段逐段下钻语义与 02-a OpenResolve 完全一致，杜绝路径级 Create 跟随 symlink（设计 §2.2.4/§2.3.3）。
- `RenameValidated(oldPath, newPath) error`：rename 前对源/目标各做一次逐段 symlink/reparse 复检（复用 `Validate` 的 Resolve 逐段检查 + allowlist 前缀判定），`os.Rename` 不再跟随被换出的 symlink——W3 面收口。复检与 rename 之间的残窗与 Windows 中段窗口同级（§4.2 已裁定接受的毫秒级残留），不放大。

实现落点：
- `pkg/sandbox/path_resolver.go:100-124`（OpenResolveCreate + testAfterValidateHook 注入点，见 §3）
- `pkg/sandbox/open_nofollow_unix.go:106-165`（openResolvedCreateUnix：父段 openat 下钻 + 最终段 O_EXCL/O_WRONLY）
- `pkg/sandbox/open_nofollow_windows.go:166-225`（openResolvedCreateWindows：逐段 reparse 检查 + 最终段 CREATE_NEW/OPEN_EXISTING+GENERIC_WRITE）
- `pkg/sandbox/fs_policy.go`：OpenValidatedCreate/RenameValidated + classifyResolverError

### 2. fs_policy 错误分类 errors.Is 链（残留 2，低危）

`fs_policy.go:148-156` 新增 `classifyResolverError`：`errors.Is(err, ErrSymlinkDetected)` 优先，其次 ErrPathDenied，其余包 ErrPathDenied。`Validate`（fs_policy.go:77-79）与 `OpenValidated`（原 :135）两处 `strings.Contains(err.Error(), "symlink")` 字符串匹配全部替换。resolver 平台实现的错误已自带 sentinel 包装（02-a 落地），分类不再依赖文案。

### 3. testAfterValidateHook 注入点（残留 3）

`path_resolver.go:127-134`：`var testAfterValidateHook func(path string)` + `runAfterValidateHook`；写侧路径（openResolvedCreate*）在快筛通过后、真实打开前调用。生产代码恒 nil、零开销。测试 `TestAfterValidateHookInjection` 用 hook 在 T0-T2 之间换 symlink，锁死「注入即拒绝」语义（设计 §5.2，票 14 可直接复用）。

### 4. 工具消费面切换（全部带旧策略回落，行为不劣于现状）

| 工具 | 文件:行 | 改动 |
|---|---|---|
| read 文本 | file_sandbox.go readFile/readFileHandle | 策略实现 OpenValidatedPolicy → OpenValidated 句柄 + io.ReadAll，size 上限用 f.Stat()；目录预检保文案（Windows 无 BACKUP_SEMANTICS 打不开目录句柄，句柄面会报 Access denied——预检只为错误文案保真，安全判定仍由原子打开承担） |
| read 多模态/PDF | read.go readRawFile:470 | 同上句柄化；旧策略回落 os.ReadFile |
| view_image | view_image.go Execute:103 | 同上句柄化 |
| notebook_edit 读 | notebook_edit.go applyEdit:161 | 同上句柄化；写回经 writeFile 自动走句柄化原子写 |
| write | file_sandbox.go writeFile/writeFileValidated | 策略实现 CreateValidatedPolicy → temp 经 OpenValidatedCreate(true) 排他创建 + RenameValidated 发布 + mode chmod（口径同 writeFileAtomicRaw，含失败清理）；旧策略回落 writeFileAtomicRaw |
| edit | 无独立改动 | 经 base.readFile/base.writeFile 自动继承句柄面（read-modify-write 期间窗口与旧 temp+rename 等价，W3 已收口在 rename 复检） |
| grep_search | grep_search.go searchFile:157 | 策略实现 OpenValidatedPolicy → OpenValidated 句柄替代 os.Open；旧策略回落 |
| glob | 未改 | 设计 §3 定为 Validate-only + 文档化，最终打开由 read 兜底 |

### 5. executor ErrSymlinkDetected 统一拒绝码

`pkg/api/runtime_tool_executor.go:788`（Execute 结果回收点）+ :1064 `annotateSymlinkDenial`：工具错误链可 `errors.Is(err, sandbox.ErrSymlinkDetected)` 时，`Data["error"]="symlink_detected"`；无 Result 的裸 err 补失败 Result。不改变 err 本身与模型可见文案——机器可判通道供票 14 guard 呈现消费，不重复实现底层判定。

## 测试

**sandbox 侧**（open_validated_create_test.go + open_validated_create_windows_test.go，10 例）：create 新建/排他冲突/覆盖打开/allowlist 外拒绝/junction 父段创建拒绝（Windows 免特权，PASS）/rename 目标 symlink 拒绝（无特权环境 SKIP）/rename 正常/allowlist 外 rename 拒绝/hook 注入竞态/errors.Is 分类。另 02-a 的 junction 用例与 mklinkJunction helper 移入 `//go:build windows` 专属文件（修 Linux 交叉 vet）。

**工具侧**（ticket02b_handle_test.go，7 例）：read 句柄读/allowlist 外拒绝（errors.Is ErrPathDenied）/write 新建+覆盖+temp 无残留/edit 周期/grep_search 句柄命中/notebook_edit 句柄读编辑/FileState 先读后写守卫不变（安全语义未因句柄化放宽）。

**api 侧**（ticket02b_symlink_code_test.go）：annotateSymlinkDenial 三分支（带 Result/裸 err/成功路径不受影响）。

## 验证命令与结果（Windows，go1.26.4）

- `go build ./...` → OK
- `go vet ./pkg/sandbox/ ./pkg/tool/... ./pkg/api/` → 无输出（过）
- `go test ./pkg/sandbox/ -count=1` → ok（新 10 例 + 02-a 10 例；3 例 SKIP 均为 symlink 特权不可得，既定豁免口径）
- `go test -race ./pkg/sandbox/ -count=1` → ok
- `go test ./pkg/tool/ ./pkg/api/ -count=1` → ok
- `go test ./pkg/tool/builtin/ -count=1` → 1 失败：TestGlobToolExecuteValidatePathRejectsSymlinkMatch（**已知基线豁免**，Windows symlink 特权，与本票无关）
- `GOOS=linux GOARCH=amd64 go build ./pkg/sandbox/ ./pkg/tool/...` → OK
- `GOOS=linux go vet ./pkg/sandbox/` → OK（junction helper/用例移入 windows 专属文件后通过）

## 与他票共享文件交叉披露

- 本票改：pkg/sandbox/{interface,fs_policy,path_resolver,open_nofollow_unix,open_nofollow_windows,open_resolved_unix,open_resolved_windows}.go、pkg/tool/builtin/{file_sandbox,read,view_image,notebook_edit,grep_search}.go、pkg/api/runtime_tool_executor.go；新增 3 测试文件 + 2 windows 专属测试文件。
- runtime_tool_executor.go 改动仅为「结果回收点追加 annotateSymlinkDenial + 文件尾 helper」，**票 06 覆参复检块（matchDeny + guardPaths.Evaluate 复检）原样未动**；permission_deny.go / settings_bridge.go / tool/registry.go / tool_registration.go / net_policy.go 本票未触碰。
- 主仓票面 Status 改为「accepted（02-b 已交付待验收）」，未越权标 02-b 为 accepted。
- 未 commit、未 add（纪律：只落盘）。

## 对 02-c 与票 14 的衔接要点

1. **02-c**：消费入口同 02-b——`policy, ok := fs.(sandbox.OpenValidatedPolicy)`；cwd 段 `OpenValidated(dir, true)` 拿目录句柄（Unix 可 f.Chdir，Windows 按 §4.2 fail-closed 保持）；env file 读取可复用 02-b 的 readFileHandle 模式。bash.go 与票 13/18 冲突面 02-b 未触碰。
2. **票 14**：`testAfterValidateHook` 注入点已落地（path_resolver.go:127），§5.3 竞态矩阵可直接复用；统一拒绝码经 `errors.Is(err, sandbox.ErrSymlinkDetected)` 或 `Data["error"]=="symlink_detected"` 消费；executor 改动须基于本票之后的 runtime_tool_executor.go 重读（新增 :788/:1064 两处）。
3. **未验证项**：Unix 侧 openResolvedCreateUnix / OpenValidated 全链仅交叉编译+vet 验证（本机 Windows），未跑 Linux 实测；symlink 特权用例（rename 目标 symlink、SymlinkFinalComponent、hook 注入路径在 symlink 特权环境的 ErrSymlinkDetected 精确分支——hook 测试断言的是并集）在无特权环境 SKIP，需在特权环境或 buildbox 补跑确认。
