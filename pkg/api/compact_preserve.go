package api

import (
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 压缩豁免的边界约定：带 synthetic 标记的消息是平台注入的环境事实（子 agent
// 结果、系统提醒等），微压缩路径中不修剪（见 micro_compact.go）；全量压缩
// 路径（阈值压缩、反应式压缩）中**一并折进摘要**——按类型永久豁免会使长寿
// 会话的注入消息只进不出（charger 2026-12-07 生产事故：18 条 subagent_result
// + 27 条未打标的唤醒通知占掉 96% 体积，压缩空转震荡、回合 300+ 轮不收敛）。
// 新的注入路径（见注入路由）写入 history 时必须带上该标记：微压缩靠它豁免
// 修剪，全量压缩靠它进入摘要输入。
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

// isRealUserMessage 判定消息是否为真实用户消息：user 角色且非平台注入的
// 合成消息。它是微压缩回合边界定位的锚点（最后一条真实 user 消息即当前
// 回合起点），因此全量压缩**保留 PreserveCount 条最近原文**时天然把最新
// 锚点留在窗口内；更早的 user 消息折进摘要（第 6 段逐条转述）。锚被摘要
// 吃掉后微压缩会失去保护边界——该状态下微压缩自锁不触发（见
// micro_compact.go 的无锚防护），空间回收由全量压缩断崖式水位兜底。
func isRealUserMessage(msg message.Message) bool {
	return msg.Role == "user" && !isSyntheticMessage(msg)
}
