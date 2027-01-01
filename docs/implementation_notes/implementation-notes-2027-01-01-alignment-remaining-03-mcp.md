# 票 03 实现笔记：MCP OAuth / 项目级 .mcp.json / 断线重连

日期：2027-01-01 ｜ 仓：agentsdk-go-sdk（只落盘，未 commit）

## 设计决策
1. **重连默认开**（票面「默认开」）：`defaultReconnectConfig()` = 5 次、500ms 起步 2^n 退避、30s 封顶。Registry 全局 `reconnectCfg`，per-server 覆盖面预留（`mcpReconnectState.cfg`）。
2. **重连记账挂 registry 而非会话池**：池（mcp_pool.go）只负责驱逐死条目；恢复动作（重建会话 + 刷新工具面 + 能力面重挂）由 `Registry.watchRegisteredSessionDeath`（每 server 一个 goroutine 等 `session.Wait()`）驱动。池化/非池化（stub）会话统一覆盖。
3. **pending 标志**：`mcpReconnectState.pending` 统一表达「会话已死、重连中」窗口（审查复核后由池状态近似改为显式标志，消除非池化会话漏报）；disabled 终态同锁清 pending，防 Execute 先查 pending 永远到不了 disabled 分支。
4. **项目级 .mcp.json 解析位置**：`pkg/config.LoadProjectMCP(workdir)` 纯函数（config 层可测）；合并在 `api.collectMCPServers` 第五参，**settings > 项目级 > plugin**（票面拍板）。标准形 `{"mcpServers":{...}}` 优先，键存在（含空对象）即不走 flat 兜底，无误吞歧义；校验规则与 plugin 侧同源（type/command/url 必填，fail loudly）。
5. **加载失败降级**：项目级解析失败仅告警跳过（与 plugin loader 同语义），不阻断 New。
6. **OAuth 半步边界**（票面拍板）：token/headers 静态注入链路既有（MCPServerConfig.Headers → headerRoundTripper，http/sse 生效，会话池签名含 headers——token 变更必换连接）；本票补「401/403 认证失败错误透出 server 名 + 恢复指引」（`wrapMCPAuthError`，仅认证类错误包装，不误标）。完整 OAuth2 授权码流/回调/token 刷新明确留遗留。

## 偏离之处
- 票面范围写 pkg/mcp/mcp.go、pkg/plugin/mcp.go、pkg/config——实际重连/错误文案落在 pkg/tool（registry 才持有会话与工具面），pkg/mcp 未动；.mcp.json 解析在 pkg/config、合并在 pkg/api/mcp_bridge.go。属落点选择，行为覆盖票面全部验收。

## 权衡取舍
- 重连循环内 registry 锁不持有（连接/列工具在锁外），`closeMCPSessionInfo` 旧会话关闭在锁内是已知轻微阻塞点（会话 Close 幂等且通常快），接受。
- `ReconnectConfig` 暂无 settings 键暴露（票面只要求可配开关 + 默认开；经 `Registry.setReconnectConfig` 代码面可配）。settings 配置面如需暴露属后续小票。

## 待定问题
- 无（无 spec 冲突）。

## 测试
- 新增：pkg/tool/mcp_reconnect_test.go（9 例）、mcp_oauth_test.go（4 例）、mcp_reconnect_process_test.go（1 例）、pkg/config/mcp_project_test.go（7 例）、pkg/api/mcp_bridge_test.go 追加 3 例。
- `-race -count=2` 通过；pkg/mcp、pkg/plugin、pkg/tool、pkg/config、pkg/api 全量绿（api 全量一次 TestPromoteRemovedAllowRevokesNextTurn 偶发超时，复跑全量通过，属票 06 WIP 面的时机敏感测试）。
