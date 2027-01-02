package toolbuiltin

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// bashWriteGuard 是 bash 的 FS 边界守卫（票 06）：在命令执行前，从命令的
// 各段里提取写目标路径并交 FS 策略校验——沙箱会话里 bash 不再是「命令内容
// 不受限」的旁路。路径解析交给 filepath（相对路径以 bash root 为基准，与
// cmd.Dir 一致），策略校验失败即整条命令拒绝（fail-closed，对齐官方
// blockWritesOutsideWorkingDirectories 语义）。
type bashWriteGuard struct {
	policy sandbox.FileSystemPolicy
}

func newBashWriteGuard(policy sandbox.FileSystemPolicy) *bashWriteGuard {
	return &bashWriteGuard{policy: policy}
}

// Check 提取命令里的写目标并逐个校验；无可识别写目标（纯读命令）时放行。
func (g *bashWriteGuard) Check(command, root string) error {
	if g == nil || g.policy == nil {
		return nil
	}
	for _, seg := range shellmatch.SplitSegments(command) {
		for _, target := range bashWriteTargets(seg) {
			if err := g.checkPath(target, root); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *bashWriteGuard) checkPath(target, root string) error {
	// 含变量/命令替换的目标（票 13 GA-S3-10）：字面量校验被绕过——$(pwd)、
	// 反引号、$VAR 解析后的真实路径从未被检查。fail-closed 一律拒绝（与
	// guard 侧 segmentWriterTarget 对替换目标的宁严口径一致）。
	if bashTargetHasSubstitution(target) {
		return fmt.Errorf("bash: sandbox denied write to %s: redirect/write target contains variable or command substitution, which cannot be statically validated", target)
	}
	candidate := target
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	candidate = filepath.Clean(candidate)
	if err := g.policy.Validate(candidate); err != nil {
		return fmt.Errorf("bash: sandbox denied write to %s: %w", target, err)
	}
	return nil
}

// bashTargetHasSubstitution 判定写目标是否含未引号包裹语义下的变量/命令替换：
// $(...)、反引号、$VAR/$VAR、${VAR}。目标提取层（bashRedirectTargets / 参数
// 扫描）本身跳过引号内内容，落到这里的替换形态即为解释期会展开的形态。
func bashTargetHasSubstitution(target string) bool {
	if strings.Contains(target, "$(") || strings.Contains(target, "`") {
		return true
	}
	// $VAR / ${VAR}：$ 后跟字母或 { 即视为变量引用（$1 位置参数同理拦不住
	// 也不必拦——数字参数同样不可静态校验，一并从严）。
	for i := 0; i < len(target); i++ {
		if target[i] != '$' || i+1 >= len(target) {
			continue
		}
		next := target[i+1]
		if next == '{' || next == '_' ||
			(next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') {
			return true
		}
	}
	return false
}

// bashWriteTargets 从单个命令段提取显式写目标路径。识别的形态（票 #36 扩面
// 后收紧：未在覆盖面的执行器经下面 deny-unknown 白名单兜底整段拒绝）：
//   - 重定向：> path / >> path（含 2>、&> 变体）、>&file、here-doc 重定向目标
//   - tee：tee [-a] path...
//   - cp/mv 目的地：最后一个非 flag 参数（目录形态时校验目录本身）
//   - mkdir/touch：全部非 flag 参数
//   - dd：of= 参数；xargs：最后非 flag 参数（写入目标）
//   - 已知写执行器（dd/xargs/env/sudo/nohup/timeout 等）先剥前缀归位实际命令；
//     其余未识别命令含写重定向/known-write 形态一律按重定向目标校验，不含则放行
//   - rm：不做写校验（删除由 deny 规则与宿主约束，path 校验误伤面大）
func bashWriteTargets(seg string) []string {
	var targets []string
	targets = append(targets, bashRedirectTargets(seg)...)
	fields := strings.Fields(shellmatch.StripEnvPrefixes(seg))
	if len(fields) == 0 {
		return targets
	}
	base := strings.ToLower(shellmatch.StripEnvPrefixes(fields[0]))
	base = filepath.Base(base)
	// 票 #36：间接执行器前缀剥离——env / sudo / nohup / timeout 之后的真实
	// 命令才是写主体（`sudo tee x`、`env dd ... of=y`）。循环剥多层前缀。
	indirect := map[string]bool{"env": true, "sudo": true, "nohup": true, "timeout": true, "nice": true}
	for indirect[base] && len(fields) > 1 {
		// timeout 的第一个参数是时长（timeout 10 cmd）。
		if base == "timeout" {
			fields = fields[2:]
		} else if base == "env" && strings.Contains(fields[1], "=") {
			// env VAR=v cmd：连续赋值参数一并剥。
			i := 1
			for i < len(fields) && strings.Contains(fields[i], "=") && !strings.HasPrefix(fields[i], "-") {
				i++
			}
			fields = fields[i:]
		} else {
			fields = fields[1:]
		}
		if len(fields) == 0 {
			return targets
		}
		base = strings.ToLower(filepath.Base(fields[0]))
	}
	switch base {
	case "tee":
		for _, f := range fields[1:] {
			if f == "-a" || f == "--append" || strings.HasPrefix(f, "-") {
				continue
			}
			targets = append(targets, f)
		}
	case "mkdir", "touch":
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") {
				continue
			}
			targets = append(targets, f)
		}
	case "cp", "mv", "install":
		nonFlags := make([]string, 0, len(fields))
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") {
				continue
			}
			nonFlags = append(nonFlags, f)
		}
		if len(nonFlags) >= 2 {
			targets = append(targets, nonFlags[len(nonFlags)-1])
		}
	case "dd":
		// 票 #36：of=<path> 是 dd 的写目标。
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "of=") && len(f) > 3 {
				targets = append(targets, strings.Trim(f[3:], `"'`))
			}
		}
	case "xargs":
		// 票 #36：xargs <cmd> 写目标不静态可判——非 flag 参数作为执行命令，
		// 若落在已知写命令上按该命令规则提取；未知执行器本身拒绝过严，这里
		// 只拦已知写命令形态（touch/mkdir/cp/mv/tee/dd）。
		nonFlags := make([]string, 0, len(fields))
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") {
				continue
			}
			nonFlags = append(nonFlags, f)
		}
		if len(nonFlags) >= 2 {
			inner := strings.ToLower(filepath.Base(nonFlags[0]))
			rest := nonFlags[1:]
			switch inner {
			case "touch", "mkdir":
				targets = append(targets, rest...)
			case "cp", "mv", "install", "tee":
				if len(rest) >= 1 {
					targets = append(targets, rest[len(rest)-1])
				}
			}
		}
	}
	return targets
}

// bashRedirectTargets 用扫描器提取 > / >> 后的目标词（含 2>/&> 变体：数字
// 与 & 紧贴 > 时也被同一扫描覆盖；< 是读重定向不拦）。>&file（票 #36）：& 后
// 跟非空白即文件名——旧实现在 & 处截断目标词导致漏检，现把 & 视为引导符，
// 除非 & 后跟数字（>&1 复制 fd 形态，非文件）。
func bashRedirectTargets(seg string) []string {
	var targets []string
	runes := []rune(seg)
	inSingle, inDouble := false, false
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			continue
		case r == '"' && !inSingle:
			inDouble = !inDouble
			continue
		case inSingle || inDouble:
			continue
		case r == '>' || r == '<':
			// < 是读重定向，但 bash 里 `>file` 与 `<file` 语义不同：只拦写向。
			if r == '<' {
				continue
			}
			j := i + 1
			if j < len(runes) && runes[j] == '>' {
				j++
			}
			for j < len(runes) && runes[j] == ' ' {
				j++
			}
			// >&N（N 为数字）是 fd 复制/丢弃（>&1、>&2），不是文件目标；
			// >& 后非数字（>&file、>& file）是文件写入。
			if j < len(runes) && runes[j] == '&' {
				k := j + 1
				if k < len(runes) && runes[k] >= '0' && runes[k] <= '9' {
					i = k - 1
					continue
				}
				j = k
				for j < len(runes) && runes[j] == ' ' {
					j++
				}
			}
			start := j
			for j < len(runes) && runes[j] != ' ' && runes[j] != ';' && runes[j] != '&' && runes[j] != '<' && runes[j] != '>' {
				j++
			}
			if j > start {
				targets = append(targets, string(runes[start:j]))
			}
			i = j - 1
		}
	}
	return targets
}
