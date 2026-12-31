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
// 照官方 permission-modes.md "Protected directories/files" 裁剪到本项目实际
// 存在的配置面（settings/agents 配置/git 配置/shell rc）。
var protectedRelPaths = []string{
	".agents/settings.json",
	".agents/settings.local.json",
	".claude/settings.json",
	".claude/settings.local.json",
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
	switch canon {
	case "bash":
		cmd, _ := params["command"].(string)
		if cmd == "" {
			return "", false
		}
		// critical-path rm 先判；重定向写保护文件次判。
		if reason, hit := g.IsCriticalRemoval(cmd); hit {
			return reason, true
		}
		if target := redirectTarget(cmd); target != "" && g.isProtectedPath(target) {
			return "bash 重定向写保护文件 " + target, true
		}
	case "write", "edit", "notebookedit":
		path, _ := params["file_path"].(string)
		if path == "" {
			path, _ = params["path"].(string)
		}
		if path != "" && g.isProtectedPath(path) {
			return "写类工具落保护文件 " + path, true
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
	// slash 前缀即绝对，不做 Join 折叠。
	if !filepath.IsAbs(path) && !strings.HasPrefix(path, "/") {
		if g.workdir == "" {
			// 无法定位基准：相对路径不可判，宁严按 critical。
			return true
		}
		path = filepath.Join(g.workdir, path)
	}
	path = strings.ToLower(path)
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
	// 盘根与盘一级（C:\、C:\Windows）：Windows 盘符形态。
	if vol := filepath.VolumeName(path); vol != "" {
		rest := strings.TrimPrefix(path, strings.ToLower(vol))
		rest = strings.TrimPrefix(rest, string(filepath.Separator))
		if rest == "" {
			return true // 盘根
		}
		if !strings.Contains(rest, string(filepath.Separator)) {
			return true // 盘一级（C:\Windows）
		}
	}
	// 工作目录本身及其父链（rm -rf . / .. / ../..）。
	if g.workdir != "" {
		workLower := strings.ToLower(g.workdir)
		if path == workLower || strings.HasPrefix(workLower, path+string(filepath.Separator)) {
			return true
		}
	}
	// additionalDirectories 及其内部。
	for _, dir := range g.additional {
		dirLower := strings.ToLower(dir)
		if path == dirLower || strings.HasPrefix(path, dirLower+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// isProtectedPath 判定写目标是否落在保护文件上。项目内相对工作目录，
// 家目录内按文件名/已知 rc 路径判定（~/.gitconfig、~/.bashrc 等）。
func (g *Guard) isProtectedPath(path string) bool {
	trimmed := strings.Trim(strings.TrimSpace(path), `"'`)
	if trimmed == "" {
		return false
	}
	// 家目录形态（~/x、$HOME/x）直接按展开后的相对名比对。
	norm := strings.ToLower(filepath.ToSlash(trimmed))
	for _, p := range protectedRelPaths {
		pSlash := filepath.ToSlash(p)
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

// redirectTarget 提取 bash 命令中引号外的输出重定向目标（> / >>）。命中
// fd 目标（>&1、2>&1、>/dev/null）返回空串。复用 shellmatch 的判定语义。
func redirectTarget(cmd string) string {
	var (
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
				return "" // >&1 / >&2 / >&-
			}
			k := j
			for k < len(cmd) && cmd[k] != ' ' && cmd[k] != '\t' && cmd[k] != ';' && cmd[k] != '&' && cmd[k] != '|' && cmd[k] != '\n' {
				k++
			}
			target := cmd[j:k]
			if strings.EqualFold(target, "/dev/null") || target == "" {
				return ""
			}
			return target
		}
	}
	return ""
}
