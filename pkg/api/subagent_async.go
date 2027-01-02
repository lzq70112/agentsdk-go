package api

import (
	"fmt"
	"strings"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
)

// subagentOutputLimit 限制注入主会话的子 agent 输出长度（rune 数）。截断时
// formatTruncatedOutput 会追加恢复指引，主 agent 可用 subagent_output 工具
// 凭 sub_session_id 读取全文——截断是延迟加载，不是信息丢失。
const subagentOutputLimit = 50000

// subagentInstructionLimit 限制完成通知回显派发指令的长度（rune 数）。指令是
// 过程元数据而非汇报主体，协调者长单（数千字符级）全文回显会无谓放大父会话
// 上下文；头部任务主题足以让主 agent 关联结果与任务。截断的是派发文本的回显，
// 不影响结果本体（formatTruncatedOutput）。先定值观察，后续再考虑配置化。
const subagentInstructionLimit = 512

// truncateInstruction 收敛完成通知中的派发指令回显：超限时保留头部并追加
// 截断标记。按 rune 截断（与 subagentOutputLimit 同口径），不切多字节字符。
func truncateInstruction(instruction string) string {
	runes := []rune(strings.TrimSpace(instruction))
	if len(runes) <= subagentInstructionLimit {
		return string(runes)
	}
	return fmt.Sprintf("%s[已截断：派发指令共 %d 字符，以上为前 %d 字符]",
		string(runes[:subagentInstructionLimit]), len(runes), subagentInstructionLimit)
}

func (rt *Runtime) bindSubagentCallbacks() {
	if rt == nil || rt.opts.subMgr == nil {
		return
	}
	rt.opts.subMgr.SetMaxConcurrentBackground(rt.opts.MaxConcurrentSubagents)
	rt.opts.subMgr.SetCompletionHandler(rt.handleSubagentCompletion)
}

func (rt *Runtime) handleSubagentCompletion(status subagents.Status) {
	if rt == nil {
		return
	}
	payload := hooks.SubagentCompletePayload{
		TaskID: status.TaskID,
		Name:   strings.TrimSpace(status.Name),
		Status: completionStatus(status),
		Output: truncateString(status.Output, subagentOutputLimit),
		Error:  strings.TrimSpace(status.Error),
	}
	forwardSubagentEvent(rt.hooks, hooks.Event{
		Type:      hooks.SubagentComplete,
		SessionID: strings.TrimSpace(status.SessionID),
		Payload:   payload,
	})
	if rt.opts.DisableSubagentSummary {
		return
	}
	if err := rt.Inject(status.SessionID, Injection{
		Kind:   InjectionKindSubagentResult,
		Policy: BarrierDefer,
		Message: message.Message{
			Role:     "user",
			Content:  formatSubagentSummary(status),
			Metadata: subagentSummaryMetadata(status),
		},
	}); err != nil {
		runtimeLogger.warnf("[api:subagent] completion inject failed session=%s task=%s: %v", status.SessionID, status.TaskID, err)
	}
}

func completionStatus(status subagents.Status) string {
	if status.State == subagents.StatusError {
		return "error"
	}
	return "success"
}

func formatSubagentSummary(status subagents.Status) string {
	return formatSubagentResultMessage(status.Name, status.Instruction, completionStatus(status), status.Output, status.Error, "")
}

// formatSubagentResultMessage 拼装注入主会话 history 的子 agent 完成结果消息。
// subMgr 的同步派发与内置 subagent tool 的后台任务共用，保证文案一致。
// subSessionID 非空时，截断标记会附带 subagent_output 工具的取回指引；
// 传空（如 subMgr 链的 task id 语义不同）则只提示截断事实。
func formatSubagentResultMessage(name, instruction, status, output, errText, subSessionID string) string {
	var builder strings.Builder
	builder.WriteString("[Subagent Result: ")
	builder.WriteString(strings.TrimSpace(name))
	builder.WriteString("]\nTask: ")
	builder.WriteString(truncateInstruction(instruction))
	builder.WriteString("\nStatus: ")
	builder.WriteString(status)
	builder.WriteString("\nOutput: ")
	builder.WriteString(formatTruncatedOutput(output, subSessionID))
	if trimmed := strings.TrimSpace(errText); trimmed != "" {
		builder.WriteString("\nError: ")
		builder.WriteString(trimmed)
		// 失败子会话的历史已缓存/落盘（取消的任务不走到这里——调用方提前
		// 返回），给出续跑凭据：模型凭 ID 追问即可带完整工作记忆续跑，无需
		// 从零重派。subSessionID 为空（subMgr 链 task id 语义不同）不提示。
		if subSessionID != "" {
			builder.WriteString(fmt.Sprintf("\nResume: 该子会话的工作记忆已保留，携带 [sub_session_id: %s] 以 sub_session_id 参数追问，可带完整上下文续跑。", subSessionID))
		}
	}
	return builder.String()
}

// formatTruncatedOutput 把超限输出截断到 subagentOutputLimit 并追加截断标记：
// 主 agent 必须能明确知道输出被截、原文多大、如何取回全文，而不是靠
// "内容看起来没写完"自行猜测（截断无标记会诱发重复派发子 agent 补查）。
func formatTruncatedOutput(output, subSessionID string) string {
	runes := []rune(strings.TrimSpace(output))
	if len(runes) <= subagentOutputLimit {
		return string(runes)
	}
	var b strings.Builder
	b.WriteString(string(runes[:subagentOutputLimit]))
	fmt.Fprintf(&b, "\n[已截断：完整输出共 %d 字符，以上为前 %d 字符", len(runes), subagentOutputLimit)
	if subSessionID != "" {
		fmt.Fprintf(&b, "；可用 subagent_output 工具传 sub_session_id=%s 读取全文", subSessionID)
	}
	b.WriteString("]")
	return b.String()
}

func subagentSummaryMetadata(status subagents.Status) map[string]any {
	return subagentResultMetadata(status.TaskID, status.Name)
}

// subagentResultMetadata 标注合成消息的来源，供平台侧识别与过滤；
// synthetic 标记同时是压缩豁免凭证（见 compact_preserve.go）。
func subagentResultMetadata(taskID, name string) map[string]any {
	return map[string]any{
		metadataSynthetic:    true,
		metadataSyntheticKey: "subagent_result",
		"subagent.task_id":   taskID,
		"subagent.name":      name,
	}
}

func truncateString(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || text == "" {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}
