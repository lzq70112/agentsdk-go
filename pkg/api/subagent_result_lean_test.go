package api

import (
	"context"
	"strings"
	"testing"
	"time"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
)

// TestFormatSubagentResultMessage_InstructionEchoLean 验证完成通知对派发指令
// 回显的收敛（票 inject-result-lean）：指令是过程元数据，协调者长单（数千字符
// 级）全文回显会无谓放大父会话上下文——汇报主体是 Output 段，指令段须收敛到
// 常量上限且保留头部任务主题（父会话模型据此关联结果与任务），结果本体不受影响。
func TestFormatSubagentResultMessage_InstructionEchoLean(t *testing.T) {
	t.Parallel()

	const sentinel = "TAIL-SENTINEL-DO-NOT-ECHO"
	long := strings.Repeat("a", 100000) + sentinel
	msg := formatSubagentResultMessage("analyzer", long, "success", "report-body", "", "sub-1")

	if strings.Contains(msg, sentinel) {
		t.Fatalf("instruction echoed in full; tail must be dropped: ...%s", tailOf(msg, 120))
	}
	start := strings.Index(msg, "Task: ") + len("Task: ")
	end := strings.Index(msg, "\nStatus: ")
	if start < 0 || end <= start {
		t.Fatalf("Task segment not found: %s", tailOf(msg, 120))
	}
	if got := len([]rune(msg[start:end])); got >= 100000 {
		t.Fatalf("instruction segment not lean: %d runes", got)
	}
	if !strings.Contains(msg, "已截断") {
		t.Fatalf("truncation marker missing: ...%s", tailOf(msg, 120))
	}
	if !strings.Contains(msg, "\nOutput: report-body") {
		t.Fatalf("result body must stay intact: ...%s", tailOf(msg, 120))
	}
}

// 中文多字节指令截断不得切出非法 UTF-8（表现为 U+FFFD）。
func TestFormatSubagentResultMessage_InstructionTruncationKeepsRuneBoundary(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("任", 1000) // 3000 字节
	msg := formatSubagentResultMessage("analyzer", long, "success", "out", "", "")
	if strings.Contains(msg, "\uFFFD") {
		t.Fatal("truncation split a multi-byte rune")
	}
	if !strings.Contains(msg, strings.Repeat("任", subagentInstructionLimit)) {
		t.Fatal("truncated instruction head mismatch")
	}
}

// 短指令场景行为不变：原文完整回显，无截断标记。
func TestFormatSubagentResultMessage_ShortInstructionUnchanged(t *testing.T) {
	t.Parallel()

	msg := formatSubagentResultMessage("analyzer", "inspect repo", "success", "out", "", "")
	want := "[Subagent Result: analyzer]\nTask: inspect repo\nStatus: success\nOutput: out"
	if !strings.HasPrefix(msg, want) {
		t.Fatalf("short instruction path changed: %q", msg)
	}
	if strings.Contains(msg, "已截断") {
		t.Fatalf("short instruction must not be marked truncated: %q", msg)
	}
}

// TestRuntimeInjectsSubagentResultWithLeanInstruction 走完整注入链：后台子任务
// 完成 → handleSubagentCompletion → Inject history，注入消息中的派发指令段被
// 收敛、结果完整。
func TestRuntimeInjectsSubagentResultWithLeanInstruction(t *testing.T) {
	t.Parallel()

	mgr := subagents.NewManager()
	if err := mgr.Register(subagents.Definition{Name: "worker"}, subagents.HandlerFunc(func(ctx context.Context, subCtx subagents.Context, req subagents.Request) (subagents.Result, error) {
		return subagents.Result{Output: "done"}, nil
	})); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	rt := &Runtime{
		opts:      Options{subMgr: mgr},
		histories: newHistoryStore(4, nil),
		hooks:     hooks.NewExecutor(),
	}
	rt.bindSubagentCallbacks()

	history, err := rt.histories.Get("sess")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	history.Append(message.Message{Role: "user", Content: "start"})

	const sentinel = "TAIL-SENTINEL-DO-NOT-ECHO"
	instruction := strings.Repeat("b", 100000) + sentinel
	if _, err := mgr.DispatchAsync(subagents.WithContext(context.Background(), subagents.Context{SessionID: "sess"}), "worker", instruction); err != nil {
		t.Fatalf("DispatchAsync: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for history.Len() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if history.Len() != 2 {
		t.Fatalf("history len = %d, want 2", history.Len())
	}
	last, ok := history.Last()
	if !ok {
		t.Fatal("expected injected history message")
	}
	if strings.Contains(last.Content, sentinel) {
		t.Fatalf("injected message echoes full instruction: ...%s", tailOf(last.Content, 120))
	}
	if !strings.Contains(last.Content, "已截断") || !strings.Contains(last.Content, "\nOutput: done") {
		t.Fatalf("injected message missing marker or result: ...%s", tailOf(last.Content, 120))
	}
}
