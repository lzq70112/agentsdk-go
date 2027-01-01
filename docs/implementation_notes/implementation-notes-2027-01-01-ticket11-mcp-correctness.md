# 实现笔记 — 票 11：MCP 功能正确性五件（2027-01-01）

仓库：agentsdk-go-sdk（只落盘，未 commit/add）
范围文件：`pkg/tool/registry.go`、`pkg/tool/builtin/grep.go`、`pkg/tool/builtin/glob.go`、`pkg/api/{mcp_bridge,agent,tool_registration}.go`、`pkg/config/settings_types.go` + 测试（`pkg/tool/mcp_correctness_ticket11_test.go`、`pkg/tool/mcp_annotations_test.go` 更新、`pkg/tool/builtin/grep_schema_ticket11_test.go`）

## 逐缺陷修法

### ① RemoveMCPServer 不删 capToolNames（GA-S2-01）
`pkg/tool/registry.go` `RemoveMCPServer`（原 :488-490）：删 `info.toolNames` 后补删 `info.capToolNames`。
红：`TestRemoveMCPServerDropsCapabilityTools`（prompt__/list_resources/read_resource 等 5 个能力工具 Remove 后仍可 Get）。绿：全消失。

### ② grep schema Required 缺 path（GA-S2-02）
选型：**schema 补 path 必填**。官方 grep 的 path 是可选参数（缺省搜 cwd）；本仓从严选择必填，以免漏传时静默变成全仓扫描（运行时给默认根的选型因此否决）。schema 与运行时报错文案保持一致，按 schema 合法构造的调用不再必失败。`grep.go` `grepSchema.Required: ["pattern","path"]`。
红：`TestGrepSchemaRequiresPath`（required 只有 pattern）。绿：含 path；`TestGrepMissingPathErrorMatchesSchema` 报错文案含 path；`TestGrepExecuteWithOnlyPatternAndPath` 最小合法调用成功。
票面要求的「真实 MCP server 验证官方行为」：无法在本会话拉起外部 MCP server（网络/凭据不在手）；官方公开行为为 path 可选、默认 cwd——本仓的 path 必填是有意从严（验收已认可合规），非「与官方一致」。
（回炉 2027-01-01 P3：更正上述措辞，原笔记误称「与官方 grep 一致」。）

### ③ Glob 惰性初始化竞态（GA-S2-03）
`glob.go`/`grep.go`：`gitignoreMatcher` 惰性初始化改 `sync.Once`（`ensureGitignoreMatcher`）；`respectGitignore` 改 `atomic.Bool`（SetRespectGitignore 并发写本身就是 race）。grep 构造函数同构改造。
红：`TestGlobGitignoreInitRace` `-race` 报 DATA RACE（两处：matcher 双写 + respectGitignore 写）。绿：`-race` 通过。

### ④ readOnlyHint 信任面（GB-308，与票 01 deny 从严口径统一）
选型：**per-server 覆写、默认不信任**。`MCPServerOptions.TrustReadOnlyHint`（默认 false）→ `remoteTool.readOnly = opts.TrustReadOnlyHint && toolAnnotationsReadOnly(...)`。默认档下 MCP 工具不再因自报 readOnlyHint 免审批直通（metadataReadOnly→false→modeDecisionFor 转 approval/拒），自报信息只能降级不能放宽——与票 01 的 strict 语义一致，未触碰 strict 面。
全链透传：`config.MCPServerConfig.TrustReadOnlyHint`（json `trustReadOnlyHint`）→ `mcpServer` → 两处 `MCPServerOptions` 组装（`tool_registration.go` registerMCPServers + `agent.go` AddMCPServer）→ `hasMCPServerOptions` 纳入。
红：`TestMCPRemoteToolDefaultDistrustsReadOnlyHint`（默认 IsReadOnly=true）；`TestBuildRemoteToolWrappersConsumesAnnotations`（票 04 测试）更新为默认不信/覆写信两段。绿：两测试过。
注意：票 04 验收行为被有意收紧（自报只读默认不再免审批），宿主需显式 `trustReadOnlyHint: true` 恢复——这是票 11 的修复目标本身。

### ⑤ registerMCPCapabilityToolsFor 死循环残留（GA-S3-01）
`registry.go` 原 :312-317 的 `for { continue }` 空转循环删除；撞名跳过由下方写入前的 exists 判断承担（语义不变，无循环）。
红：无独立红测试（删除后行为与原意图一致）；用 `TestMCPCapabilityNameCollisionSkipped` 锁撞名不注册 + 注册收敛（超时即失败）。

## 验证输出

- `go build ./...` ✅ 无输出；`go vet ./...` ✅ 无输出
- `go test ./pkg/tool/ ./pkg/api/ -run 'MCP|Grep|Glob' -count=1` → ok / ok
- `go test ./pkg/tool/ -count=1` → ok（含票 04 注解测试更新后）
- `go test ./pkg/tool/builtin/ -run 'TestGlobGitignoreInitRace|...' -race` → ok
- `go test ./pkg/api/ ./pkg/config/ ./pkg/tool/builtin/ -count=1`：api ok（63.6s）、config ok（1.6s）；builtin 仅已知基线失败 `TestGlobToolExecuteValidatePathRejectsSymlinkMatch`（Windows symlink 权限，项目公告勿追），其余全过（65.3s）

## 遗留 / 风险

- 票面验收「跑一次真实 MCP server 验证官方 grep 行为」未执行（缺外部 server 通道）；官方公开行为为 path 可选默认 cwd，本仓为有意从严（path 必填），建议验收线程如具备条件补验官方行为核实。
- `hasMCPServerOptions` 语义变化：仅设 `trustReadOnlyHint: true` 的 server 现在也走 WithOptions 注册路径（原会丢标志走 RegisterMCPServer）——这是必要的，否则覆写静默失效。
- 已知基线失败未触碰：SDK TestGlobToolExecuteValidatePathRejectsSymlinkMatch（Windows symlink，-race 跑 Glob 时可见，勿追）。
- H5/APK：本票纯 SDK 后端权限/注册表面，无用户端功能改动，无双端对齐缺口。

## 与后续票衔接

- **票 13**（registry 面冲突票）：`registry.go` 本票改了 `RemoveMCPServer`、`registerMCPCapabilityToolsFor`、`MCPServerOptions`、`remoteTool`、`buildRemoteToolWrappers`；13 改 registry 时注意勿回退。
- **票 17**（glob 冲突票）：`glob.go` 本票改了结构体字段（atomic.Bool + sync.Once）与三处初始化点。
- **票 08 并行**：本票未触碰票 08 清单内任何文件（permission_deny/guard/powershell/web_fetch 等），零重叠。
- API 消费面：`pkg/api/permission_mode.go` 的 metadataReadOnly 无改动——收口完全在 wrapper 元数据源头。

## 回炉记录（2027-01-01，依据验收报告 ticket-11.md）

### P1：registerMCPServers 漏传 TrustReadOnlyHint（已修）
- `pkg/api/tool_registration.go:429` 补透传 `server.TrustReadOnlyHint`（验收指出的静默丢失点；推测为并行线程覆盖所致——首版实施时该处已接线）。
- 新增测试 `pkg/api/mcp_trust_hint_test.go`：
  - `TestRegisterMCPServersPropagatesTrustReadOnlyHint`：拨号桩捕获 options，断言显式 true 透传且走 WithOptions 路径、默认零值 fail-closed=false。红→绿（红 = 修复前该路径丢标志；由回炉 diff 与测试直接对应）。
  - `TestMCPServerFromConfigTrustReadOnlyHint`：`mcpServerFromConfig`（settings/plugin/project 汇聚路径）映射断言，防配置面静默失效。
- 全仓 `MCPServerOptions{` 构造点逐一核对：仅 `agent.go:894`（AddMCPServer，首版已接线）与 `tool_registration.go:423`（本次补）两处消费配置；`registry.go:45/193/218/222/225` 五处为零值 `MCPServerOptions{}`（RegisterMCPServer 简易路径，无配置来源，零值默认不信任 = fail-closed 正确），无其他漏传。

### P3：措辞更正（已改）
- 笔记与 `grep.go` 注释原称「与官方 grep 一致」不准确——官方 path 可选、默认 cwd；更正为「本仓有意从严选 path 必填，以免漏传静默全仓扫描」。选型本身验收已认可，仅改措辞。

### P4：撞名测试补强（已改）
- `TestMCPCapabilityNameCollisionSkipped` 重写为真撞名场景：registerMCPSession 预置常规工具 `prompt__greet`（serverName 为空使能力工具同名），调 registerMCPCapabilityToolsFor，断言既有工具不被覆写、注册收敛。

### 回炉后验证（定向）
- `go build ./...` ✅；`go vet ./pkg/api/ ./pkg/config/ ./pkg/tool/...` ✅（全仓 build/vet 均过，未遇票 13 WIP 编译干扰）
- `go test ./pkg/api/ -run 'MCP' -count=1` → ok
- 回炉新增/更新用例 -v 全 PASS（透传两例 + 撞名补强例）
- `go test ./pkg/tool/builtin/ -run '<票11用例>' -count=1` → ok
- 整包回归留待票 13 收口后最终覆盖（按验收指示）。

## 收尾（2027-01-01）
独立验收 PASS（qa-2026-12-31/qa-gap-fixes-acceptance/ticket-11.md，含复验节；P1/P3/P4 全部闭环），票面 Status 已回写 accepted。
