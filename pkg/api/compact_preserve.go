package api

import (
	"fmt"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 压缩优先级约定：带 synthetic 标记的消息是平台注入的环境事实（子 agent
// 结果、系统提醒等），在任意压缩路径（主动压缩、反应式压缩、微压缩）中
// 原样保留、永不压缩。防的事故：长会话压缩后 agent 不知道自己收到过什么
// 注入事实（"压缩后失忆"）。新的注入路径（见注入路由）写入 history 时
// 必须带上该标记，即自动获得豁免。
// 真实用户消息（非 synthetic 的 user）在全量压缩路径中同样原文保留（超长
// 截断）：它们是用户意图的原文凭证，更是微压缩回合边界的定位锚点；锚被
// 摘要吃掉后微压缩会失去保护边界（见 partitionProtected 注释）。微压缩
// 本身不删改 user 消息文本，无需额外处理。
const (
	metadataSynthetic    = "api.synthetic"
	metadataSyntheticKey = "api.synthetic_type"
	// metadataTimestamp 是消息写入会话历史时打的时间戳（UnixMilli）：
	// user/assistant 消息在 runLoop Append 时写入，注入消息在 Inject 时写入。
	// 上层（如 IM Admin UI）据此渲染时间分隔线；旧历史无此键时上层降级不显示。
	metadataTimestamp = "api.timestamp"
)

// MetadataTimestamp 导出消息时间戳的 Metadata 键（值约定见 metadataTimestamp），
// 供宿主从读取的历史消息中取时间渲染，避免跨仓库复制字符串字面量。
const MetadataTimestamp = metadataTimestamp

// isSyntheticMessage 判定消息是否为平台注入的合成消息（环境事实类）。
func isSyntheticMessage(msg message.Message) bool {
	if msg.Metadata == nil {
		return false
	}
	flag, ok := msg.Metadata[metadataSynthetic].(bool)
	return ok && flag
}

// maxPreservedUserChars 是全量压缩时真实 user 消息原文保留的单条上限：
// 保留原文的目的是保住回合锚点与用户意图凭证（用户消息相对工具输出体量
// 可忽略），不是无限留存粘贴内容；超过上限按前缀截断并标注总量。
const maxPreservedUserChars = 4000

// isRealUserMessage 判定消息是否为真实用户消息：user 角色且非平台注入的
// 合成消息。它是微压缩回合边界定位的锚点（最后一条真实 user 消息即当前
// 回合起点），因此全量压缩必须保证历史中始终存在至少一条。
func isRealUserMessage(msg message.Message) bool {
	return msg.Role == "user" && !isSyntheticMessage(msg)
}

// truncateProtectedUser 截断超长的受保护用户消息（只动副本的 Content，
// 截断标记对齐微压缩工具占位符的风格，rune 计数保证中文安全）。
func truncateProtectedUser(m message.Message) message.Message {
	runes := []rune(m.Content)
	if len(runes) <= maxPreservedUserChars {
		return m
	}
	m.Content = string(runes[:maxPreservedUserChars]) +
		fmt.Sprintf("\n[...user message truncated, %d chars total]", len(runes))
	return m
}

// partitionProtected 把待压缩区间的消息分成三组，各自保持原有相对顺序：
//   - preserve：原文回填上下文。环境事实类合成消息 + 真实用户消息（超长
//     截断）。合成消息豁免防"压缩后失忆"；真实 user 消息豁免防回合锚点被
//     摘要吃掉（锚丢失后微压缩的回合边界失效，会把当前回合的工具结果压成
//     占位符，诱发模型重读空转，2026-12-02 生产事故根因）。
//   - rest：assistant/tool 消息，是"有没有可摘要内容"的判据——区间里只有
//     user/synthetic 时不值得调摘要模型。
//   - summaryInput：rest 与真实 user 原文按原序交错，送摘要模型的输入。
//     user 原文随行是因为九段摘要的第 6 段要求逐条转述用户消息，不给原文
//     会逼摘要模型凭空编造；摘要输入是临时请求，不占最终上下文。
func partitionProtected(msgs []message.Message) (preserve, rest, summaryInput []message.Message) {
	for i := range msgs {
		m := msgs[i]
		switch {
		case isSyntheticMessage(m):
			preserve = append(preserve, m)
		case isRealUserMessage(m):
			preserve = append(preserve, truncateProtectedUser(m))
			summaryInput = append(summaryInput, m)
		default:
			rest = append(rest, m)
			summaryInput = append(summaryInput, m)
		}
	}
	return preserve, rest, summaryInput
}
