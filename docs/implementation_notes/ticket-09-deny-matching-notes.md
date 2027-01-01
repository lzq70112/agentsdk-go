# 票 09 实现笔记：deny 匹配面（xargs 中转 + 引号拆词 + 缺省路径参数）

- 日期：2027-01-01 | 仓：agentsdk-go-sdk（只落盘，未 add/commit）
- 改动文件：
  - `pkg/shellmatch/pattern.go`：新增导出函数 `StripPairedQuotes`、`HasXargsRelay`、`HasShellRelay`；新增 **deny 专用入口 `MatchSegmentDeny`**（先按 MatchSegment 原语义匹配，失配再剥成对引号匹配一遍）。`MatchSegment` 本体**未改**（与基线等价，allow 白名单零变化）。
  - `pkg/api/permission_deny.go`：`bashSegmentMatches` 开头接 `HasXargsRelay||HasShellRelay` 从严命中；段匹配改调 `MatchSegmentDeny`；`mcpParamMatches` 按 strict 双口径——strict=true（deny）走 `MatchSegmentDeny`，strict=false（allow）走原 `MatchSegment` 不剥引号；文件路径块支持缺省路径参数（有正模式 deny 规则且 workdir != "" 即命中）。
  - `pkg/api/permission_deny_ticket09_test.go`：三条新用例（红→绿）。
  - `pkg/shellmatch/pattern_deny_entry_test.go`：allow 面回归用例（回炉补）。
- 回炉修正（验收问题①）：初版把二遍匹配误入 `MatchSegment`，导致工具级 allow 白名单（pkg/tool/builtin/bash.go:1668、pkg/api/session_sandbox.go:229）也被剥引号放行，与披露矛盾。已按协调者裁定 (a) 收进 deny 专用入口 `MatchSegmentDeny`，`MatchSegment` 恢复基线语义。deny 调用点全量核查：`bashSegmentMatches`、`mcpParamMatches`（strict=true 分支）两处走 MatchSegmentDeny；allow 调用点（permission_allow.go:154 MatchCommandAll、session_sandbox.go:229、bash.go:1668、mcpParamMatches strict=false 分支）均走原语义，与基线等价。
- 回炉修正（复验 R2）：复验探针实测 `mcpParamMatches({cmd:'de""ploy prod'}, …, strict=false)`=true——初版把 mcpParamMatches 整体接 MatchSegmentDeny，allow 面 MCP 参数级规则被剥引号匹配，**放宽自动放行面**，与票 01「allow 不可判定形态不命中→走审批」从严口径冲突（且笔记「strict 语义同向从严」披露不完整）。裁定同问题①口径（allow 零变化）：mcpParamMatches 按 strict 拆双口径，strict=false 走原 MatchSegment。票 01 不可判定形态语义原样未动。用例 `TestMCPParamMatchesQuoteSplitTicket09` 锁定（strict=true 引号命中 / strict=false 引号不命中 / missing 双态 / 普通形态双态）。
- 选型记录（票面要求票内写明）：
  - ① xargs/sh -c 中转选**命中**而非告警：deny 是安全边界，宁多拒；allow 语义不动（MatchCommandAll 不接这两个检测，不扩大放行面）。
  - ② 引号剥离只在 deny 路径：工具命令段经 `MatchSegmentDeny`（bashSegmentMatches 调用）；MCP 参数值 strict=true 时同样走 `MatchSegmentDeny`、strict=false 走原 `MatchSegment`（回炉 R2 拆口径）。`MatchSegment` 保持基线语义，allow 面（白名单与 MCP 参数 allow 规则）零变化——不命中只是多走一次审批。
  - ③ 缺省路径参数从严命中仅在「存在非否定正模式规则 + workdir 可锚定」时触发；纯否定规则（`Read(!x)`）缺省路径不命中（无正模式则 deny 本就不拦）。显式非 .env 路径照旧聚合评估，无过拦。
- 红绿证据：三用例首跑 FAIL（xargs 3 例、引号 3 例、缺省 path 2 例），实现后 PASS。回炉后 allow 面用例（MatchSegment(`e""val x`)==false 且 MatchSegmentDeny==true）随实现直接绿；回炉前（二遍匹配误入 MatchSegment）该断言为红，验证锁住回归。R2 回炉后 `TestMCPParamMatchesQuoteSplitTicket09` 直接绿；回炉前（mcpParamMatches 整体走 MatchSegmentDeny）strict=false 引号断言为红。
- 验证（R2 回炉后复跑）：`go build ./...` ✓、`go vet ./...` ✓（exit 0）、`go test ./pkg/shellmatch/ -count=1` ok（0.703s）、票 09 四用例定向 `-v` 全 PASS、`go test ./pkg/api/ -run 'Deny|Pattern|FilePath|Allow|Perm' -count=1` 结果见复跑记录（如实附于验收回报）。
- 验收结论：独立验收 **PASS**（`E:\project\exe\charger\qa-2026-12-31\qa-gap-fixes-acceptance\ticket-09.md`，含回炉问题①与 R2 复验节）；票面 Status 已回写 accepted。
- 遗留（另立票跟踪）：GB-211 显式目录路径逃逸——`Glob(pattern=** path=<workdir>)` 显式写目录本身时不命中 `deny Glob(.env)`（路径文本非 .env，按目录粒度规则聚合判不命中）；验收裁为「已知残留、后续票跟踪」，需另立票把显式目录锚点纳入缺省路径同等的从严评估。
- 已知基线失败未涉本票（本票测试面无失败）。
- 衔接提示（票 14）：本票在 `pkg/shellmatch/pattern.go` 尾部新增了三个导出函数与一个未导出方法，行号较审计基线整体后移；票 14 的 GB-306（畸形前缀 Compile 告警）改 Compile（pattern.go:36 起）时注意本票未动 Compile。`pkg/api/permission_deny.go` 文件路径块（matchDeny 尾部）已重构为 patterns 聚合先收集再判定，票 14 动 permission_filepath.go 的 `..` 折叠（matchFilePathPattern）与本票无行冲突。
