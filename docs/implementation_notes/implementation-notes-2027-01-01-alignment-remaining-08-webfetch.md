# 票 08 实现笔记：WebFetch redirect deny 再校验 + 上限可调 + 内网口径

日期：2027-01-01 ｜ 仓：agentsdk-go-sdk（只落盘，本轮不 commit）

## 设计决策

1. **「deny 再校验」实现为 allowlist 校验**：本仓 `sandbox.NetworkPolicy` 模型是
   `DomainAllowList`（白名单 + 通配后缀），不存在独立 deny 列表。语义等价落实为：
   redirect 每跳落地 host 在 `CheckRedirect` 内重跑 `policy.Validate(host)`，
   未命中即断（`http.Client` 在 CheckRedirect 返回 error 时不会发出该跳请求，
   天然「不先放行再跟随」）。错误信息含落地 host（`redirect to %s`）。
2. **缓存顺序**：既有顺序「先 policy.Validate 再读缓存」保持不变（deny 变化
   生效于缓存命中之前）；redirect 校验在网络层，与缓存无交互。
3. **SSRF guard 作用范围**：`checkWebFetchRedirectTarget(from,to)` 只在
   `via` 非空（即真实 redirect 跳）时执行，首跳入口 URL 不做内网预检（保持
   loopback 直抓豁免，SDK 测试依赖本地服务）。

## 内网预检口径（票面选项 a，已落票）

维持 loopback 直抓豁免（自托管本地服务是合法场景、SDK 默认网络白名单唯一放行面）
+ SSRF guard **恒开、无开关**，阻断「公网入口 redirect 进内网
（loopback/私网 RFC1918/链路本地/unspecified）」；内网互跳不受影响。
禁止静默保留现状的要求满足：口径 a 落票表并留痕于此。

## 提问作答形态（A@79）：裁剪，理由留痕

官方用小模型对页面内容作答；本 SDK 工具层无模型句柄（模型在 Runtime 层），
在工具内引入模型调用会倒置依赖且增加延迟/成本；IM 载体用户直接读正文亦可。
裁剪，不改工具输出形态；prompt 参数保留原语义（随结果透传展示）。

## 偏离 / 取舍

- 新增构造器 `NewWebFetchToolWithOptions(WebFetchOptions)` 而非改
  `NewWebFetchToolWithPolicy` 签名（零破坏）；`NewWebFetchTool` 内部转发。
- `MaxRedirects<=0` 回落默认 5、`MaxBodyBytes<=0` 回落 5 MiB：零值即官方默认，
  不配置零回归。
- SSRF guard **恒开、无开关**（对抗性审查第 1 轮发现初版开关字段为死代码，
  二选一取删除字段）：`checkWebFetchRedirectTarget(from,to)` 以**上一跳**
  （`via[len(via)-1]`）为 from，公网跳内网（loopback/私网 RFC1918/链路本地/
  unspecified）一律阻断；内网互跳不受影响。恒开不影响既有 loopback 直抓
  与本地测试（本地测试链 from 均为 loopback，guard 放行）。

## 验证

- `go test ./pkg/tool/builtin/ -run TestWebFetch`：20 例全过（含新增 8 例：
  redirect deny 阻断/放行、公网→内网 6 种目标、loopback 互跳、maxRedirects=2
  第 3 跳报错、默认 5 零回归、正文上限可配）。
- 包全量：仅已知基线失败 TestGlobToolExecuteValidatePathRejectsSymlinkMatch
  （Windows symlink 权限）。
- `go build ./...` 通过（并行线程 WIP 在途时曾出现瞬时编译错，均系票外文件
  pkg/tool/mcp_reconnect.go、pkg/api/agent.go 的中间态，稳定后自愈）。

## 待定问题

（审查修复后无遗留待拍板项。）

## 对抗性审查修复记录（第 2 轮，2027-01-01）

- 修复 1：删除死开关字段 `BlockPublicToIntranet`，SSRF guard 恒开（更保守）。
- 修复 2：guard 的 from 由 `via[0]`（原始入口）改为上一跳 `via[len(via)-1]`，
  堵住「内网入口 → 公网中转 → 云元数据/私网」的绕过链；补回归测试
  TestWebFetchRedirectChainIntranetViaPublicBlocked。
- 复核：TestWebFetch 20 例全过；包全量仅已知基线失败
  TestGlobToolExecuteValidatePathRejectsSymlinkMatch。
