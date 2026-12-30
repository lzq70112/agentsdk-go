package api

// 子票 A（长线票 2026-12-30-longline-A-tools-mcp-skills）：agent 资源
// skills 维度的会话维度生效层。宿主按会话绑定的 agent 资源 pin 版本返回
// skill 放行清单（Options.SessionSkillGate），本文件承载 resolver 类型与
// 生效 helper；判定落点：
//   - skill 工具调用：runtimeToolExecutor.execute 在 deny/会话沙箱门卫旁
//     按 command 参数判定（清单外拒绝，ErrToolUseDenied 落 tool result，
//     回合不中断、模型自我纠正，与 SessionToolGate 同款）。
//   - 自动激活：executeSkills 的 Match 产物按清单过滤（filterSkillMatches），
//     清单外技能不进入自动激活。
//
// 收窄语义（只减不放）：清单只表达「该会话允许哪些 skill」；skill 工具
// 本身保留在工具列表（工具面收窄走 ToolWhitelist 既有机制，本门卫不碰），
// skill 清单段保持全量（KV 前缀跨会话不分叉）。nil 函数或返回 nil 清单 =
// 该会话未绑定（零收窄，行为与机制引入前逐字节一致）。子 runtime 经
// BaseOptions 结构体拷贝天然继承（与 SessionSandboxPolicy 同款）。

import (
	"sort"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
)

// SessionSkillGateResolver 按会话返回 skill 放行清单（小写归一集合）：
// nil 函数或返回 nil = 该会话未绑定 agent 资源或未配置 skills 维度
// （零收窄，回归红线）。
type SessionSkillGateResolver func(sessionID string) map[string]struct{}

// skillToolName 是 skill 工具注册名（pkg/api/tool_registration.go 注册）。
const skillToolName = "skill"

// filterSkillMatches 按会话清单过滤自动激活产物：allowed 为 nil 时全量
// 保留（未绑定会话零收窄）；清单外技能不进入自动激活。
func filterSkillMatches(matches []skills.Activation, allowed map[string]struct{}) []skills.Activation {
	if len(allowed) == 0 {
		return matches
	}
	out := make([]skills.Activation, 0, len(matches))
	for _, m := range matches {
		if m.Skill == nil {
			continue
		}
		if _, ok := allowed[strings.ToLower(m.Skill.Definition().Name)]; ok {
			out = append(out, m)
		}
	}
	return out
}

// sortedSkillAllowlist 排序列出清单（拒绝文案的可诊断附注）。
func sortedSkillAllowlist(allowed map[string]struct{}) []string {
	names := make([]string, 0, len(allowed))
	for name := range allowed {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// whitelistAllows 判定白名单是否放行工具注册名：精确命中放行；`mcp__<server>__`
// 形态的前缀条目（agent 资源 MCP server 维度的展开形态，长线票子票 A）按
// 中缀包含匹配——`mcp__<server>__<tool>` 注册名命中其 server 前缀条目。
func whitelistAllows(whitelist map[string]struct{}, canon string) bool {
	if _, ok := whitelist[canon]; ok {
		return true
	}
	for entry := range whitelist {
		if strings.Contains(entry, "__") && strings.HasPrefix(canon, entry) {
			return true
		}
	}
	return false
}
