package api

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
)

// denyKind 枚举 permissions.deny 规则的四种形态。
type denyKind int

const (
	denyBare     denyKind = iota // "Bash"：整个工具拒绝
	denyPrefix                   // "Bash(ssh:*)"：命令前缀匹配
	denyExact                    // "Bash(docker ps)"：整条命令精确匹配（空白归一化后）
	denyWildcard                 // "Bash(docker * ps)"：* 为通配段
	denyDomain                   // "WebFetch(example.com)"：URL host 匹配（支持 *.example.com 通配）
	denyFilePath                 // "Read(.env)"：文件路径模式匹配（票 03，支持 ! 否定/~/**）
	denyMCPParam                 // "mcp__s__t(param:pattern)"：MCP 工具参数匹配（票 04）
)

// denyRule 是一条已编译的 deny 规则。selector 规则对 bash（匹配 params["command"]）、
// powershell（票 08，匹配 params["command"]，同一 shellmatch 语义）、
// webfetch（匹配 params["url"] host）与文件路径工具（票 03，匹配路径参数）生效，
// 其余工具仅支持裸工具名规则。
// 段切分/前缀剥离/通配编译等 shell 语义委托给 pkg/shellmatch（与 bash
// 命令白名单共用同一实现，避免两套匹配器语义漂移）。
type denyRule struct {
	raw      string
	tool     string // canonical（小写）工具名
	kind     denyKind
	pattern  shellmatch.Pattern
	filePath filePathPattern // 票 03：kind=denyFilePath 时有效
	// mcpParam/mcpValue：kind=denyMCPParam 时有效（票 04）。mcpValue 经
	// shellmatch.Compile 编译，支持官方通配语义（* 跨词通配与尾通配零或多参）。
	mcpParam string
	mcpValue shellmatch.Pattern
}

// compileDenyRules 把 deny 规则字符串编译为可匹配形式，返回无法执行的规则
// 清单（非 bash/powershell 工具的 selector 规则，以及语法畸形项）供调用方
// 告警——静默忽略会制造"已配置=已防护"的假象。
func compileDenyRules(rules []string) (compiled []denyRule, unenforceable []string) {
	for _, raw := range rules {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		open := strings.IndexRune(rule, '(')
		if open < 0 {
			compiled = append(compiled, denyRule{raw: rule, tool: canonicalToolName(rule), kind: denyBare})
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
		if tool == "bash" || tool == "powershell" {
			pattern := shellmatch.Compile(target)
			// 票 14 / GB-307：畸形前缀（引号内前缀等）编译产物永不匹配——
			// 静默失效会制造「已配置=已防护」假象，归 unenforceable 告警。
			if !pattern.Enforceable() {
				unenforceable = append(unenforceable, rule)
				continue
			}
			compiled = append(compiled, denyRule{raw: rule, tool: tool, kind: denyKindFor(target), pattern: pattern})
			continue
		}
		// webfetch selector 规则：target 为域名/域名通配（* 段或后缀通配），
		// 匹配 params["url"] 的 host。文件路径工具（票 03）的 target 为路径
		// 模式（! 否定 / ~ 展开 / ** glob）。其余工具的 selector 规则仍不可执行。
		if tool == "webfetch" && webFetchDenyTargetValid(target) {
			compiled = append(compiled, denyRule{raw: rule, tool: tool, kind: denyDomain})
			continue
		}
		if isFilePathTool(tool) {
			pattern, negate, ok := parseFilePathPattern(target)
			if !ok {
				unenforceable = append(unenforceable, rule)
				continue
			}
			compiled = append(compiled, denyRule{raw: rule, tool: tool, kind: denyFilePath, filePath: filePathPattern{pattern: pattern, negate: negate}})
			continue
		}
		// MCP 参数级 selector（票 04）：target 为 "param:pattern"。工具名是
		// mcp__<server>__<tool> 注册面全名（canonical 小写），参数匹配按标量
		// 精确/通配（shellmatch 语义）评估。限 mcp__ 前缀：webfetch URL 形态
		// 误配置（WebFetch(https://...)）的 target 同样含冒号，不限前缀会被
		// 静默编译成恒不匹配的参数规则（既有告警语义被吞，安全假象）。
		if strings.HasPrefix(tool, "mcp__") {
			if param, value, ok := parseMCPParamTarget(target); ok {
				compiled = append(compiled, denyRule{raw: rule, tool: tool, kind: denyMCPParam, mcpParam: param, mcpValue: shellmatch.Compile(value)})
				continue
			}
			unenforceable = append(unenforceable, rule)
			continue
		}
		unenforceable = append(unenforceable, rule)
	}
	return compiled, unenforceable
}

// parseMCPParamTarget 解析 MCP 参数级规则 target："param:pattern"。首个冒号
// 分割（pattern 可含冒号，如 URI "mem://x"）。param 非空即合法；pattern 为空
// 归畸形（配置了恒不匹配的规则只会制造"已配置=已防护"假象，宁告警）。
func parseMCPParamTarget(target string) (param, value string, ok bool) {
	idx := strings.IndexRune(target, ':')
	if idx <= 0 || idx == len(target)-1 {
		return "", "", false
	}
	param = strings.TrimSpace(target[:idx])
	value = strings.TrimSpace(target[idx+1:])
	if param == "" || value == "" {
		return "", "", false
	}
	return param, value, true
}

// mcpParamMatches 评估 MCP 工具参数是否命中参数级规则：标量（字符串/数字/
// 布尔）字符串化后过 shellmatch 段匹配（精确 / * 通配 / 尾通配零或多参，官方
// 通配语义裁剪落表）。
// 票 01（GB-101）：strict（deny 路径）对「不可判定」形态从严——参数缺失、
// 复合参数（对象/数组）一律视为命中（宁严勿漏）；否则 mcp__s__t(cmd:rm *)
// 可被缺省 cmd 或对象/数组形态逃逸。allow 路径 strict=false：不可判定形态
// 不命中即走审批（allow 宁缺勿滥，不命中 ≠ 放行）。
func mcpParamMatches(params map[string]any, param string, pattern shellmatch.Pattern, strict bool) bool {
	raw, ok := params[param]
	if !ok || raw == nil {
		return strict
	}
	var s string
	switch v := raw.(type) {
	case string:
		s = v
	case float64:
		if v == float64(int64(v)) {
			s = fmt.Sprintf("%d", int64(v))
		} else {
			s = fmt.Sprintf("%v", v)
		}
	case bool, int, int64, float32:
		s = fmt.Sprintf("%v", v)
	default:
		return strict
	}
	if strings.TrimSpace(s) == "" {
		return strict
	}
	// 票 09（GB-202）/ 回炉 R2：仅 strict=true（deny）走 MatchSegmentDeny
	// 剥引号二遍匹配；strict=false（allow，permission_allow.go 调用）保持
	// MatchSegment 原语义不剥引号——allow 剥引号会放宽自动放行面，与票 01
	// 「allow 不可判定形态不命中→走审批」的从严口径冲突。
	if strict {
		return pattern.MatchSegmentDeny(s)
	}
	return pattern.MatchSegment(s)
}

// webFetchDenyTargetValid 校验 webfetch deny target 是域名形态：允许精确域
// （example.com）与通配（*.example.com、example.* 后缀通配），拒绝空段与
// 协议前缀（规则写 URL 全文是常见误用，宁可告警不静默放行）。
func webFetchDenyTargetValid(target string) bool {
	if target == "" || strings.Contains(target, "://") {
		return false
	}
	for _, seg := range strings.Split(strings.ToLower(target), ".") {
		if seg == "" {
			return false
		}
	}
	return true
}

// webFetchHostMatches 判断 URL host 是否命中域名 deny 规则：支持精确、
// *.suffix 与 suffix.* 通配，均按后缀语义对齐 sandbox.DomainAllowList。
func webFetchHostMatches(host, target string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	target = strings.ToLower(strings.TrimSpace(target))
	if host == "" || target == "" {
		return false
	}
	switch {
	case strings.HasPrefix(target, "*."):
		return strings.HasSuffix(host, "."+strings.TrimPrefix(target, "*."))
	case strings.HasSuffix(target, ".*"):
		prefix := strings.TrimSuffix(target, ".*")
		return host == prefix || strings.HasPrefix(host, prefix+".")
	default:
		return host == target || strings.HasSuffix(host, "."+target)
	}
}

func denyKindFor(target string) denyKind {
	switch {
	case strings.HasSuffix(target, ":*"):
		return denyPrefix
	case strings.ContainsRune(target, '*'):
		return denyWildcard
	default:
		return denyExact
	}
}

// matchDeny 返回命中的规则原文。命中即拒：deny 是安全边界，宁可多拒。
// deny 语义 = 任一段命中即整体拒绝（bashSegmentMatches）；文件路径规则（票 03）
// 为同工具全部模式聚合评估（否定挖除命中）。
func matchDeny(rules []denyRule, toolName string, params map[string]any, workdir string) (string, bool) {
	if len(rules) == 0 {
		return "", false
	}
	canon := canonicalToolName(toolName)
	if canon == "" {
		return "", false
	}
	// 票 08 / GB-204：powershell 调用同时消费 bash 工具的 selector 规则——
	// 规则面按 "Bash(curl:*)" 书写是用户对「命令行出网」的意图约束，PS 是
	// 第二个命令行执行体，不得因规则写了 Bash 而逃逸。裸 Bash 规则不外推
	// （整个 bash 工具被拒 ≠ powershell 被拒，PS 有独立工具名可单独 deny）。
	powershellInheritsBash := canon == "powershell"
	for _, rule := range rules {
		if rule.tool != canon && !(powershellInheritsBash && rule.tool == "bash" && rule.kind != denyBare) {
			continue
		}
		if rule.kind == denyBare {
			if rule.tool == canon {
				return rule.raw, true
			}
			continue
		}
		// webfetch 域名规则匹配 params["url"] 的 host；取不到 host 时不匹配
		// （工具侧对非法 URL 自行报错）。
		if canon == "webfetch" && rule.kind == denyDomain {
			rawURL, _ := params["url"].(string)
			u, err := url.Parse(strings.TrimSpace(rawURL))
			if err != nil || u == nil || u.Hostname() == "" {
				continue
			}
			if webFetchHostMatches(u.Hostname(), denySelectorTarget(rule.raw)) {
				return rule.raw, true
			}
			continue
		}
		// selector 规则对 bash 与 powershell 生效（票 08 / GB-204）：PS 脚本
		// 是整段物化执行的命令文本，段切分/间接执行判定与 bash 同一语义
		// （shellmatch.SplitSegments 对 ; | && \n 均切，PS 脚本同样适用）；
		// 命令取不到时按不匹配处理。
		if (canon == "bash" || canon == "powershell") && (rule.tool == canon || rule.tool == "bash") {
			cmd, _ := params["command"].(string)
			if cmd == "" {
				continue
			}
			if bashSegmentMatches(cmd, rule) {
				return rule.raw, true
			}
		}
		// MCP 参数级规则（票 04）：命中参数即拒并带规则原文。strict=true（票 01
		// GB-101）：缺参/复合参数不可判定即命中，deny 宁严勿漏。
		if rule.kind == denyMCPParam && mcpParamMatches(params, rule.mcpParam, rule.mcpValue, true) {
			return rule.raw, true
		}
	}
	// 文件路径规则（票 03）：同工具全部模式聚合评估，任一正模式命中且未被
	// 否定挖除即拒（deny 是安全边界，宁可多拒）。
	// 票 09（GB-211）：path/file_path 参数缺省时工具实际扫全 workdir（Glob/
	// Grep 缺省根目录）——取不到路径即不匹配会制造静默缺口，凡存在该工具的
	// 正模式（非否定）规则且调用方提供了 workdir 锚点，从严命中。
	if _, ok := filePathTools[canon]; ok {
		path := fileToolCallPath(canon, params)
		var patterns []filePathPattern
		hasPositive := false
		for _, rule := range rules {
			if rule.tool == canon && rule.kind == denyFilePath {
				patterns = append(patterns, rule.filePath)
				if !rule.filePath.negate {
					hasPositive = true
				}
			}
		}
		// 票 05（GB-211）：显式 path 解析为受管 workdir 本身时，工具实际枚举
		// 的就是 workdir（等价缺省不传 path），按缺省路径口径从严评估，关闭
		// 「显式目录锚点」对缺省从严语义的等价逃逸。比较大小写不敏感（宁多拒）。
		pathAtWorkdir := path != "" && workdir != "" &&
			strings.EqualFold(filepath.ToSlash(filepath.Clean(path)), filepath.ToSlash(filepath.Clean(workdir)))
		if len(patterns) > 0 {
			switch {
			case path == "":
				if hasPositive && workdir != "" {
					for _, rule := range rules {
						if rule.tool == canon && rule.kind == denyFilePath && !rule.filePath.negate {
							return rule.raw, true
						}
					}
				}
			case pathAtWorkdir:
				if hasPositive {
					for _, rule := range rules {
						if rule.tool == canon && rule.kind == denyFilePath && !rule.filePath.negate {
							return rule.raw, true
						}
					}
				}
			default:
				if filePathMatchesRules(workdir, patterns, path) {
					for _, rule := range rules {
						if rule.tool == canon && rule.kind == denyFilePath {
							return rule.raw, true
						}
					}
				}
			}
		}
	}
	return "", false
}

// bashSegmentMatches 把命令按顶层分隔符切段后逐段匹配，任一段命中即真。
// 复合命令（echo a && ssh b）的 deny 语义是"任一段命中就整体拒绝"。
// 段内含引号外的命令替换/进程替换时（$(..)/`..`/<(..)），该段恒视为命中——
// 真实执行体要到 bash 展开后才确定，deny 是安全边界，宁可多拒。
// 票 09（GB-201）：xargs 中转（`printf '%s ' curl | xargs http://x`，执行体
// 落在参数位置，段匹配够不着）与 sh/bash -c 承接段（脚本内容是不可判权的
// 任意命令串）同样从严命中——选型为命中而非告警，见票 09「要做的事①」。
// 票 09（GB-202）：普通失配段经 deny 专用入口 MatchSegmentDeny 剥成对引号
// 后二遍匹配（MatchSegment 原语义不变，allow 白名单等其余调用方不受影响），
// 关闭 `e""val` 拆词逃逸。
func bashSegmentMatches(cmd string, rule denyRule) bool {
	if shellmatch.HasXargsRelay(cmd) || shellmatch.HasShellRelay(cmd) {
		return true
	}
	for _, seg := range shellmatch.SplitSegments(cmd) {
		if shellmatch.HasIndirectExecution(seg) {
			return true
		}
		if rule.pattern.MatchSegmentDeny(seg) {
			return true
		}
	}
	return false
}
