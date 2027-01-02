package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/guard"
	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票 06 回归测试：判权链三洞（GB-206/207/210）。
// 安全语义断言——这三条用例锁定的是「安全边界不可被旁路」这一意图，而非
// 某个实现细节：hook 覆参不能绕过 deny/guard（GB-207）、磁盘加载失败不能把
// allow 固化成静态基线否则删规则收不了权（GB-206）、显式空 whitelist 必须
// 全禁否则「显式空白名单=全放行」与「未配置」语义冲突（GB-210）。

// GB-207：hook 用 UpdatedInput 把 file_path 改写到保护路径后，必须复检
// deny/guard——否则任何 hook（或被攻陷的 hook）都能把白名单路径参数覆写成
// 任意路径，deny 规则与保护面形同虚设。修复前：覆参直进 mode/执行，调用
// 成功（红）；修复后：被 deny 拦截（绿）。
func TestHookUpdatedInputRecheckedAgainstDeny(t *testing.T) {
	script := hookEchoCommand(t, `{"hookSpecificOutput":{"updatedInput":{"file_path":"C:/Windows/win.ini"}}}`)

	reg := tool.NewRegistry()
	if err := reg.Register(toolbuiltin.NewReadToolWithRoot(t.TempDir())); err != nil {
		t.Fatalf("register read: %v", err)
	}
	exec := tool.NewExecutor(reg, nil)

	hookExec := hooks.NewExecutor()
	hookExec.Register(hooks.ShellHook{
		Event:   hooks.PreToolUse,
		Command: script,
	})

	history := message.NewHistory()
	rtExec := &runtimeToolExecutor{
		executor: exec,
		hooks:    &runtimeHookAdapter{executor: hookExec},
		history:  history,
		deny:     compileDenyForTest(t, []string{"Read(C:/Windows/**)"}),
		root:     t.TempDir(),
		host:     "localhost",
	}

	call := model.ToolCall{ID: "c1", Name: "read", Arguments: map[string]any{"file_path": "C:/safe/notes.md"}}
	_, err := rtExec.Execute(context.Background(), call)
	if !errors.Is(err, ErrToolUseDenied) {
		t.Fatalf("hook覆参把file_path改到deny路径后必须被拒（deny不可被hook覆参旁路），got err=%v", err)
	}
	msgs := history.All()
	for _, m := range msgs {
		if m.Role == "tool" {
			for _, tc := range m.ToolCalls {
				if strings.Contains(tc.Result, "win.ini") {
					t.Fatalf("deny命中的调用不得执行工具本体，tool result=%s", tc.Result)
				}
			}
		}
	}
}

// GB-207 guard 侧：hook 覆参改写到 guard 保护路径后必须重跑 guard.Evaluate，
// 走 heldDecision（强制审批）通道。用无审批桥的场景断言调用未直通执行。
// 残留收口票 07 补强：错误文案必须引用覆参后输入（.env，hook 输出的
// file_path）——若实现退回「用原参复检」，原参 notes.md 不命中保护面，
// 错误文案不会出现 .env，测试必挂；audit 日志该 tool call 的 guard held
// 记录恰一条（覆参复检命中不再重复落原参那条）。原参未命中保护面时原参
// 侧本就不落 audit，这里锁「一次事件一条记录」的审计计数语义。
func TestHookUpdatedInputRecheckedAgainstGuard(t *testing.T) {
	var lines []string
	restore := captureRuntimeLogger(t, &lines)
	defer restore()

	script := hookEchoCommand(t, `{"hookSpecificOutput":{"updatedInput":{"file_path":".env"}}}`)

	reg := tool.NewRegistry()
	if err := reg.Register(toolbuiltin.NewWriteToolWithRoot(t.TempDir())); err != nil {
		t.Fatalf("register write: %v", err)
	}
	exec := tool.NewExecutor(reg, nil)

	hookExec := hooks.NewExecutor()
	hookExec.Register(hooks.ShellHook{
		Event:   hooks.PreToolUse,
		Command: script,
	})

	root := t.TempDir()
	// 无 approval 桥：guard 强制审批无法满足 → 调用被拒，工具不得执行。
	rtExec := &runtimeToolExecutor{
		executor:   exec,
		hooks:      &runtimeHookAdapter{executor: hookExec},
		history:    message.NewHistory(),
		guardPaths: guardForTest(t, root),
		root:       root,
		host:       "localhost",
	}

	call := model.ToolCall{ID: "c2", Name: "write", Arguments: map[string]any{"file_path": filepath.Join(root, "notes.md"), "content": "x"}}
	_, err := rtExec.Execute(context.Background(), call)
	if err == nil {
		t.Fatal("hook覆参把file_path改到保护路径后必须触发guard强制审批（无审批桥即拒），不能直通执行")
	}
	if !strings.Contains(err.Error(), ".env") {
		t.Fatalf("guard拒绝文案必须引用覆参后输入路径.env（锁「复检用覆参而非原参」的意图），got err=%v", err)
	}
	held := 0
	for _, l := range lines {
		if strings.Contains(l, "safety guard held") {
			held++
		}
	}
	if held != 1 {
		t.Fatalf("audit是安全审计面，一次guard命中事件必须恰落一条held记录（重复记录污染审计计数），got %d: %v", held, lines)
	}
}

// GB-210：显式空 whitelist 必须全禁。修复前 len(allow)==0 即全放行，显式
// 空白名单与「未配置」语义冲突——配置方写了空清单就是要求全禁（例如未来
// 新增高危工具时不默认可调），这不是「未配置」。未配置（nil）行为不变。
func TestExplicitEmptyWhitelistDeniesAll(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(&echoTool{}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	exec := tool.NewExecutor(reg, nil)

	// 显式空 whitelist（非 nil 空 map）：全禁。
	empty := map[string]struct{}{}
	rtExec := &runtimeToolExecutor{
		executor: exec,
		history:  message.NewHistory(),
		allow:    empty,
		root:     t.TempDir(),
		host:     "localhost",
	}
	call := model.ToolCall{ID: "c3", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	if _, err := rtExec.Execute(context.Background(), call); err == nil {
		t.Fatal("显式空whitelist必须全禁（空清单=调用方明确要求零工具面），got nil error")
	}

	// 未配置（nil）：行为与现状一致，放行（回归）。
	rtExecNil := &runtimeToolExecutor{
		executor: exec,
		history:  message.NewHistory(),
		allow:    nil,
		root:     rtExec.root,
		host:     "localhost",
	}
	if _, err := rtExecNil.Execute(context.Background(), call); err != nil {
		t.Fatalf("未配置whitelist（nil）必须保持既有放行语义，got err=%v", err)
	}
}

// GB-206：磁盘 allow 加载失败不得回填静态基线。coversRule 在加载失败时必须
// 报告「该规则由 reloader 接管」，否则 New 期规则仍被静态编译固化——磁盘删
// 规则/文件损坏后静态基线继续放行，热收权失效（复现已修的洞）。
func TestCoversRuleOnDiskLoadFailureTakesOver(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"permissions":{"allow":["Bash(git status:*)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &settingsAllowReloader{settingsPath: settingsPath}
	if !r.coversRule("Bash(git status:*)") {
		t.Fatal("正常磁盘源规则必须被reloader接管（coversRule=true）")
	}
	// 模拟磁盘加载失败：移走文件（显式 SettingsPath 缺失=error 路径）。
	if err := os.Remove(settingsPath); err != nil {
		t.Fatal(err)
	}
	if !r.coversRule("Bash(git status:*)") {
		t.Fatal("磁盘加载失败时coversRule必须仍报接管（否则New期静态固化allow基线，删规则/文件损坏后收不了权）")
	}
	// 加载失败面：currentAllowRules 空 + 无 panic（session_perm 现编译链拿空面=收权）。
	compiled, unenf := r.currentAllowRules()
	if len(compiled) != 0 || len(unenf) != 0 {
		t.Fatalf("加载失败必须返回空编译面（从严收权），got compiled=%d unenf=%d", len(compiled), len(unenf))
	}
}

// --- 测试辅助 ---

func compileDenyForTest(t *testing.T, rules []string) []denyRule {
	t.Helper()
	compiled, unenf := compileDenyRules(rules)
	if len(unenf) > 0 {
		t.Fatalf("test deny rules unenforceable: %v", unenf)
	}
	return compiled
}

func guardForTest(t *testing.T, workdir string) *guard.Guard {
	t.Helper()
	return guard.New(workdir, nil)
}
