package shellmatch

import (
	"regexp"
	"strings"
)

// ReadOnlyVerdict 是 read-only 命令语义级分析（票 05，官方 permissions.md
// "Read-only commands"）的判定结论。
type ReadOnlyVerdict int

const (
	// ReadOnlyYes 无害只读形态：官方语义下免审批直通（"can run without a
	// prompt on paths in your working directories"）。
	ReadOnlyYes ReadOnlyVerdict = iota
	// ReadOnlyDangerous 白名单只读命令携带危险 flag/组合/重定向/赋值：官方
	// 语义下这些形态 prompt（"still prompt in cases such as these"）——转审批。
	ReadOnlyDangerous
	// ReadOnlyNo 白名单外命令：非只读，按工具级只读元数据处理（default 档
	// 转审批，不进本分析的直通面）。
	ReadOnlyNo
)

// maxReadOnlyCommandBytes 官方长度上限："Commands longer than 10,000 characters
// always prompt because they exceed what the analysis parses."
const maxReadOnlyCommandBytes = 10000

// readOnlyCommands 官方内置只读命令集："The set includes ls, cat, echo, pwd,
// head, tail, grep, find, wc, which, diff, stat, du, cd, and read-only forms
// of git."（find/wc/du 在官方列表里，故入集；其危险形态由危险 flag 检查拦。）
var readOnlyCommands = map[string]bool{
	"ls": true, "cat": true, "echo": true, "pwd": true, "head": true,
	"tail": true, "grep": true, "find": true, "wc": true, "which": true,
	"diff": true, "stat": true, "du": true, "cd": true, "git": true,
	"ps": true, "file": true,
}

// gitReadOnlySubcommands 是 git 的只读子命令面（官方 "read-only forms of git"）。
// 不在面内的 git 子命令按危险处理（宁严勿松）。
var gitReadOnlySubcommands = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "branch": true,
	"ls-files": true, "ls-remote": true, "rev-parse": true, "blame": true,
	"describe": true, "shortlog": true, "reflog": true,
	"help": true,
}

// ClassifyReadOnly 对整条复合命令做 read-only 语义判定。规则基准为官方
// permissions.md「Read-only commands」段：
//   - 命令 >10,000 字符恒转审批；
//   - 依赖 shell 展开判不了权的形态（命令替换/间接变量/真实文件重定向）转审批；
//   - 按段切分（官方 compound commands 语义："Every subcommand must be
//     allowed"），每段剥环境前缀与包装器后取首词归入只读命令集；
//   - 危险 flag / cd+git / cd+重定向 / PATH/IFS 写、unquoted glob 叠加写能力
//     命令等形态转审批；
//   - 任一段不在只读命令集 → 整条 ReadOnlyNo；
//   - 其余无害形态直通。
//
// 判定不足时一律 ReadOnlyDangerous（票面「宁严勿松」）。
func ClassifyReadOnly(cmd string) ReadOnlyVerdict {
	if len(cmd) > maxReadOnlyCommandBytes {
		return ReadOnlyDangerous
	}
	if cmd == "" {
		return ReadOnlyNo
	}
	// 间接执行语法在字符串层无法判权，官方 "commands the analysis can't parse"
	// 同款语义：转审批而非拒绝。
	if HasIndirectExecution(cmd) {
		return ReadOnlyDangerous
	}
	segs := SplitSegments(cmd)
	if len(segs) == 0 {
		return ReadOnlyNo
	}
	any := false
	for _, seg := range segs {
		// 官方 "Writes to special shell variables ... prompts even when the
		// rest of the command is read-only"：特殊变量赋值前缀（IFS=: read、
		// PATH=/x ls 等）恒转审批——须在环境前缀剥离前检查原文，剥后形态丢失。
		if hasSpecialVarAssignment(seg) {
			return ReadOnlyDangerous
		}
		trimmed := strings.TrimSpace(StripEnvPrefixes(seg))
		if trimmed == "" {
			continue
		}
		if IsBareAssignment(seg) {
			// 纯赋值段：官方 "Writes to special shell variables ... prompts
			// even when the rest of the command is read-only"——PATH/IFS 转审批，
			// 其余变量赋值按段内只读处理。
			if writesSpecialVar(seg) {
				return ReadOnlyDangerous
			}
			continue
		}
		verdict := classifySegment(trimmed)
		if verdict == ReadOnlyNo {
			return ReadOnlyNo
		}
		if verdict == ReadOnlyDangerous {
			return ReadOnlyDangerous
		}
		any = true
	}
	if !any {
		return ReadOnlyNo
	}
	if compoundHazards(segs) {
		return ReadOnlyDangerous
	}
	return ReadOnlyYes
}

// compoundHazards 官方 cd 组合语义：
//   - "cd with git": prompts when the cd changes into a different directory
//     （cd 切目录后跑 git，可执行该目录 hooks）；
//   - "cd with a redirect": prompts when Claude Code can't determine which
//     directory the redirect target resolves against after the cd runs；唯一
//     重定向目标是 /dev/null 的不 prompt。
func compoundHazards(segs []string) bool {
	sawNonLocalCd := false
	for _, seg := range segs {
		trimmed := strings.TrimSpace(StripEnvPrefixes(seg))
		if trimmed == "" || IsBareAssignment(seg) {
			continue
		}
		words := strings.Fields(Normalize(StripWrappers(trimmed)))
		if len(words) == 0 {
			continue
		}
		switch words[0] {
		case "cd":
			// 票 T18/#49：去掉对 ".." 的豁免——父目录更在工作目录之外，豁免与
			// 下方「宁严勿松」自述矛盾（`cd ..` 组合命令影响后续段判定）。
			// "."（当前目录）保留豁免：cd . 不切目录，无切目录副作用。
			if len(words) > 1 && words[1] != "." && !strings.HasPrefix(words[1], "-") {
				// 官方："A cd into a path inside your working directories ...
				// is also read-only"。字符串层无法判路径是否在沙箱内，一律按
				// 切目录处理（宁严勿松）。相对单级目录名（cd doc，票 19 删除
				// 此前的空 if 残留分支）同样视为切目录——但 ls 等只读命令组合
				// 不触发，只有 git/重定向组合触发。
				sawNonLocalCd = true
			}
		case "git":
			if sawNonLocalCd {
				return true
			}
		}
		if sawNonLocalCd && HasIndirectExecution(trimmed) {
			return true
		}
		// cd 后接真实文件重定向：目标解析目录不确定 → 转审批（/dev/null 除外，
		// HasIndirectExecution 已放行 /dev/null 与 fd 目标）。
		if sawNonLocalCd && hasFileRedirect(trimmed) {
			return true
		}
	}
	return false
}

// hasFileRedirect 报告段内是否存在目标为真实文件的重定向（> 或 >>）。
func hasFileRedirect(seg string) bool {
	for i := 0; i < len(seg); i++ {
		if seg[i] == '>' && !redirectTargetDrains(seg, i) {
			return true
		}
	}
	return false
}

// classifySegment 判定单个命令段。前置：段已剥环境前缀且非纯赋值。
func classifySegment(seg string) ReadOnlyVerdict {
	words := strings.Fields(Normalize(StripWrappers(seg)))
	if len(words) == 0 {
		return ReadOnlyNo
	}
	name := strings.ToLower(words[0])
	// 官方 "Writes to special shell variables ... prompts even when the rest
	// of the command is read-only"：特殊变量赋值前缀（IFS=: read 等）恒转审批，
	// 无论目标命令是否在只读集。
	if hasSpecialVarAssignment(seg) {
		return ReadOnlyDangerous
	}
	// PATH=/x ls 形态：StripEnvPrefixes 已剥掉段首赋值，但内联的 $PATH 引用
	// 已被 HasIndirectExecution（段级由 ClassifyReadOnly 整条检查）拦下。
	if !readOnlyCommands[name] {
		// PATH/IFS 写特判：export PATH=... 的段首词是 export。
		if name == "export" && writesSpecialVar(seg) {
			return ReadOnlyDangerous
		}
		if name == "for" || name == "unset" {
			// 官方 "sets, unsets, or loops over certain special shell variables"。
			// 循环/unset 判定不足，宁严勿松转审批。
			return ReadOnlyDangerous
		}
		return ReadOnlyNo
	}
	if name == "cd" {
		// cd 本身只读（工作目录内）；其与 git / 重定向的组合在复合命令级
		// 检查（见 compoundHazards）。
		return ReadOnlyYes
	}
	if name == "git" {
		if len(words) < 2 {
			return ReadOnlyDangerous
		}
		if !gitReadOnlySubcommands[strings.ToLower(words[1])] {
			// 票 07 / GB-208：`git config` 可写 .git/config、~/.gitconfig（如
			// `git config core.fsmonitor <命令>` 借 fsmonitor 钩子写盘+执行），
			// 不入无条件只读面；仅无 value 的查询形态（--get/--get-all/
			// --get-regexp/--list 等只读 flag）直通，带 value/unset 转审批。
			if strings.EqualFold(words[1], "config") && isGitConfigQuery(words[2:]) {
				return ReadOnlyYes
			}
			if strings.EqualFold(words[1], "remote") && isGitRemoteReadOnly(words[2:]) {
				return ReadOnlyYes
			}
			return ReadOnlyDangerous
		}
		// git -C other status：切仓执行，官方 "git in another repository" prompt。
		for _, w := range words[1:] {
			if w == "-C" {
				return ReadOnlyDangerous
			}
		}
	}
	if dangerousFlag(name, words[1:]) {
		return ReadOnlyDangerous
	}
	if hasWriteCapableGlob(name, seg, words) {
		return ReadOnlyDangerous
	}
	return ReadOnlyYes
}

// isGitConfigQuery 报告 git config 的参数是否全为只读查询形态：查询 flag
//（--get/--get-all/--get-regexp/--list/--show-origin 等展示类）或裸 key
//（不含 value 的位置参数至多一个，且不得是 --unset/--set 等 flag）。有 value
// 或写 flag → 非查询。
func isGitConfigQuery(args []string) bool {
	// 位置参数（key/value）：key 之外再多一个即 value，写形态。
	positionals := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			switch strings.ToLower(strings.TrimLeft(a, "-")) {
			case "get", "get-all", "get-regexp", "list", "show-origin", "show-scope", "show-names", "null", "z", "includes", "no-includes", "default", "url", "type", "name-only":
				continue
			default:
				return false // --unset/--file/--edit/--set 等
			}
		}
		positionals++
		if positionals > 1 {
			return false
		}
	}
	return true
}

// isGitRemoteReadOnly 报告 git remote 的参数是否为纯读形态（票 10）：
// 裸列（无参数）、-v/--verbose、get-url（携带 --all/--push 等展示 flag）。
// add/rename/remove/set-url/prune/update 等写形态及未知 flag 一律 false
// （逐形态枚举放行，宁严勿松——remote 子命令名不等于整个命令面只读）。
func isGitRemoteReadOnly(args []string) bool {
	if len(args) == 0 {
		return true // git remote 裸列为只读
	}
	switch strings.ToLower(args[0]) {
	case "-v", "--verbose":
		// -v 后不得再带位置参数（add/set-url 等写在 remote 子命令位）。
		return len(args) == 1
	case "get-url":
		// 位置参数：get-url 只接受 remote 名一个（多出即非 get-url 形态，
		// 宁严勿松）；--all/--push 为展示 flag，不计入位置参数。
		positionals := 0
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				switch strings.ToLower(strings.TrimLeft(a, "-")) {
				case "all", "push":
					continue
				default:
					return false
				}
			}
			positionals++
			if positionals > 1 {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// dangerousFlag 按官方逐条清单检查只读命令的危险 flag。
func dangerousFlag(name string, args []string) bool {
	switch name {
	case "find":
		for _, a := range args {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
				return true
			}
		}
	case "ps":
		// 官方：ps auxe / ps aux -e 打印进程环境变量（e 选项）。连写形态查
		// 非 flag 项内的 e；虚线形态只认独立 -e/-E（官方示例形态）。
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				if a == "-e" || a == "-E" {
					return true
				}
				continue
			}
			for _, ch := range a {
				if ch == 'e' || ch == 'E' {
					return true
				}
			}
		}
	case "which":
		for _, a := range args {
			if strings.HasPrefix(a, "-") && a != "-a" {
				return true
			}
		}
	case "file":
		for _, a := range args {
			if a == "-m" || a == "--magic-file" || a == "-f" || a == "--files-from" {
				return true
			}
		}
	}
	return false
}

// hasWriteCapableGlob 官方："commands with write-capable or exec-capable flags,
// such as find, sort, sed, and git, prompt when an unquoted glob is present"。
// ls/head 的 glob 不在此列（不误伤）。本实现覆盖 find/git（sort/sed 不在只读集，
// 走 ReadOnlyNo）。
func hasWriteCapableGlob(name, seg string, words []string) bool {
	if name != "find" && name != "git" {
		return false
	}
	// 引号内 glob 不算：以引号外扫描判定。
	var quote byte
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case quote == '"' && c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '*':
			return true
		}
	}
	return false
}

// hasSpecialVarAssignment 报告段首是否存在 VAR=value 赋值前缀且 VAR 是特殊变量。
// 段已剥环境前缀后 words[0] 不再是赋值，须用剥离前的原文检查——但段首若有
// 普通赋值，StripEnvPrefixes 会全部剥掉，故对剥离前原文做一次正则前缀检查。
var specialVarAssignRe = regexp.MustCompile(`(?i)^(?:export\s+)?(PATH|IFS|SHELL|LD_PRELOAD|ENV|BASH_ENV)=`)

func hasSpecialVarAssignment(seg string) bool {
	return specialVarAssignRe.MatchString(strings.TrimLeft(seg, " \t"))
}

// writesSpecialVar 检查赋值目标是否为官方点名的特殊 shell 变量（PATH/IFS 等
// 影响执行面的变量）。
func writesSpecialVar(seg string) bool {
	s := strings.TrimSpace(StripEnvPrefixes(seg))
	if i := strings.IndexByte(s, '='); i > 0 {
		name := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(s[:i], "export ")))
		switch name {
		case "PATH", "IFS", "SHELL", "LD_PRELOAD", "ENV", "BASH_ENV":
			return true
		}
	}
	return false
}
