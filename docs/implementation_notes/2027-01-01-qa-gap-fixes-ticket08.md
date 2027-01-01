# 实现笔记：票 08 — PowerShell 与沙箱网络面加固

- 日期：2027-01-01
- 仓：agentsdk-go-sdk（HEAD 23bb991，只落盘未 commit/add）
- 覆盖缺陷：GB-204、GB-205、GA-S4-12、GA-S4-15、GA-S4-16、GB-403
- 状态：implemented；独立验收 PASS（qa-gap-fixes-acceptance/ticket-08.md，8 项全 PASS、无回炉项，「裸 Bash 不外推到 powershell」口径被验收接受）

## 改动文件清单

| 文件 | 缺陷 | 改动 |
|---|---|---|
| pkg/sandbox/net_policy.go | ② | `matchesHost` 增加 IP 网段规则分支（`192.168.*` 前缀通配与 CIDR 仅对 IP 字面量生效，复活死配置）；新增 `(*DomainAllowList).ValidateResolvedAddress`（DNS rebinding 复核）与 `isIntranetIP` |
| pkg/sandbox/allowlist_proxy.go | ② | CONNECT 路径 `net.Dial` 改为 `p.dialValidated`：解析出的 IP 经 `ValidateResolvedAddress` 复核后建立隧道 |
| pkg/tool/builtin/web_fetch.go | ③ | client 注入 transport 级 DialContext 钩子 `checkWebFetchDialAddr`：非内网 host 字面量解析到内网 IP 即拒（loopback 直抓豁免维持既有口径） |
| pkg/api/permission_deny.go | ① | `compileDenyRules` 接受 powershell selector；`matchDeny` 中 powershell 调用同时消费 bash 工具的 selector 规则（裸 Bash 规则不外推）；注释与文档注释同步 |
| pkg/guard/guard.go | ① + 票 07 遗留 | `Evaluate` 重构：powershell 与 bash 走同一 critical/protected 检测（rm/重定向/写命令族）；删除死代码 `redirectTarget`（确认 pkg/ 内零引用后删，票 07 笔记与事实不符项已顺手清理） |
| pkg/tool/builtin/powershell.go | ④⑤ | 新增 `SetChildEnvAllowlist`/`SetNetworkProxy`（复用 bashChildEnv/bashAppendEnv）；`Execute` 接线 `cmd.Env`；`resolvePowerShellExecutable` 重写为「env 覆盖 → 已知安装位置探测（Program Files/LOCALAPPDATA/系统内置），绝不 PATH 搜索」 |
| pkg/api/tool_registration.go | ④ | powershell 注册接线 `SetChildEnvAllowlist(opts.Sandbox.ChildEnvAllowlist)`、`SetNetworkProxy`（沙箱启用时）、CLI 模式 AllowShellMetachars |
| pkg/api/mcp_bridge.go | ⑥ | `matchesRule` URL 比对改 `mcpRuleURLMatches` 归一化（小写/去尾斜杠/默认端口折叠 https:443、http:80），解析失败回落 EqualFold |

新增测试文件：
- `pkg/sandbox/net_policy_ticket08_test.go`（网段规则复活 + rebinding 复核）
- `pkg/sandbox/allowlist_proxy_ticket08_test.go`
- `pkg/api/permission_powershell_ticket08_test.go`（①⑥）
- `pkg/tool/builtin/powershell_ticket08_test.go`（④⑤）

## 红绿证据

- ①⑥ 红测先行：`TestDenyBashSelectorHitsPowerShellTicket08` 修复前 FAIL（`Bash(curl:*)` 对 powershell 零命中，"powershell curl call must be denied"），修复后 PASS；`TestMatchesRuleURLNormalizationTicket08` 修复前 FAIL（尾斜杠不命中），修复后 PASS。
- ② 测试与实现同步编写（`TestMatchesHostIPWildcardAndCIDRTicket08`、`TestValidateResolvedAddressTicket08P`），中途一次设计修正：公网 IP 不强制过白名单（白名单是域名面，公网段无穷枚举不现实），复核聚焦内网 IP——`example.com→93.184.216.34` 必须放行、`evil.example→192.168.1.5` 必须拒，修正后全绿。
- ④⑤ `TestPowerShellChildEnvAllowlistTicket08`（SECRET_TOKEN 注入环境，PS 内 GetEnvironmentVariable 读不到）、`TestPowerShellResolverNoPATHSearchTicket08`（PATH 首位投放假 pwsh.exe 不得命中）、`TestPowerShellResolverEnvOverrideTicket08` 全部 PASS。

## 验证命令与输出

```
go build ./...            # 通过
go vet ./...              # 无输出（通过）
go test ./pkg/sandbox/ -count=1        # ok 1.4s
go test ./pkg/guard/ -count=1          # ok 0.6s
go test ./pkg/api/ -count=1            # ok 44s（后续重跑 196s 含 MCP 面，均 ok）
go test ./pkg/tool/builtin/ -count=1   # 仅 TestGlobToolExecuteValidatePathRejectsSymlinkMatch 失败（已知基线，Windows symlink，勿追）
go test ./pkg/shellmatch/ -count=1     # ok
```

票面验收命令 `go test ./pkg/guard/ ./pkg/sandbox/ ./pkg/tool/builtin/ -run 'PowerShell|Proxy|Fetch|Bridge'` 全 ok。

## 设计取舍（假设声明）

1. **① 裸规则外推口径**：`Bash` 裸工具名 deny 不外推到 powershell（PS 有独立工具名可单独 deny）；selector 规则外推——规则面写 `Bash(curl:*)` 的意图是「命令行出网约束」。若验收认为裸规则也该外推，改 `matchDeny` 中 `rule.kind != denyBare` 条件一处即可。
2. **② 复核语义**：只拦「公网域名 rebinding 进内网」；IP 字面量直连内网、loopback 直抓维持既有豁免口径（web_fetch 注释已钉）。默认白名单 `192.168.*`/`10.*`/`172.16.*` 由死配置复活为真放行规则（`ValidateResolvedAddress` 对内网 IP 检查这些规则命中即放行）。
3. **⑤ 候选集**：Program Files\PowerShell\7、LOCALAPPDATA WindowsApps（MSIX stub 注意：WindowsApps 下 pwsh.exe 可能是 0 字节 reparse stub，`os.Stat` 会命中——若本机实况如此，env 覆盖是逃生门；未实测 stub 场景，风险留验收）。
4. **H5/APK**：本票纯 SDK 侧安全面，无 im/admin/static 改动，双端同步不适用。

## 验收低风险记录（验收报告如实登记）

- R1：WindowsApps 下 pwsh.exe 可能是 MSIX reparse stub，`os.Stat` 会命中，本机未实测该场景；env 覆盖（AGENTSDK_PWSH_EXECUTABLE）是逃生门。
- R3：web_fetch 对整数形式畸形 IP（如 2130706433）解析失败放行——依赖连接层不可达兜底。

## 遗留 / 给后续票的衔接提示

- **票 14**（共享 pkg/guard/guard.go、runtime_tool_executor.go）：`matchDeny` 现签名仍为 `(rules, toolName, params, workdir)`；票 06 的覆参后复检块（runtime_tool_executor.go:568-590）未触碰。guard.go 我删掉了文件尾部死函数 `redirectTarget`，票 14 若基于旧行号引用注意整体前移约 47 行。
- **票 19**（共享 guard.go、shellmatch/readonly.go）：票 07 的 readonly.go 改动未触碰；guard.go Evaluate 已重构为非 switch 结构（bash/powershell 共路 + write 族分支），票 19 的 guard 改动请基于现行结构。
- **票 09**（共享 permission_deny.go）：powershell selector 编译在 bash 分支（:66），powershellInheritsBash 逻辑在 matchDeny（:209-223），勿与 xargs/引号改动互相覆盖。
- powershell_test.go 既有用例未改；票面验收③的「env 仅含白名单」在真实 PS 子进程内验证（GetEnvironmentVariable 断言），非仅单元层。
