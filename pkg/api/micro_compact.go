package api

import (
	"fmt"
	"strings"
	"unicode/utf8"

	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

const microCompactToolResultPrefix = "[output truncated, "

func (c *compactor) maybeMicroCompact(hist *message.History) bool {
	if c == nil || hist == nil || !c.cfg.Enabled || c.cfg.MicroPreserveCount <= 0 {
		return false
	}

	snapshot := hist.All()
	if len(snapshot) <= c.cfg.MicroPreserveCount+defaultMicroTriggerBuffer {
		return false
	}

	cut := len(snapshot) - c.cfg.MicroPreserveCount
	// 回合边界：切点不得越过当前回合起点（最后一条真实 user 消息）。当前
	// 回合内的工具结果被压成占位符后，模型会在同一回合内反复重读同一文件
	// 而空转；对齐 comate preserve_turn 语义——回合内的工作材料在回合结束
	// 前原样保留，只修剪更早回合的历史。
	// 扫描不到真实 user 消息（如全量压缩把用户输入折进摘要后的历史）时
	// 没有可靠边界，直接不压：把无锚状态下的一切都当旧历史压掉，恰恰会
	// 压光当前回合的工作材料（2026-12-02 生产事故根因）；空间回收交由
	// 全量压缩兜底——它把 user/synthetic 一并折进摘要，压缩后水位断崖
	// 下降，微压缩在此窗口内本也无必要。
	turnStart := -1
	for i := len(snapshot) - 1; i >= 0; i-- {
		if isRealUserMessage(snapshot[i]) {
			turnStart = i
			break
		}
	}
	if turnStart < 0 {
		return false
	}
	if turnStart < cut {
		cut = turnStart
	}
	if cut <= 0 {
		return false
	}
	changed := false
	for i := 0; i < cut; i++ {
		if isSyntheticMessage(snapshot[i]) {
			continue // 环境事实类合成消息原样保留，不参与微压缩修剪
		}
		if microCompactMessage(&snapshot[i]) {
			changed = true
		}
	}
	if !changed {
		return false
	}

	hist.Replace(snapshot)
	return true
}

func microCompactMessage(msg *message.Message) bool {
	if msg == nil {
		return false
	}

	changed := false
	if msg.ReasoningContent != "" {
		msg.ReasoningContent = ""
		changed = true
	}

	if len(msg.ContentBlocks) > 0 {
		blocks := msg.ContentBlocks[:0]
		removed := false
		for _, block := range msg.ContentBlocks {
			if block.Type == message.ContentBlockImage || block.Type == message.ContentBlockDocument {
				removed = true
				continue
			}
			blocks = append(blocks, block)
		}
		if removed {
			msg.ContentBlocks = append([]message.ContentBlock(nil), blocks...)
			if len(msg.ContentBlocks) == 0 {
				msg.ContentBlocks = nil
			}
			changed = true
		}
	}

	if msg.Role != "tool" {
		return changed
	}

	for i := range msg.ToolCalls {
		result := msg.ToolCalls[i].Result
		if strings.TrimSpace(result) == "" || isMicroCompactedToolResult(result) || isOffloadedToolResult(result) {
			continue
		}
		msg.ToolCalls[i].Result = truncatedToolResult(result)
		changed = true
	}
	return changed
}

// isOffloadedToolResult 判定 bash 输出溢写占位符（pkg/tool/builtin
// formatBashOutputReference）。占位符携带落盘路径与头尾预览，再截断会把
// 路径截掉、模型永远拿不回全文。按前缀判定即可：退出码注释会拼在占位符
// 尾部，不能要求 "]" 结尾。
func isOffloadedToolResult(result string) bool {
	return strings.HasPrefix(result, toolbuiltin.BashOutputReferencePrefix)
}

func truncatedToolResult(result string) string {
	return fmt.Sprintf("[output truncated, %d chars]", utf8.RuneCountInString(result))
}

func isMicroCompactedToolResult(result string) bool {
	return strings.HasPrefix(result, microCompactToolResultPrefix) && strings.HasSuffix(result, " chars]")
}
