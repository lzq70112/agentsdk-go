package api

import (
	"net/url"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
)

// allowKind 枚举 permissions.allow / 会话 allowRules 规则的四种形态，与
// denyKind 同构（复用 compileDenyRules 的解析口径做反向判定：命中 = 免审批
// 放行而非拒绝）。
type allowKind int

const (
	allowBare     allowKind = iota // "Bash"：整个工具放行
	allowPrefix                    // "Bash(git:*)"：命令前缀匹配
	allowExact                     // "Bash(docker ps)"：整条命令精确匹配（空白归一化后）
	allowWildcard                  // "Bash(docker * ps)"：* 为通配段
	allowDomain                    // "WebFetch(example.com)"：URL host 匹配（支持 *.example.com）
	allowFilePath                  // "Edit(src/**)"：文件路径模式匹配（票 03，支持 ! 否定/~/**）
	allowMCPParam                  // "mcp__s__t(param:pattern)"：MCP 工具参数匹配（票 04）
)

// allowRule 是一条已编译的 allow 规则。解析口径与 deny 引擎一致（裸工具名 /
// bash+webfetch+文件路径 selector；其他工具的 selector 规则归 unenforceable 告
// 警），段匹配复用 pkg/shellmatch（与沙箱白名单同一实现）。
type allowRule struct {
	raw      string
	tool     string // canonical（小写）工具名
	kind     allowKind
	pattern  shellmatch.Pattern
	filePath filePathPattern // 票 03：kind=allowFilePath 时有效
	mcpParam string          // 票 04：kind=allowMCPParam 时有效
	mcpValue shellmatch.Pattern
}

// compileAllowRules 把 allow 规则字符串编译为可匹配形式，返回无法执行的规则
// 清单供调用方告警（口径同 compileDenyRules：静默忽略会制造"已配置=已放行"
// 假象）。
func compileAllowRules(rules []string) (compiled []allowRule, unenforceable []string) {
	for _, raw := range rules {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		open := strings.IndexRune(rule, '(')
		if open < 0 {
			compiled = append(compiled, allowRule{raw: rule, tool: canonicalToolName(rule), kind: allowBare})
			continue
		}
		if !strings.HasSuffix(rule, ")") || strings.Count(rule, "(") != 1 || strings.Count(rule, ")") != 1 {
			unenforceable = append(unenforceable, rule)
			continue
		}
		tool := canonicalToolName(rule[:open])
		target := strings.TrimSpace(rule[open+1 : len(rule)-1])
		if tool == "" || target == "" {
			unenforceable = append(unenforceable, rule)
			continue
		}
		if tool == "bash" {
			pattern := shellmatch.Compile(target)
			// 票 14 / GB-307：畸形前缀（引号内前缀等）编译产物永不匹配——
			// 静默失效会制造「已配置=已放行」假象，归 unenforceable 告警。
			if !pattern.Enforceable() {
				unenforceable = append(unenforceable, rule)
				continue
			}
			compiled = append(compiled, allowRule{raw: rule, tool: tool, kind: allowKindFor(target), pattern: pattern})
			continue
		}
		if tool == "webfetch" && webFetchDenyTargetValid(target) {
			compiled = append(compiled, allowRule{raw: rule, tool: tool, kind: allowDomain})
			continue
		}
		// 文件路径 selector（票 03）：Read/Edit/Glob/Grep 等 file-path 工具的
		// target 为路径模式（! 否定 / ~ 展开 / ** glob）。解析失败仍归
		// unenforceable 告警。
		if isFilePathTool(tool) {
			pattern, negate, ok := parseFilePathPattern(target)
			if !ok {
				unenforceable = append(unenforceable, rule)
				continue
			}
			compiled = append(compiled, allowRule{raw: rule, tool: tool, kind: allowFilePath, filePath: filePathPattern{pattern: pattern, negate: negate}})
			continue
		}
		// MCP 参数级 selector（票 04）：解析口径与 deny 一致（限 mcp__ 前缀，
		// 避免吞掉其他工具含冒号 target 的既有 unenforceable 告警）。
		if strings.HasPrefix(tool, "mcp__") {
			if param, value, ok := parseMCPParamTarget(target); ok {
				compiled = append(compiled, allowRule{raw: rule, tool: tool, kind: allowMCPParam, mcpParam: param, mcpValue: shellmatch.Compile(value)})
				continue
			}
			unenforceable = append(unenforceable, rule)
			continue
		}
		unenforceable = append(unenforceable, rule)
	}
	return compiled, unenforceable
}

func allowKindFor(target string) allowKind {
	switch {
	case strings.HasSuffix(target, ":*"):
		return allowPrefix
	case strings.ContainsRune(target, '*'):
		return allowWildcard
	default:
		return allowExact
	}
}

// denySelectorTarget 从规则原文提取 selector target（deny 与 allow 规则原文
// 形态一致："Tool(target)"），webfetch 域名匹配复用 deny 的目标提取。
func allowSelectorTarget(raw string) string {
	return denySelectorTarget(raw)
}

// matchAllow 返回命中的规则原文。语义与 deny 反向（spec 决策 3/20）：
//   - 裸工具名规则：命中即放行该工具全部调用；
//   - bash selector 规则：整条命令**所有段**命中才放行（deny 是任一段命中即
//     拒——"echo ok && curl evil" 不能借 echo 命中 allow 逃逸审批）；复用
//     shellmatch.Pattern.MatchCommandAll（与沙箱白名单同一全段语义）；
//   - webfetch 域名规则：URL host 命中即放行；
//   - 文件路径规则（票 03）：同工具的全部路径模式聚合评估（否定挖除命中），
//     相对模式锚定 workdir（= 沙箱根）。
//
// 票 32 / GAP #84：返回值不再只是「第一条命中规则」——多个 allow 规则同时
// 命中时以 " | " 连接全部命中规则原文返回，审计日志（runtime_tool_executor
// 的 allow audit printf）因此列出完整命中面，消除「只记第一条」的歧义。
// 命中判定本身不变（任一规则命中即放行）。
//
// 票 32 / GAP #84：powershell 调用继承 bash 工具的 selector 规则（与 deny 侧
// permission_deny.go matchDeny 的 powershellInheritsBash 对称——规则面按
// "Bash(curl:*)" 书写是用户对「命令行出网」的意图约束，PS 是第二个命令行执行
// 体，allow 免审批放行面不得因规则写了 Bash 而把 PS 排除在外）。裸 Bash 规则
// 不外推（整个 bash 工具放行 ≠ powershell 放行，PS 有独立工具名可单独 allow）。
// deny 侧为拒绝面（宁多拒），allow 侧为授权面：PS 继承 bash selector 意味着
// bash 命令的 allow 白名单同样约束 PS 调用——PS 调用必须整条命中白名单才免
// 审批，否则走审批，语义从严不放宽。
func matchAllow(rules []allowRule, toolName string, params map[string]any, workdir string) (string, bool) {
	if len(rules) == 0 {
		return "", false
	}
	canon := canonicalToolName(toolName)
	if canon == "" {
		return "", false
	}
	powershellInheritsBash := canon == "powershell"
	var hits []string
	for _, rule := range rules {
		if rule.tool != canon && !(powershellInheritsBash && rule.tool == "bash" && rule.kind != allowBare) {
			continue
		}
		if rule.kind == allowBare {
			if rule.tool == canon {
				hits = append(hits, rule.raw)
			}
			continue
		}
		if canon == "webfetch" && rule.kind == allowDomain {
			rawURL, _ := params["url"].(string)
			u, err := url.Parse(strings.TrimSpace(rawURL))
			if err != nil || u == nil || u.Hostname() == "" {
				continue
			}
			if webFetchHostMatches(u.Hostname(), allowSelectorTarget(rule.raw)) {
				hits = append(hits, rule.raw)
			}
			continue
		}
		// selector 规则只对 bash 与 powershell（票 32 / GAP #84 继承）生效；
		// 命令取不到时按不匹配处理（仍走审批）。
		if (canon == "bash" || canon == "powershell") && (rule.tool == canon || rule.tool == "bash") {
			cmd, _ := params["command"].(string)
			if cmd == "" {
				continue
			}
			if rule.pattern.MatchCommandAll(cmd) {
				hits = append(hits, rule.raw)
			}
		}
		// MCP 参数级规则（票 04）：命中参数即放行。strict=false（票 01 GB-101
		// 口径对齐）：缺参/复合参数不命中 → 不自动放行，走审批。
		if rule.kind == allowMCPParam && mcpParamMatches(params, rule.mcpParam, rule.mcpValue, false) {
			hits = append(hits, rule.raw)
		}
	}
	// 文件路径规则（票 03）：同工具全部模式聚合评估（否定挖除命中），命中
	// 返回规则原文。deny 优先级不变——matchDeny 在 executor 中先于本函数评估。
	// 票 04 #15：对齐 deny 缺省从严口径（permission_deny.go path=="" 分支）——
	// path 缺省时工具实际扫全 workdir（Glob/Grep 缺省根目录、view_image 只能
	// 逐文件），allow 是免审批放行的授权面，缺省路径不自动放行（= 转审批，
	// 与 deny 单独存在时行为一致）；显式 path 按模式匹配评估。
	if _, ok := filePathTools[canon]; ok {
		path := fileToolCallPath(canon, params)
		var patterns []filePathPattern
		for _, rule := range rules {
			if rule.tool == canon && rule.kind == allowFilePath {
				patterns = append(patterns, rule.filePath)
			}
		}
		if len(patterns) > 0 && path != "" && filePathMatchesRules(workdir, patterns, path) {
			for _, rule := range rules {
				if rule.tool == canon && rule.kind == allowFilePath {
					hits = append(hits, rule.raw)
				}
			}
		}
	}
	if len(hits) == 0 {
		return "", false
	}
	// 票 32 / GAP #84：全部命中规则以 " | " 连接返回，审计日志列出完整命中面。
	return strings.Join(hits, " | "), true
}
