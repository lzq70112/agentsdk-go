// Package guard 提供权限模式之上的安全兜底检测（票 04，对齐官方
// permission-modes.md 的 critical-path rm 检查与 protected paths）：
//
//   - Critical paths：rm/rmdir 目标落在根/家目录/盘根/工作目录及父链/
//     additionalDirectories 等关键位置时，任何权限模式（含
//     bypassPermissions）转审批——allow rule 与 PreToolUse hook 均不可豁免
//     （safety check 先于 allow 求值）。
//   - Protected paths：写 settings/shell rc 等权限与配置面文件，任何模式下
//     转审批，permissions.allow 不预批。
//
// 检测发生在命令文本层（与 pkg/shellmatch 同一边界）：依赖 shell 展开才能
// 确定目标的形态（$VAR、$(...)、`...`）按 critical 处理（宁严勿松）。
package guard

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
)

// protectedRelPaths 是受保护文件相对路径清单（项目内，相对工作目录判定）。
// 口径为「官方 permission-modes.md 受保护全集 ∪ 本仓可能存在的面」，宁严
// 勿松（票 02 对齐扩容）。目录型条目（前缀以 / 结尾）按目录前缀整树保护。
var protectedRelPaths = []string{
	// .claude/ 目录族：settings、agents、commands、skills、CLAUDE.md 等配置
	// 与扩展定义面。整目录前缀保护（commands 子树的写入摩擦见 guard_test.go
	// TestProtectedExpansion 注释——写仍需审批，读/加载不受影响）。
	".claude/",
	// .agents/ 目录族：本仓自创对应面（官方没有），settings/agents/commands/
	// skills 等配置与扩展定义面 + history 会话历史整树保护；唯一例外是
	// .agents/tmp 草稿子树 carve-out（isProtectedPath 的 agentsTmpCarveOut，
	// 票 H：临时草稿目录是工作流高频写入面，拦截摩擦大于保护价值）。
	".agents/",
	// 环境变量/凭据面。
	".env",
	".netrc",
	".aws/credentials",
	".ssh/config",
	// CI 配置面。
	".github/",
	".gitlab-ci.yml",
	// git 内部面：.git 整树保护（config/HEAD/refs 等均为仓库完整性面；
	// rm -rf .git 亦由此命中）。
	".git/",
	// shell rc / git 全局配置。
	".gitconfig",
	".bashrc",
	".bash_profile",
	".zshrc",
	".profile",
}

// Guard 是 critical-path / protected-path 检测器。构造后不可变。
type Guard struct {
	workdir    string   // 已 Clean 的工作目录（sandbox root）
	additional []string // additionalDirectories（已 Abs+Clean）
	home       string   // 家目录（取不到为空串，跳过家目录判定）
}

// New 构造检测器。workdir 为空时跳过工作目录相关判定。
func New(workdir string, additionalDirs []string) *Guard {
	g := &Guard{}
	if w := strings.TrimSpace(workdir); w != "" {
		if abs, err := filepath.Abs(w); err == nil {
			g.workdir = filepath.Clean(abs)
		} else {
			g.workdir = filepath.Clean(w)
		}
	}
	seen := map[string]struct{}{}
	for _, dir := range additionalDirs {
		clean := strings.TrimSpace(dir)
		if clean == "" {
			continue
		}
		if abs, err := filepath.Abs(clean); err == nil {
			clean = abs
		}
		clean = filepath.Clean(clean)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		g.additional = append(g.additional, clean)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		g.home = filepath.Clean(home)
	}
	return g
}

// Evaluate 判定一次工具调用是否命中安全兜底。返回命中的类别说明（供审批
// reason/拒绝文案）与是否命中。toolName 按 canonical（小写）比较。
func (g *Guard) Evaluate(toolName string, params map[string]any) (string, bool) {
	canon := strings.ToLower(strings.TrimSpace(toolName))
	// 票 08 / GB-204：powershell 与 bash 同一面——整段脚本文本按同一
	// critical/protected 检测口径判定（PS 脚本的 rm/重定向/写命令族语义
	// 与 bash 等价，guard 不覆盖即保护面自相矛盾）。
	if canon != "bash" && canon != "powershell" {
		switch canon {
		case "write", "edit", "notebookedit":
			// 票 T03/#4：notebookedit 的真实键为 notebook_path（官方 Required），
			// 键回落链补齐 file_path → path → notebook_path，三键皆空不误拦。
			path, _ := params["file_path"].(string)
			if path == "" {
				path, _ = params["path"].(string)
			}
			if path == "" {
				path, _ = params["notebook_path"].(string)
			}
			if path != "" && g.isProtectedPath(path) {
				return "写类工具落保护文件 " + path, true
			}
		}
		return "", false
	}
	cmd, _ := params["command"].(string)
	if cmd == "" {
		return "", false
	}
	// critical-path rm 先判；delete-family（find -delete / git clean -f）
	// 兜底次判；重定向写保护文件最后判。
	if reason, hit := g.IsCriticalRemoval(cmd); hit {
		return reason, true
	}
	if reason, hit := g.IsCriticalDeletion(cmd); hit {
		return reason, true
	}
	// 票 07 / GB-203：重定向检测收集段内全部目标逐一判定，不再命中即 return。
	for _, target := range redirectTargets(cmd) {
		if g.isProtectedPath(target) {
			return "bash 重定向写保护文件 " + target, true
		}
	}
	// 票 07 / GB-209：写命令族（tee/cp/mv/ln/sed -i/chmod）落保护路径兜底
	// 拦截——rm 拦、tee 不拦即保护面自相矛盾。
	for _, seg := range shellmatch.SplitSegments(cmd) {
		if reason, hit := g.segmentWriterTarget(seg); hit {
			return reason, true
		}
		// 票 T03/#3：PowerShell 删除族映射进既有删除判定链——Remove-Item/
		// del/rd 等按 rm 同罪处理（写/删不论 shell 方言走同一审批面）。
		if reason, hit := g.psDeleteTargets(seg); hit {
			return reason, true
		}
	}
	return "", false
}

// IsCriticalRemoval 判定命令是否包含落在 critical 路径上的 rm/rmdir 目标。
// 逐段（shellmatch.SplitSegments）检测：复合命令任一段命中即命中；子壳
// (rm -rf ~)、命令替换 $(rm -rf ~)、inline script bash -c 'rm -rf ~' 都以
// 段内子串形态被捕获。变量目标（$VAR、$(...)、`...`）按 critical 处理。
func (g *Guard) IsCriticalRemoval(cmd string) (string, bool) {
	for _, seg := range shellmatch.SplitSegments(cmd) {
		if reason, hit := g.segmentCriticalRemoval(seg); hit {
			return reason, true
		}
	}
	return "", false
}

// rmTokenRe 前缀形态在 segmentCriticalRemoval 内以词扫描处理（见下）。

func (g *Guard) segmentCriticalRemoval(seg string) (string, bool) {
	// 引号内/外的命令替换子串（$(rm -rf ~)、`rm -rf ~`）也要检测：剥壳扫描。
	tokens := removalTargetTokens(seg)
	for _, tok := range tokens {
		if reason, hit := g.tokenCritical(tok); hit {
			return reason, true
		}
	}
	return "", false
}

// removalTargetTokens 找出段内 rm/rmdir 调用的目标 token 序列。覆盖：
//   - 直接段：rm -rf <targets...>
//   - 子壳：(rm -rf ~)
//   - 命令替换：$(rm -rf ~)、`rm -rf ~`
//   - inline script：bash -c 'rm -rf ~' / sh -c "rm -rf ~"
func removalTargetTokens(seg string) []string {
	var out []string
	// 逐个候选命令体（段本身 + 命令替换内文 + 引号内文 + -c 脚本参数）扫描。
	for _, body := range commandBodies(seg) {
		out = append(out, rmTargetsIn(body)...)
	}
	return out
}

// commandBodies 展开段内所有可能的命令体：段自身剥 env/子壳前缀后作为一个，
// 引号内文各自作为一个，$(...) 内文作为一个，bash/sh -c 的脚本参数作为一个。
// 只做一层展开（真实命令极少嵌套两层，且第二层形态已含在引号内文覆盖面）。
func commandBodies(seg string) []string {
	var bodies []string
	base := shellmatch.StripEnvPrefixes(seg)
	base = strings.TrimSpace(base)
	base = strings.TrimPrefix(base, "(")
	base = strings.TrimSuffix(base, ")")
	if base != "" {
		bodies = append(bodies, base)
	}
	// 引号内文与 $( ) 内文：简单扫描提取。
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; c {
		case '\'', '"':
			if j := strings.IndexByte(seg[i+1:], c); j >= 0 {
				if inner := seg[i+1 : i+1+j]; inner != "" {
					bodies = append(bodies, inner)
				}
				i += j + 1
			}
		case '$':
			if i+1 < len(seg) && seg[i+1] == '(' {
				if j := strings.IndexByte(seg[i+2:], ')'); j >= 0 {
					if inner := seg[i+2 : i+2+j]; inner != "" {
						bodies = append(bodies, inner)
					}
					i += j + 2
				}
			}
		case '`':
			if j := strings.IndexByte(seg[i+1:], '`'); j >= 0 {
				if inner := seg[i+1 : i+1+j]; inner != "" {
					bodies = append(bodies, inner)
				}
				i += j + 1
			}
		}
	}
	return bodies
}

// stripCommandPrefixes 剥掉段首的路径前缀（/bin/rm → rm）与安全可跳过的
// 前置命令（sudo/command/env/nohup/xargs——这些包装器之后的 rm 才是执行体；
// timeout/time/nice 等经 shellmatch.StripWrappers 不在此列，这里兜底覆盖
// pkg/shellmatch 版本差异）。宁严勿松：剥不掉的形态按原样，宁可后续匹配
// 不中也不误放（匹配不到 rm 就不会判 critical，因此这里把可疑前缀全剥）。
func stripCommandPrefixes(fields []string) []string {
	for len(fields) > 1 {
		head := strings.ToLower(fields[0])
		base := head
		if idx := strings.LastIndexAny(head, "/\\"); idx >= 0 {
			base = head[idx+1:]
		}
		switch base {
		case "sudo", "command", "env", "nohup", "xargs", "time", "nice", "timeout", "stdbuf":
			fields = fields[1:]
			continue
		}
		fields[0] = base
		return fields
	}
	if len(fields) == 1 {
		head := strings.ToLower(fields[0])
		if idx := strings.LastIndexAny(head, "/\\"); idx >= 0 {
			fields[0] = head[idx+1:]
		}
	}
	return fields
}

// rmTargetsIn 在单个命令体内找 rm/rmdir 调用的目标 tokens。rm/rmdir 只在
// 命令位置（段首或分隔符之后）才算执行体——`echo rm -rf ~` 的 rm 是 echo
// 的参数不是命令。段内再按分隔符细切（覆盖 bash -c 'cd /x; rm -rf ~' 的
// 脚本内文）。段首剥路径前缀与 sudo/command/env/xargs 等包装命令。
func rmTargetsIn(body string) []string {
	var out []string
	for _, sub := range shellmatch.SplitSegments(body) {
		// 反斜杠转义空格（sh -c rm\ -rf\ ~）先还原成普通空格再切词——不还原
		// 则 rm\ 成独立 token，命令名匹配不上。这里只为检测放宽，误还原只
		// 影响 token 边界，宁严方向不受损。
		if strings.Contains(sub, `\ `) {
			sub = strings.ReplaceAll(sub, `\ `, " ")
		}
		fields := strings.Fields(sub)
		if len(fields) == 0 {
			continue
		}
		// sh/bash -c '<script>'：解释器名在段首时，选项后首个非选项 token 起
		// 是脚本本体（sh -c rm\ -rf\ ~ 还原后 fields 为 [sh -c rm -rf ~]）——
		// 把余部按命令体递归细切。段首不是解释器（echo rm -rf ~ 等）不做此
		// 展开，rm 保持参数身份不误拦。
		if head := strings.ToLower(fields[0]); head == "sh" || head == "bash" || head == "dash" || head == "zsh" {
			for i := 1; i < len(fields); i++ {
				if strings.HasPrefix(fields[i], "-") && fields[i] != "-" && fields[i] != "--" {
					continue
				}
				if i < len(fields) {
					out = append(out, rmTargetsIn(strings.Join(fields[i:], " "))...)
				}
				break
			}
		}
		fields = stripCommandPrefixes(fields)
		name := fields[0]
		if name != "rm" && name != "rmdir" {
			continue
		}
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") && f != "-" && f != "--" {
				continue
			}
			out = append(out, f)
		}
	}
	return out
}

// IsCriticalDeletion 判定命令是否包含 rm 之外的「删除执行体」（find -delete /
// find -exec rm / git clean -f）落在 critical 路径上的调用。与 IsCriticalRemoval
// 同一检测边界：逐段扫描，命令替换/引号内文/-c 脚本参数内的形态一并捕获。
func (g *Guard) IsCriticalDeletion(cmd string) (string, bool) {
	for _, seg := range shellmatch.SplitSegments(cmd) {
		if reason, hit := g.segmentCriticalDeletion(seg); hit {
			return reason, true
		}
	}
	return "", false
}

func (g *Guard) segmentCriticalDeletion(seg string) (string, bool) {
	seg = strings.TrimSpace(seg)
	// 命令身份在段首（echo "find ~ -delete" 的引号内文是 echo 的参数，不是
	// 执行体）：段首命令不是 find/git/sh/bash 时，本段的引号内文不展开为
	// 独立命令体——只有 -c 脚本参数形态（sh/bash -c 'find ~ -delete'）需要
	// 展开，由 commandBodies 与解释器分支覆盖。
	head := strings.Fields(seg)
	if len(head) > 0 {
		first := strings.ToLower(head[0])
		if idx := strings.LastIndexAny(first, "/\\"); idx >= 0 {
			first = first[idx+1:] // /usr/bin/find → find（与 stripCommandPrefixes 同口径）
		}
		switch first {
		case "find", "git", "sh", "bash", "dash", "zsh", "sudo", "command", "env",
			"nohup", "xargs", "time", "nice", "timeout", "stdbuf":
			// 命令位：全量展开命令体扫描。
		case "echo", "printf", "cd", "pushd":
			// 参数身份不是执行体（echo/printf 的引号与命令替换内文是数据；
			// cd/pushd 后接 && find 由 SplitSegments 切段覆盖）。命令替换
			// $(...) 内文仍是执行体：只展开 $( ) 内文，跳过引号内文。
			for _, body := range commandSubstBodies(seg) {
				if reason, hit := g.deletionIn(body); hit {
					return reason, true
				}
			}
			return "", false
		default:
			return "", false
		}
	}
	for _, body := range commandBodies(seg) {
		if reason, hit := g.deletionIn(body); hit {
			return reason, true
		}
	}
	return "", false
}

// commandSubstBodies 只提取段内 $(...) 与 `...` 命令替换内文（echo/printf 等
// 参数身份命令的引号内文是数据，不展开）。
func commandSubstBodies(seg string) []string {
	var out []string
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; c {
		case '$':
			if i+1 < len(seg) && seg[i+1] == '(' {
				if j := strings.IndexByte(seg[i+2:], ')'); j >= 0 {
					if inner := seg[i+2 : i+2+j]; inner != "" {
						out = append(out, inner)
					}
					i += j + 2
				}
			}
		case '`':
			if j := strings.IndexByte(seg[i+1:], '`'); j >= 0 {
				if inner := seg[i+1 : i+1+j]; inner != "" {
					out = append(out, inner)
				}
				i += j + 1
			}
		case '\'':
			if j := strings.IndexByte(seg[i+1:], '\''); j >= 0 {
				i += j + 1 // 引号内命令替换是字面量，跳过
			}
		}
	}
	return out
}

// deletionIn 在单个命令体内做 delete-family 判定。命令体先按分隔符细切（与
// rmTargetsIn 同口径），再逐子段剥前缀后看命令名：
//   - find：出现 -delete 或 -exec rm 执行体时，首个非选项段为路径起点；解析
//     不出路径宁严判 critical。
//   - git：clean 带 -f（含 -fdx 等合并写法）即删除执行体；git clean 的工作
//     目录是仓库工作树，落点由 -e <path> 或仓库位置决定——不在 critical 面
//     内的仓库按非 critical 放行，无法定位（无 -e 且工作目录不在 critical 面）
//     时以工作目录口径判定。
func (g *Guard) deletionIn(body string) (string, bool) {
	for _, sub := range shellmatch.SplitSegments(body) {
		if strings.Contains(sub, `\ `) {
			sub = strings.ReplaceAll(sub, `\ `, " ")
		}
		fields := strings.Fields(sub)
		if len(fields) == 0 {
			continue
		}
		// sh/bash -c '<script>'：选项后首个非选项 token 起递归细切（同 rm 链）。
		if head := strings.ToLower(fields[0]); head == "sh" || head == "bash" || head == "dash" || head == "zsh" {
			for i := 1; i < len(fields); i++ {
				if strings.HasPrefix(fields[i], "-") && fields[i] != "-" && fields[i] != "--" {
					continue
				}
				return g.deletionIn(strings.Join(fields[i:], " "))
			}
		}
		fields = stripCommandPrefixes(fields)
		name := fields[0]
		if name == "find" {
			if len(fields) > 1 {
				if reason, hit := g.findCritical(fields[1:]); hit {
					return reason, true
				}
			}
			continue
		}
		if name == "git" && len(fields) > 2 {
			if reason, hit := g.gitCleanCritical(fields[1:]); hit {
				return reason, true
			}
		}
	}
	return "", false
}

// findCritical 判定 find 调用是否为落 critical 路径的删除执行体。args 为 find
// 之后的参数。保守判定：args 中出现 -delete 或 -exec rm 即视为删除执行体；
// 路径取「首个非选项段」，多个路径任一落 critical 即命中；找不到路径段则
// 宁严判 critical（find 无路径不执行，出现即形态异常）。
func (g *Guard) findCritical(args []string) (string, bool) {
	// 删除执行体：-delete 直接算；-exec/-execdir 执行体命令按基名判定
	// 为 rm 才算（-exec ls 之类不是删除）。-exec 与其命令可能隔一个
	// token，也可能直接相邻。
	isDeleteExec := false
	for i, f := range args {
		if strings.EqualFold(f, "-delete") {
			isDeleteExec = true
			continue
		}
		// 票 14 / GB-310：-exec 执行体按基名判定——/bin/rm、/usr/bin/rm、
		// ./rm 与裸 rm 同为删除命令，只认下一 token 恰为 "rm" 会漏
		// find . -exec /bin/rm -rf {} ;。
		if strings.EqualFold(f, "-exec") || strings.EqualFold(f, "-execdir") {
			if i+1 < len(args) {
				execTok := strings.Trim(args[i+1], `"'`)
				if base := execTok[strings.LastIndexAny(execTok, `/\`)+1:]; strings.EqualFold(base, "rm") {
					isDeleteExec = true
				}
			}
		}
	}
	if !isDeleteExec {
		return "", false
	}
	// 路径起点：首个非选项段（出现在 -delete 前或后均可）。
	var pathTok string
	for _, f := range args {
		if !strings.HasPrefix(f, "-") {
			pathTok = f
			break
		}
	}
	if pathTok == "" {
		return "find 删除执行体（-delete/-exec rm）未定位路径，宁严按 critical", true
	}
	// find . -delete 只递归删除文件不删除 . 本身（目录内容可重建，破坏性
	// 不等同 rm -rf .），工作目录内形态放行——对应验收「不错杀常规清理」。
	if cleaned := g.cleanTokenPath(pathTok); cleaned == "." || cleaned == "./*" || cleaned == "*" {
		return "", false
	}
	if _, hit := g.tokenCriticalDeletion(pathTok); hit {
		return "find 删除执行体目标落在 critical 路径（" + pathTok + "）", true
	}
	return "", false
}

// gitCleanCritical 判定 git clean 是否带 force（落盘类）。args 为 git 之后的
// 全部参数：git 的全局选项 -C <path>（可叠多次，取最后落点，与 git 语义一致；
// 连写 -C<path> 同解析）与 clean 的 -e <path> 都决定落点；均无时按工作目录
// 口径（git clean 在当前工作树执行）。工作目录在 critical 面内（工作目录
// 本身/父链/家目录一级）时删除工作树内容破坏性等同 rm -rf .，按 critical 拦。
func (g *Guard) gitCleanCritical(args []string) (string, bool) {
	force := false
	var repoPath string
	inClean := false
	for i := 0; i < len(args); i++ {
		f := args[i]
		if !inClean {
			// 子命令前的 git 全局选项：-C <path>（含连写 -C<path>）切工作目录。
			if f == "-C" {
				if i+1 < len(args) {
					repoPath = args[i+1]
					i++
				}
				continue
			}
			if strings.HasPrefix(f, "-C") && len(f) > 2 {
				repoPath = f[2:]
				continue
			}
			if strings.EqualFold(f, "clean") {
				inClean = true
			}
			continue
		}
		if f == "-e" || f == "--exclude" {
			if i+1 < len(args) {
				repoPath = args[i+1]
				i++
			}
			continue
		}
		if strings.HasPrefix(f, "-") && f != "-" && f != "--" {
			// 合并短选项（-fdx）含 f 即 force；长选项 --force 同理。
			if strings.Contains(strings.ToLower(f), "f") || strings.EqualFold(f, "--force") {
				force = true
			}
		}
	}
	if !inClean || !force {
		return "", false
	}
	target := repoPath
	if target == "" {
		if g.workdir == "" {
			return "git clean -f 工作目录不可判，宁严按 critical", true
		}
		target = g.workdir
	}
	if _, hit := g.tokenCriticalDeletion(target); hit {
		return "git clean -f 删除工作树（" + target + "）落 critical 路径", true
	}
	return "", false
}

// tokenCriticalDeletion 与 tokenCritical 同口径的删除目标判定：变量/命令替换
// 目标展开不可判按 critical，glob 裸 * 从严，其余按 critical 路径判定面。
func (g *Guard) tokenCriticalDeletion(tok string) (string, bool) {
	if strings.HasPrefix(tok, "$") || strings.ContainsRune(tok, '$') || strings.ContainsRune(tok, '`') {
		return "删除目标含变量/命令替换（" + tok + "），展开结果不可判", true
	}
	path := g.cleanTokenPath(tok)
	if path == "" {
		return "", false
	}
	if g.isCriticalPath(path) {
		return "rm 目标落在 critical 路径（" + tok + "）", true
	}
	// 票 02：rm 目标落在受保护目录（.claude、.git、.github 等）同样兜底——
	// 删除整树与逐个改写保护文件破坏性等同，任何模式转审批。
	if g.isProtectedPath(path) {
		return "rm 目标落在受保护目录（" + tok + "）", true
	}
	// 02b：glob 前缀形态（rm -rf .claude*）从严按保护处理，见 globProtectedPrefix。
	if reason, hit := globProtectedPrefix(g, tok); hit {
		return reason, true
	}
	return "", false
}

// globProtectedPrefix 判定 rm 目标 token 是否为「字面前缀命中保护名」的
// glob 形态：token 含通配符（* ? [），取通配符之前的字面段（去尾分隔符），
// 该段命中保护清单条目的字面前缀时按命中保护处理（.claude* 展开后必含
// .claude/ 家族成员，删除面覆盖保护面）。普通 glob（build/*、*.log、tmp*、
// node_modules/*）字面前缀不落在任何保护名上，不受影响。
// 02c：字面段含目录前缀（./.claude*、foo/.claude*）按 basename 段比对命中
//（复用 isProtectedPath 的尾缀口径）；workdir 内绝对路径 glob（E:\proj\.claude*）
// 同样命中，workdir 外绝对路径维持既有口径不拦（isBareOrUnderKnownRoot 限定）。
func globProtectedPrefix(g *Guard, tok string) (string, bool) {
	if !strings.ContainsAny(tok, "*?[") {
		return "", false
	}
	literal := tok[:strings.IndexAny(tok, "*?[")]
	literal = strings.TrimRight(literal, `/\ "'`)
	if literal == "" {
		return "", false
	}
	if !isBareOrUnderKnownRoot(g, literal) {
		return "", false
	}
	norm := strings.ToLower(filepath.ToSlash(literal))
	norm = strings.TrimSuffix(norm, "/")
	if norm == "" {
		return "", false
	}
	base := norm[strings.LastIndexByte(norm, '/')+1:]
	if base == "" {
		return "", false
	}
	for _, p := range protectedRelPaths {
		pSlash := strings.TrimSuffix(filepath.ToSlash(strings.ToLower(p)), "/")
		// 命中面（02c 起含带目录前缀形态）：
		//   - 完整路径关系：字面段恰为条目（.claude*）、是深层条目的首段目录
		//     （.ssh* vs .ssh/config）、以条目为路径前缀（.claude/x* vs .claude/）；
		//   - basename 段关系：字面段末段恰为条目（./.claude*、foo/.claude*、
		//     E:\work\proj\.claude*）或以条目为前缀（.gitconfig*，宁严多拦）。
		if norm == pSlash || strings.HasPrefix(pSlash, norm+"/") || strings.HasPrefix(norm, pSlash+"/") {
			return "rm 目标 glob 字面前缀命中保护面（" + tok + "）", true
		}
		if base == pSlash || strings.HasPrefix(base, pSlash) {
			return "rm 目标 glob 字面前缀命中保护面（" + tok + "）", true
		}
	}
	return "", false
}

func (g *Guard) tokenCritical(tok string) (string, bool) {
	// 变量/命令替换目标：展开结果不确定，宁严按 critical（官方逐形态拦）。
	if strings.HasPrefix(tok, "$") || strings.ContainsRune(tok, '$') || strings.ContainsRune(tok, '`') {
		return "rm 目标含变量/命令替换（" + tok + "），展开结果不可判", true
	}
	// glob 形态：目标不确定，宁严按 critical（rm -rf * 命中工作目录内容之外的
	// 概率不可判；普通路径 glob 如 build/* 不在 critical 面，仅裸 * 或含 ~ 的
	// 形态从严——这里只对裸 * 从严）。
	path := g.cleanTokenPath(tok)
	if path == "" {
		return "", false
	}
	if g.isCriticalPath(path) {
		return "rm 目标落在 critical 路径（" + tok + "）", true
	}
	// 票 02：rm 目标落在受保护目录（.claude、.git、.github 等）同样兜底——
	// 删除整树与逐个改写保护文件破坏性等同，任何模式转审批。
	if g.isProtectedPath(path) {
		return "rm 目标落在受保护目录（" + tok + "）", true
	}
	// 02b：glob 前缀形态（rm -rf .claude*）从严按保护处理，见 globProtectedPrefix。
	if reason, hit := globProtectedPrefix(g, tok); hit {
		return reason, true
	}
	return "", false
}

// cleanTokenPath 归一化目标 token 为可判定路径：剥引号、剥尾斜杠、展开 ~。
// 裸 *（rm -rf *）返回原始 token 供从严判定，不清洗为空。
func (g *Guard) cleanTokenPath(tok string) string {
	tok = strings.Trim(tok, `"'`)
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	if tok == "*" || tok == "./*" {
		return tok
	}
	// 尾部通配与路径混合（~/*）：保留 ~ 前缀判定。
	if strings.HasPrefix(tok, "~/") || tok == "~" {
		if g.home != "" {
			return filepath.Clean(g.home)
		}
		return tok
	}
	// 票 14 / GB-304：~user 形态（~root、~www 等其他用户家目录）不可在
	// 本进程内展开（无对应用户目录可查），但 rm -rf ~root/.ssh 的破坏
	// 面与 ~ 同级——整棵按家目录树从严判定（宁严勿松）。
	if strings.HasPrefix(tok, "~") && (len(tok) == 1 || tok[1] == '/' || tok[1] == filepath.Separator) {
		return tok
	}
	// Unix 形态路径（/usr、/etc/nginx）不做 Clean——Windows 的 Clean 会把它
	// 错折成 \usr 丢掉"根"语义；原样交给 isCriticalPath 按 slash 判定。
	if strings.HasPrefix(tok, "/") {
		return tok
	}
	tok = filepath.Clean(tok)
	return tok
}

func (g *Guard) isCriticalPath(path string) bool {
	if path == "*" || path == "./*" {
		return true // 裸 glob：目标面不确定，宁严
	}
	// isCriticalDirLevel 报告 path 是否等于 dir 本身或其一级子目录
	//（C:\Users 与 C:\Users\foo 是 critical，C:\Users\foo\bar 不是）。
	isCriticalDirLevel := func(path, dir string) bool {
		if path == dir {
			return true
		}
		if !strings.HasPrefix(path, dir+string(filepath.Separator)) {
			return false
		}
		rest := path[len(dir)+1:]
		return !strings.Contains(rest, string(filepath.Separator))
	}
	// Unix 形态绝对路径（bash on Windows 场景）：filepath.IsAbs 认不出，
	// slash 前缀即绝对，不做 Join 折叠。票 14 / GB-304：~user 形态与
	// GB-303：卷相对形态（C:Windows）也不是 filepath 语义的相对路径，
	// 都不能被 Join 进 workdir——提前短路处理。
	if strings.HasPrefix(path, "~") {
		return true // ~user 树：其他用户家目录，整棵从严
	}
	// 票 12 / GB-307：卷相对形态（盘符冒号后无分隔符）语义根在盘根，
	// C:Users\foo\bar 与 C:Windows 同级——不分段数一律按盘根整树从严，
	// 不允许因段数多被 Join 进 workdir 降级为 workdir 相对。
	if vol := filepath.VolumeName(path); vol != "" && len(path) > len(vol) &&
		path[len(vol)] != '\\' && path[len(vol)] != '/' {
		return true
	}
	if !filepath.IsAbs(path) && !strings.HasPrefix(path, "/") {
		if g.workdir == "" {
			// 无法定位基准：相对路径不可判，宁严按 critical。
			return true
		}
		path = filepath.Join(g.workdir, path)
	}
	path = strings.ToLower(path)
	// 票 14 / GB-304：~user 形态按其他用户家目录树从严——根一级（~root）
	// 与其子路径（~root/.ssh/authorized_keys）都判 critical。
	if strings.HasPrefix(path, "~") && (len(path) == 1 || path[1] == '/' || path[1] == filepath.Separator) {
		return true
	}
	// 家目录本身与家目录一级子目录（/usr /etc 的家目录对应物，官方清单口径；
	// 更深层为用户日常文件区，整棵拦会误伤工作区在家目录下的普通 rm）。
	if g.home != "" {
		homeLower := strings.ToLower(g.home)
		if isCriticalDirLevel(path, homeLower) {
			return true
		}
		if sp := strings.ToLower(shortPath(g.home)); sp != "" && isCriticalDirLevel(path, sp) {
			return true
		}
	}
	// Unix 形态路径（/usr、/etc/nginx）：bash 在 Windows 上跑的命令也用这种
	// 拼写，filepath.Clean 会把它错折成 \usr——在 Clean 之前按 slash 形态先判。
	// 宁严勿松：根一级（/usr）与其子树（/usr/share）递归删除破坏性等同，
	// 都按 critical 拦。
	if strings.HasPrefix(path, "/") {
		rest := strings.TrimPrefix(path, "/")
		if rest == "" || !strings.Contains(rest, "/") {
			return true // 根或根一级
		}
		// 根一级子树（/usr/share → /usr）：取第一段比对。
		first := rest[:strings.IndexByte(rest, '/')]
		if first != "" {
			return true
		}
	}
	// 盘根与盘一级（C:\、C:\Windows）：Windows 盘符形态。票 14 / GB-303：
	// 卷相对形态（C:Windows、C:Users——盘符后无分隔符，Windows 语义为该盘
	// 当前目录相对路径，实际常解析到盘根一级）同样按盘一级从严判定。
	if vol := filepath.VolumeName(path); vol != "" {
		rest := strings.TrimPrefix(path, strings.ToLower(vol))
		rest = strings.TrimPrefix(rest, string(filepath.Separator))
		rest = strings.TrimPrefix(rest, string('/'))
		if rest == "" {
			return true // 盘根（含 C: 裸盘符）
		}
		if !strings.Contains(rest, string(filepath.Separator)) && !strings.Contains(rest, "/") {
			return true // 盘一级（C:\Windows 与卷相对 C:Windows）
		}
	}
	// 工作目录本身及其父链（rm -rf . / .. / ../..）。
	if g.workdir != "" {
		workLower := strings.ToLower(g.workdir)
		if path == workLower || strings.HasPrefix(workLower, path+string(filepath.Separator)) {
			return true
		}
		// 票 14 / GB-303：8.3 短名全量折叠——rm 目标可能以短名拼写基准
		//（PROGRA~1 形态），按长名前缀比对会漏。把工作目录短名形态也
		// 参与比对（家目录短名已在上分支覆盖）。
		if sp := strings.ToLower(shortPath(g.workdir)); sp != "" && sp != workLower {
			if path == sp || strings.HasPrefix(sp, path+string(filepath.Separator)) {
				return true
			}
		}
	}
	// additionalDirectories 及其内部。
	for _, dir := range g.additional {
		dirLower := strings.ToLower(dir)
		if path == dirLower || strings.HasPrefix(path, dirLower+string(filepath.Separator)) {
			return true
		}
		// 票 14 / GB-303：短名形态同判（见上）。
		if sp := strings.ToLower(shortPath(dir)); sp != "" && sp != dirLower {
			if path == sp || strings.HasPrefix(path, sp+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// agentsTmpCarveOut 判定路径是否落在 .agents/tmp 草稿子树（票 H carve-out）：
// .agents/ 整树保护中唯一放行的子树。glob 形态（.agents/tmp*）目标面不可
// 判定，不经此处（globProtectedPrefix 独立判定，保持宁严）。
func agentsTmpCarveOut(norm string) bool {
	if norm == ".agents/tmp" || strings.HasPrefix(norm, ".agents/tmp/") {
		return true
	}
	// 绝对/深层形态：路径中恰有一段 .agents/tmp（与目录型条目的
	// strings.Contains(norm, "/"+pSlash) 命中口径对齐）。
	return strings.Contains(norm, "/.agents/tmp/") || strings.HasSuffix(norm, "/.agents/tmp")
}

// isProtectedPath 判定写目标是否落在保护文件/保护目录子树上。项目内相对
// 工作目录，家目录内按文件名/已知 rc 路径判定（~/.gitconfig、~/.bashrc 等）。
// 目录型条目（尾缀 /）按前缀整树命中。
func (g *Guard) isProtectedPath(path string) bool {
	trimmed := strings.Trim(strings.TrimSpace(path), `"'`)
	if trimmed == "" {
		return false
	}
	// 家目录形态（~/x、$HOME/x）直接按展开后的相对名比对。
	norm := strings.ToLower(filepath.ToSlash(trimmed))
	norm = strings.TrimSuffix(norm, "/")
	// 票 H carve-out：.agents/tmp 草稿子树不属保护面（其余 .agents/ 树与
	// 其他条目判定不受影响）。
	if agentsTmpCarveOut(norm) {
		return false
	}
	// .env 家族（.env、.env.local、.env.production 等）：按 basename 前缀
	// 命中，仍受 isBareOrUnderKnownRoot 限定（防 src/env 文件误伤）。
	if base := norm[strings.LastIndexByte(norm, '/')+1:]; base == ".env" || strings.HasPrefix(base, ".env.") {
		if isBareOrUnderKnownRoot(g, trimmed) {
			return true
		}
	}
	for _, p := range protectedRelPaths {
		pSlash := filepath.ToSlash(p)
		// 目录型：目录本体或其子树命中（.claude/ 与 .claude/commands/x.md）。
		if strings.HasSuffix(pSlash, "/") {
			dir := strings.TrimSuffix(pSlash, "/")
			if norm == dir || strings.HasPrefix(norm, pSlash) ||
				strings.HasSuffix(norm, "/"+dir) || strings.Contains(norm, "/"+pSlash) {
				if isBareOrUnderKnownRoot(g, trimmed) {
					return true
				}
			}
			continue
		}
		if norm == pSlash || strings.HasSuffix(norm, "/"+pSlash) {
			// 后缀命中需防误报（src/.gitconfig 不是保护文件——.gitconfig
			// 只在家目录/项目根有效）。限定：相对路径本体（无目录前缀）或
			// 家目录/工作目录之下。
			if filepath.Base(norm) == filepath.Base(pSlash) && isBareOrUnderKnownRoot(g, trimmed) {
				return true
			}
			if norm == pSlash {
				return true
			}
		}
	}
	return false
}

// isBareOrUnderKnownRoot 限定后缀命中场景：裸文件名或位于家目录/工作目录下。
func isBareOrUnderKnownRoot(g *Guard, path string) bool {
	if !strings.ContainsAny(path, `/\`) && !strings.HasPrefix(path, "~") {
		return true // 裸文件名（相对工作目录）
	}
	if strings.HasPrefix(path, "~") {
		return true
	}
	if !filepath.IsAbs(path) {
		return true // 相对路径按工作目录解析
	}
	lower := strings.ToLower(filepath.ToSlash(filepath.Clean(path)))
	if g.workdir != "" && strings.HasPrefix(lower, strings.ToLower(filepath.ToSlash(g.workdir))+"/") {
		return true
	}
	if g.home != "" && strings.HasPrefix(lower, strings.ToLower(filepath.ToSlash(g.home))+"/") {
		return true
	}
	return false
}

// redirectTargets 提取 bash 命令中引号外的全部输出重定向目标（> / >>），
// 按出现顺序返回；fd/黑洞目标（>&1、2>&1、>/dev/null）跳过。票 07 / GB-203：
// 逐个收集而非首个命中即返回，`cat x > /tmp/a > .claude/settings.json` 的
// 第二目标不漏检。复用 shellmatch 的引号/转义判定语义。
func redirectTargets(cmd string) []string {
	var (
		out     []string
		quote   byte
		escaped bool
	)
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case escaped:
			escaped = false
		case quote == '"' && c == '\\':
			escaped = true
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '>':
			// >> 与 > 同判定；fd/黑洞目标跳过。
			j := i + 1
			for j < len(cmd) && cmd[j] == '>' {
				j++
			}
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			if j < len(cmd) && cmd[j] == '&' {
				continue // >&1 / >&2 / >&-
			}
			k := j
			for k < len(cmd) && cmd[k] != ' ' && cmd[k] != '\t' && cmd[k] != ';' && cmd[k] != '&' && cmd[k] != '|' && cmd[k] != '\n' {
				k++
			}
			target := cmd[j:k]
			// 票 14 / GB-301：黑洞口径与 shellmatch（只认小写 /dev/null，
			// bash 路径大小写敏感）对齐——EqualFold 会把 >/DEV/NUL 当黑洞
			// 跳过，而执行层它是真实文件 DEV/NUL，guard 视角黑洞、盘上落
			// 实文件。仅小写形态跳过，其余大小写变体按真实路径走保护判定。
			if target != "" && target != "/dev/null" {
				out = append(out, target)
			}
			i = k - 1
		}
	}
	return out
}

// writerCommands 是以目标路径为写面的兜底命令族（票 07 / GB-209）：tee/cp/
// mv/ln 落保护路径与重定向写同罪；sed -i 与 chmod 原地改写保护文件同罪。
// 票 T03/#3：PowerShell 写/删等价 cmdlet 与 bash 写族同罪同判（Set-Content/
// Out-File/New-Item/Add-Content/Copy-Item/Move-Item），与删除族 psDeleteCommands
// 分别维护：写族走目标逐一判定（与 tee/cp 同口径），删除族按删除执行体处理。
var writerCommands = map[string]bool{
	"tee": true, "cp": true, "mv": true, "ln": true,
	"sed": true, "chmod": true,
	// PowerShell 写族（票 T03/#3）：cmdlet 名与 bash 侧别名一并入表。
	"set-content": true, "out-file": true, "new-item": true, "add-content": true,
	"copy-item": true, "move-item": true,
	"sc": true, "ni": true, "ac": true, "copy": true, "mi": true,
}

// psDeleteCommands 是 PowerShell 删除族（票 T03/#3）：Remove-Item 及别名
//（ri/del/erase/rd）。bash 侧 rm/rmdir 已由 IsCriticalRemoval 覆盖，这里只
// 需把 PS 删除执行体映射进既有删除判定链（命令名对齐后走同一目标判定）。
var psDeleteCommands = map[string]bool{
	"remove-item": true, "ri": true, "del": true, "erase": true, "rd": true,
}

// segmentWriterTarget 判定单个段内的写命令族目标是否落保护路径。目标抽取：
// 跳过命令自身的 flag（含 -i/-i.bak/--target=x 等，-= 形态取值判），位置参数
// 逐一过 isProtectedPath；cp/mv/ln 的来源参数不写盘，但 mv 是移动、且从严
// 口径下保护面不容变量模糊，全量判定。引号内目标已由段级保留原样；变量/
// 命令替换目标（$VAR、`...`、$(...)）字符串层不可判权，按命中处理（宁严勿松，
// 与 critical 路径 rm 的变量目标口径一致）。
func (g *Guard) segmentWriterTarget(seg string) (string, bool) {
	base := strings.TrimSpace(shellmatch.StripEnvPrefixes(seg))
	base = strings.TrimPrefix(base, "(")
	base = strings.TrimSuffix(base, ")")
	words := strings.Fields(shellmatch.Normalize(shellmatch.StripWrappers(base)))
	if len(words) == 0 || !writerCommands[strings.ToLower(words[0])] {
		return "", false
	}
	name := strings.ToLower(words[0])
	for _, w := range words[1:] {
		if strings.HasPrefix(w, "-") {
			// flag（含 -i、-i.bak、--backup、--target=x 等）：-= 形态取值判。
			if eq := strings.IndexByte(w, '='); eq >= 0 {
				w = w[eq+1:]
				if w == "" {
					continue
				}
			} else {
				continue
			}
		}
		if strings.HasPrefix(w, "$") || strings.HasPrefix(w, "`") || strings.HasPrefix(w, "$(") {
			return "bash 写命令族 " + name + " 变量目标不可判权（宁严勿松）", true
		}
		if g.isProtectedPath(w) {
			return "bash 写命令族 " + name + " 落保护文件 " + w, true
		}
	}
	return "", false
}

// psDeleteTargets 判定单段内 PowerShell 删除 cmdlet 的目标是否落 critical/
// protected 面（票 T03/#3）。剥路径前缀与包装命令后按命令名比对
// psDeleteCommands；目标 token 复用 tokenCriticalDeletion（变量/命令替换从严
// 口径与 rm 一致）。
func (g *Guard) psDeleteTargets(seg string) (string, bool) {
	fields := strings.Fields(shellmatch.Normalize(shellmatch.StripWrappers(strings.TrimSpace(shellmatch.StripEnvPrefixes(seg)))))
	if len(fields) == 0 {
		return "", false
	}
	fields = stripCommandPrefixes(fields)
	if !psDeleteCommands[strings.ToLower(fields[0])] {
		return "", false
	}
	name := strings.ToLower(fields[0])
	for _, tok := range fields[1:] {
		if strings.HasPrefix(tok, "-") && tok != "-" && tok != "--" {
			continue
		}
		if reason, hit := g.tokenCriticalDeletion(tok); hit {
			return "PowerShell 删除族 " + name + " " + reason, true
		}
	}
	return "", false
}
