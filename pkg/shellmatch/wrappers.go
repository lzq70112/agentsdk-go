package shellmatch

import "strings"

// 官方 Claude Code 在权限分析前剥掉的 shell 包装器清单（permissions.md
// "Wrappers"）：Bash(npm test *) 应命中 timeout 30 npm test。allow 语义剥
// （包装后的名单内命令仍免审批），deny 语义同剥（deny 不因包装逃逸）。
//
// 边界（票 01）：`command -v`（查询形态）不剥；timeout 带选项（timeout -k 5 x）
// 时选项参数与目标命令的边界无法在字符串层可靠区分——整段不剥，失配走审批，
// 宁严勿松。
var wrapperCommands = map[string]bool{
	"timeout": true,
	"time":    true,
	"nice":    true,
	"nohup":   true,
	"stdbuf":  true,
	"command": true,
	"builtin": true,
}

// token 返回 seg 从 offset 起的下一个空白分隔 token 及其起止下标。
// 引号不在此层解释——包装器剥离只处理命令词与选项参数，引号形态不属于
// wrapper 语法，剥到含引号的目标即停止（由后续匹配层处理）。
func nextToken(seg string, offset int) (tok string, start, end int, ok bool) {
	i := offset
	for i < len(seg) && (seg[i] == ' ' || seg[i] == '\t') {
		i++
	}
	start = i
	for i < len(seg) && seg[i] != ' ' && seg[i] != '\t' {
		i++
	}
	if start == i {
		return "", start, i, false
	}
	return seg[start:i], start, i, true
}

// StripWrappers 剥掉段首连续的 shell 包装器（timeout/time/nice/nohup/stdbuf/
// command/builtin），返回余下的实际命令部分；无可剥时原样返回。
// 循环剥离覆盖 `nohup nice timeout 30 npm test` 的叠加形态。
//
// 剥离规则（宁严勿松）：
//   - 无参包装（nice/nohup/time/command/builtin）：只剥命令词本身；
//   - timeout：只剥无选项形态（timeout 30 npm test）——出现 "-" 开头的选项
//     token（timeout -k 5 x）后选项参数与目标命令无法可靠区分，整段不剥；
//   - stdbuf：剥命令词与其后的选项 token（-oL、-i/-o/-e 及其 MODE 参数），
//     之后必须有目标命令；出现无法归类的形态时不剥；
//   - `command -v`（查询形态）不剥，官方明示——它查询命令位置而非执行目标。
func StripWrappers(seg string) string {
	for {
		seg = strings.TrimLeft(seg, " \t")
		head, _, hend, ok := nextToken(seg, 0)
		if !ok {
			return seg
		}
		if !wrapperCommands[strings.ToLower(head)] {
			return seg
		}
		rest, rstart, _, ok := nextToken(seg, hend)
		if !ok {
			// 包装器后无目标：剥无可剥，保持原样（失配走审批）。
			return seg
		}
		switch strings.ToLower(head) {
		case "command":
			if rest == "-v" {
				return seg
			}
			seg = seg[rstart:]
		case "timeout":
			if strings.HasPrefix(rest, "-") {
				// timeout -k 5 x：5 是 -k 的参数还是命令无法可靠判定，不剥。
				return seg
			}
			// timeout 30 x：剥掉 wrapper 词与 DURATION token（30 / 30s / 1m）。
			seg = seg[rstart:]
			_, _, dend, ok := nextToken(seg, 0)
			if !ok {
				return seg
			}
			seg = seg[dend:]
		case "stdbuf":
			// 选项形态：-oL / -e 等以 - 开头的 token 各跳一个（MODE 参数与
			// 选项可合并写，分开写时 -o L 也各占一个 token，语义一致放行）。
			j := hend
			for {
				t, tstart, tend, ok := nextToken(seg, j)
				if !ok {
					return seg
				}
				if !strings.HasPrefix(t, "-") {
					seg = seg[tstart:]
					break
				}
				j = tend
			}
		default:
			seg = seg[rstart:]
		}
	}
}
