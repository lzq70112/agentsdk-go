# 票 02-a 实施笔记：沙箱 FS OpenValidated 内核（GB-102 阶段 2 第一步）

**日期:** 2027-01-01 | **状态:** 已交付待验收 | **依赖设计:** 主仓 docs/spec/2027-01-01-qa-gap-fixes/02-design.md（§8 裁定）

## 范围

只做 02-a「sandbox 内核」：可选接口 + 双平台原子打开实现 + 单元/竞态测试。**不动任何工具消费面**（02-b/02-c 未开工）。

## 接口与实现

### 1. 可选能力接口（pkg/sandbox/interface.go:28-35）

```go
type OpenValidatedPolicy interface {
    FileSystemPolicy
    OpenValidated(path string, dir bool) (*os.File, error)
}
```

与设计 §2.5 一致；未实现的策略（noop/测试桩）继续走旧 Validate 路径，无回退。

### 2. FileSystemAllowList.OpenValidated（pkg/sandbox/fs_policy.go:97-141)

两道防线：
- **快筛**：normalize + allowlist 前缀 within（复用 `Allow(path)` 逃生门语义——§8.3 裁定的「注册真实目标路径」即可通过）；
- **最终防线**：委托 `PathResolver.OpenResolve` 逐段下钻。

错误分类沿用既有约定：symlink → `ErrSymlinkDetected` 包装，其余 → `ErrPathDenied`。

### 3. PathResolver.OpenResolve（pkg/sandbox/path_resolver.go:96-125）

复用 maxDepth 深度上限与 `".."` 拒绝，然后分派到平台实现 `openResolved(clean, dir)`。旧 `Resolve`/`ensureNoSymlink`/`openNoFollow` 语义原样保留（兼容薄壳，设计 §2.4）。

### 4. Unix 逐段 openat 下钻（open_nofollow_unix.go:20-70，!windows）

- 从 `/` 目录句柄起（`unix.Openat(AT_FDCWD, "/", O_DIRECTORY)`），逐组件 `unix.Openat(parentFd, part, O_RDONLY|O_CLOEXEC|O_NOFOLLOW|O_DIRECTORY)`；
- 中间段：子 fd 变父 fd，父 fd Close；最终文件段去 O_DIRECTORY、保留 O_NOFOLLOW；
- ELOOP → `ErrSymlinkDetected`；ENOTDIR/ENOENT → `ErrPathDenied`；不回退（§4.1 fail-closed 口径）；
- openat2/RESOLVE_BENEATH 不用（不可移植），openat+O_NOFOLLOW 逐段即为最终防线（§2.2）。macOS 同构成立。

### 5. Windows 逐段 reparse 拒绝（open_nofollow_windows.go，windows）

与设计 §2.3 的实现取舍（**偏离点，需评审知悉**）：设计原文写「CreateFile 打开目录句柄后 DeviceIoControl(FSCTL_GET_REPARSE_POINT) 判定」，实际实现采用**先 `GetFileAttributes` 检 `FILE_ATTRIBUTE_REPARSE_POINT` 位 + 段路径逐段拼接打开目录句柄验证存在性**的等价序列：
- 任一段属性位命中 reparse point（junction/symlink/挂载点，含 Lstat ModeSymlink 盲区）即 `ErrSymlinkDetected`，fail-closed 不回退；
- 中间段打开目录句柄（FILE_FLAG_BACKUP_SEMANTICS）验证后即关；最终段 `CreateFile(GENERIC_READ, OPEN_EXISTING, FILE_FLAG_OPEN_REPARSE_POINT|BACKUP_SEMANTICS|SECURITY_SQOS_PRESENT|SECURITY_ANONYMOUS)` 持句柄交付（os.NewFile）；
- 卷根（含 UNC）先过 reparse 检查——subst/云同步挂载面 fail-closed，逃生门走 `Allow(真实目标)`（§8.3）；
- 残余差异：Windows 中间段「属性检查」与「目录句柄打开」仍是两个系统调用，严格说中段仍有毫秒级窗口（最终段属性检查后 CreateFile 同理）。Unix 侧逐段 openat 是真原子；Windows 侧如需进一步收窄可换 FSCTL_GET_REPARSE_POINT on handle 方案，**此取舍留给评审/02-b 前确认**。
- 旧 `openNoFollow`（检查即关）原样保留供 Resolve 兼容路径，移入 open_resolved_windows.go。

## 测试（pkg/sandbox/open_validated_test.go + splitter/helpers，10 例）

| 用例 | 结果 |
|---|---|
| TestOpenValidatedNormalPathRead（正常读取，句柄内容一致） | PASS |
| TestOpenValidatedDirHandle（dir=true 目录句柄） | PASS |
| TestOpenValidatedRejectsOutsideAllowlist（allowlist 外拒绝） | PASS |
| TestOpenValidatedSymlinkFinalComponent（最终组件 symlink → ErrSymlinkDetected） | SKIP（本机无 symlink 特权；按 §6.2 设计 Skip 不虚报） |
| TestOpenValidatedJunctionParentWindows（junction 中段，ModeSymlink 盲区面） | PASS |
| TestOpenValidatedParentTraversal（".." 拒绝） | PASS |
| TestOpenValidatedAllowEscapeHatch（Allow 逃生门：Allow 前拒、后放） | PASS |
| TestOpenValidatedDirMismatch（dir=true 目标是文件 → 拒绝） | PASS |
| TestOpenValidatedSymlinkRaceAfterResolve（§5 注入式竞态：T0 校验通过 → T1 换 symlink → T2 原子打开拒绝） | SKIP（同 symlink 特权） |
| TestOpenResolveComponentsSplitterWindows | PASS |

symlink 特权不可用时 Skip 是既定豁免口径；junction 用例已等价覆盖 reparse 拒绝主面。

## 验证命令与结果（Windows，go1.26.4）

- `go build ./...` → OK
- `go vet ./pkg/sandbox/ ./pkg/tool/ ./pkg/api/` → 无输出（过）
- `go test ./pkg/sandbox/` → ok（36 例 PASS，3 例 SKIP：2 个本票 symlink 特权例 + 1 个既例）
- `go test ./pkg/tool/` → ok（含既知基线外无失败；TestGlobToolExecuteValidatePathRejectsSymlinkMatch 本次未触发失败）

## 与他票共享文件交叉披露

- 本票改：interface.go（+OpenValidatedPolicy）、fs_policy.go（+OpenValidated，纯增量）、path_resolver.go（+OpenResolve，纯增量）、open_nofollow_{unix,windows}.go（重写为句柄化实现，旧 openNoFollow 保留）、新增 open_resolved_{unix,windows}.go 与测试文件。
- 工作树中 allowlist_proxy.go / net_policy.go / net_policy_more_test.go 等的未提交 hunks 属票 08/19 遗留 WIP，**本票未触碰**，diff 中可见的改动与 02-a 无关。
- 未 commit、未 add（纪律：只落盘）。

## 对 02-b 的衔接要点

1. 消费入口：`policy, ok := fs.(sandbox.OpenValidatedPolicy)`；`f, err := policy.OpenValidated(path, false)`（文件）/ `(path, true)`（目录）。
2. read 侧：`io.ReadAll(f)` + `f.Stat()` 上限；写侧（O_CREATE 语义）**02-a 未提供**——Unix openat O_CREATE|O_EXCL 与 Windows CREATE_NEW 句柄打开按设计 §2.2.4/§2.3.3 属 02-b 需要时补（届时在 resolver 加 OpenResolveCreate 或扩展签名，走评审）。
3. 错误分类已统一：`ErrSymlinkDetected`（`errors.Is` 可判）——02-b 的 executor 统一拒绝码可直接消费。
4. `readAllFile` helper 已放 pkg/sandbox/open_validated_helpers_test.go（仅 test 构建内）。
5. Windows 中段残余窗口的取舍（上文偏离点）建议 02-b 开工前由评审确认是否收紧为 FSCTL-on-handle 方案。
