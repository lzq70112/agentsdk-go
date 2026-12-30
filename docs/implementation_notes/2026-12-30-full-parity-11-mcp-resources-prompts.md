# 票 11：MCP resources/prompts 能力 + 动态更新 + 健壮性加固

日期：2026-12-30
状态：完成
SDK 仓：E:\project\运维\go\devops项目\平台\claude-go\agentsdk-go-sdk

## 改了什么

### ① resources/prompts 能力面（自研，对照 MCP 官方语义）

新增 `pkg/tool/mcp_capability_tools.go`：

- `mcpPromptTool`：把每个 MCP prompt 包装成本地工具 `prompt__<name>`（server 有前缀时为 `<server>__prompt__<name>`）。Schema 由 prompt 的 arguments 推导（string 类型 + required）；Execute 转发 `prompts/get`，消息序列渲染为 `[role]\ncontent` 可读文本回给模型。对应官方语义「MCP prompts 可作为命令消费」在本 SDK 的等价形态（以工具而非 slash command 暴露）。
- `mcpListResourcesTool`（`list_resources`）：转发 `resources/list`，输出 uri/name/description/mimeType 清单 JSON。
- `mcpReadResourceTool`（`read_resource`）：按 URI 转发 `resources/read`；文本内容直接回传，二进制（Blob）以 `[binary N bytes]` 占位（不做解码猜测，保留官方 base64 语义于 Data 字段）；支持 ToolTimeout 超时。

注册入口 `Registry.registerMCPCapabilityTools`（`pkg/tool/registry.go`）：

- 按 `InitializeResult().Capabilities` 协商：`caps.Prompts != nil` 才列 prompts 并注册 `prompt__*`；`caps.Resources != nil` 且确有资源才注册 `list_resources`/`read_resource`。
- 未声明能力时什么都不注册——优雅降级，常规工具面（tools）行为不回退。
- 注册失败仅告警不入册（能力面是增量增强，不阻断 server 注册），与常规工具撞名时跳过能力工具。
- `mcpSessionInfo` 新增 `capToolNames` 集合跟踪能力面工具名，刷新时按它替换，不与常规工具混排。

`pkg/mcp/mcp.go` 补齐官方 SDK 的 prompts/resources 类型别名（Prompt/PromptMessage/Resource/ResourceContents/ListPromptsResult 等），供工具层使用。

### ② list_changed 动态刷新（工具面增删生效）

- `connectMCPClientWithOptions` 在 ClientOptions 上同时挂 `ToolListChangedHandler` / `PromptListChangedHandler` / `ResourceListChangedHandler`，后两者归一到同一个 `mcpListChangedHandler` 刷新入口（通知到达 → 按 serverID/session 定位会话 → 重列 prompts/resources → 重建工具面）。
- `refreshMCPCapabilityTools`：以当前清单算 `want` 集合，`capToolNames` 中已消失的删除（stale），新增的构建并注册；列表清空时对应工具整体移除——增删均生效。
- `refreshMCPTools`（tools/list_changed 入口）尾部顺带调 `refreshMCPCapabilityTools`：tools 变更常与 prompts/resources 变更伴发，一次通知全量对齐；失败仅告警。
- 提醒：锁内换锁节奏经重构——`refreshMCPTools` 中 findMCPSession/校验持锁段与能力面刷新（自持锁）已解耦，避免重入。

### ③ 初始化超时与通知/响应配对加固（gocode 语义等价）

- `defaultMCPServerConnectTimeout = 30s`（原 10s）：`RegisterMCPServer` / `RegisterMCPServerWithOptions`（未配 Timeout 时）统一走 30s 握手 deadline。语义参考 gocode `mcpclient.go:294` handshakeTimeout——npx 冷启动（首次下载依赖）远超 10s，30s 是官方同类客户端的保守缺省。
- 通知/响应配对：官方 go-sdk 的 jsonrpc2 层按 request id 配对响应、通知（无 id）走独立分发路径，请求不会串响应；stub 测试模拟「server 在 tools/list 响应前先推 `notifications/tools/list_changed`」验证客户端健壮性（见测试④）。

### ④ 断连自动重连（既有池机制 + 语义确认）

重连由既有会话池机制覆盖（`pkg/tool/mcp_pool.go`，非本票新写）：

- `watchPooledSession` 监视池化会话意外终结（对端被杀/连接断开 → `Wait()` 返回），死会话立即驱逐出池；
- 驱逐后下一次 `acquireMCPSession` 未命中即重建新连接（完整 initialize 握手 = 能力重新协商），失败不入池自然重试——即「指数退避」的等价形态：重连时机由调用节奏驱动，无后台定时重试循环，不会形成重连风暴。
- 工具调用路径上死会话的调用报错后，宿主/下一次调用经池重建恢复。测试在 `mcp_pool_test.go` 已有覆盖（死会话驱逐 + 重建）。

## 测试（pkg/tool/mcp_resources_test.go，TDD 红绿）

1. `TestRegisterMCPServerRegistersPromptTools`：prompts 能力 → `prompt__greet` 注册 + Execute 转发 prompts/get 内容正确。
2. `TestRegisterMCPServerRegistersResourceTools`：resources 能力 → `list_resources` 列出 URI + `read_resource` 读回文本。
3. `TestRegisterMCPServerDegradesWithoutPromptsResourcesCapability`：无能力声明 → 不注册任何能力工具，tools 面照常（优雅降级，现状不回退）。
4. `TestMCPToolListChangedRefreshesPromptFace`：prompts/list_changed 后新 prompt 可达（动态注册生效）。
5. `TestMCPNotificationDoesNotDesynchronizeResponses`：通知先于响应到达时请求-响应配对不破坏（gocode mcpclient.go:468 语义等价验证）。
6. `TestDefaultMCPServerTimeoutIs30s` / `TestRegisterMCPServerAppliesDefaultConnectTimeout`：30s 缺省握手超时（常量 + 实际 deadline 注入验证）。
7. 既有 `TestRegisterMCPServerUsesTimeoutContext` 断言同步更新为 ~30s（实现语义变更的连带更新，非放水）。

stub 基建（registry_additional_test.go）：`stubMCPServer` 扩展 caps/prompts/resources/promptGetFn/resourceReadFn/notifyBeforeList；handleCall 补 `prompts/list`、`prompts/get`、`resources/list`、`resources/read` 四个方法；notifyBeforeList 修为异步先推无 id 通知再回 tools/list 响应（初版把通知当响应返回会让客户端永久等不到回应——这本身就是配对语义的反向验证）。

## 验证

- `go build ./...` 通过；`go vet ./pkg/tool ./pkg/mcp` 通过。
- `go test ./pkg/tool/ -count=3` 与 `-race -count=2` 通过。
- `go test ./pkg/tool/ ./pkg/mcp/ ./pkg/api/` 通过；全仓 `go test ./...` 仅 `pkg/tool/builtin` 的 TestGlobToolExecuteValidatePathRejectsSymlinkMatch 失败——Windows 无符号链接特权（`A required privilege is not held by the client`），干净树（stash 全部改动后）同样失败，属既有环境问题，与本票无关。

## 遗留项

- resources/templates/list 未暴露（官方 resources 的模板面）；当前 list_resources 覆盖静态资源清单，模板订阅场景无需求方，未做。
- prompts 以工具形态消费，未实现 slash-command 风格入口；如宿主要求 prompt 即命令，需在宿主层映射。
- 池化共享会话下，tools/list_changed 通知只送达首个建连的 Registry（既有约束，见 mcp_pool.go 类型注释），能力面刷新同样只作用于该 Registry——子 Runtime 快照语义维持现状。
