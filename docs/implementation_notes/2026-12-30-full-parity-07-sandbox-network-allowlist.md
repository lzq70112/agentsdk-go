# 实现笔记：票 07 沙箱网络白名单（2026-12-30）

## 设计决策

1. **技术路径**：宿主内嵌白名单代理（`pkg/sandbox/allowlist_proxy.go`）。受限 bash 子进程经 `HTTP_PROXY/HTTPS_PROXY` 环境变量指向 `127.0.0.1:<随机端口>` 代理；代理对 plain-HTTP（绝对 URI）转发前、对 HTTPS CONNECT 隧道建立前，都先过 `NetworkPolicy`（`DomainAllowList`）域名白名单判定。这是票面「技术候选」中选定的 env 注入方案。
2. **fail-closed（用户拍板 2026-12-30）**：
   - 代理策略为 nil（校验器不可用）→ 一律 403，绝不退化为全放行（`TestAllowlistProxyFailClosed` 钉住）。
   - 代理监听启动失败 → 整次 `New()` 失败（不静默降级成无白名单直连）。
   - 上游不可达 → 502 + 原因，不伪造成功。
3. **settings 消费面**：`Sandbox.Network.AllowDomains`（新增字段，merge/clone 已同步）。`New()` 读 settings → 沙箱启用且配置了白名单时启动代理 → `registerTools` 注入受限 bash（沙箱关闭或无白名单不接线，旧行为）→ `Runtime.Close()` 停止代理。
4. **NO_PROXY 豁免**：代理环境变量自带 `NO_PROXY=localhost,127.0.0.1,::1`——本机回环流量不出代理（避免破坏本地服务访问），白名单判定只对回环外目标生效。这是有意的正确语义，E2E 测试用 127.0.0.2（回环但不匹配 NO_PROXY 字面量）作为 deny 目标。

## 偏离之处

1. 顺手修复了既有 `net_policy.go` `matchesHost` 的通配 bug：`*.example.com` 用裸 `HasSuffix(target, suffix)` 导致 `notexample.com` 误匹配——新实现要求 `.suffix` 边界（`target == suffix` 仍放行裸域）。该 bug 由票 07 验收②的规则行为测试抓出，属白名单正确性范畴，不是票外越界。
2. settings 只支持 `AllowDomains`（新增）；`HTTPProxyPort/SocksProxyPort`（bring your own proxy）仍只解析不消费——与本票无关，见待定问题。

## 审查记录

对抗性审查（2026-12-30）：通过。4 条验收均有真实测试覆盖；死代码 helper（sandboxProxyAddress/sandboxProxyHealthCheck）按审查意见删除，接线处直接读 `sandboxNetProxy.addr`。遗留：监听失败→New 失败分支无直接测试（需注入 listen 失败，成本高，作为决策记录在案）。

## 权衡取舍

- **白名单来源**：settings `AllowDomains` 是本票配置面；`opts.Sandbox.NetworkAllow`（代码级默认本地网段）继续走 webfetch/WebSearch 的 `NetworkPolicy` 校验路径，两来源未合并——代理白名单只吃 settings（显式配置面），避免把宽泛的私有网段默认值误扩成代理放行面。
- **plain-HTTP 转发实现**：服务端收到的请求 URL 无 scheme，统一按 `http://` 转发（CONNECT 隧道承担 TLS）。

## 待定问题

1. `SandboxNetworkConfig.HTTPProxyPort/SocksProxyPort`（自带代理）何时消费？当前解析后未使用。
2. 非遵循代理环境变量的客户端（部分 Go 二进制硬编码直连、DNS 层流量）不受此白名单约束——env 注入方案的固有限制，如需强制需 v2（如 Windows WFP 过滤层）。

## 测试

- 单元：`pkg/sandbox/allowlist_proxy_test.go`（6 个用例：deny/allow plain HTTP、通配+隐式子域规则、CONNECT 隧道 deny/allow、fail-closed）
- 单元：`pkg/tool/builtin/bash_network_proxy_test.go`（env 注入 + 默认不注入）
- 单元：`pkg/api/sandbox_network_bridge_test.go`（settings 提取 + 接线判定 + 健康探测）
- E2E：`pkg/api/sandbox_net_e2e_test.go`（Runtime 级 curl deny/allow、settings 改配置行为变化）
- 预存失败基线：`TestGlobToolExecuteValidatePathRejectsSymlinkMatch`（Windows 无符号链接权限，与本次改动无关，改动前后均失败）。
