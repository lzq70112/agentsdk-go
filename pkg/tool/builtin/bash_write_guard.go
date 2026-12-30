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

// bashWriteTargets 从单个命令段提取显式写目标路径。识别的形态（白名单式，
// 未识别一律不拦、由工具面与策略库其他层兜底）：
//   - 重定向：> path / >> path（含 2>、&> 变体）
//   - tee：tee [-a] path...
//   - cp/mv 目的地：最后一个非 flag 参数（目录形态时校验目录本身）
//   - mkdir/touch：全部非 flag 参数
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
	}
	return targets
}

// bashRedirectTargets 用扫描器提取 > / >> 后的目标词（含 2>/&> 变体：数字
// 与 & 紧贴 > 时也被同一扫描覆盖；< 是读重定向不拦）。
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
			start := j
			for j < len(runes) && runes[j] != ' ' && runes[j] != ';' && runes[j] != '&' {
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
