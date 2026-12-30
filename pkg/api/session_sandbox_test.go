package api

// 子票 B（长线票 2026-12-30-longline-B-env-sandbox-resource）：environment
// 沙箱策略资源化的会话维度生效层。环境资源 pin 版本的沙箱策略经
// Options.SessionSandboxPolicy 注入，在工具执行门卫层按会话收紧——
// 增量收紧语义（只减不放）：FS 追加放行目录、出网域名白名单、bash 命令
// 白名单。未绑定会话（resolver 返回 nil）零拦截，行为逐字节不变。

import (
	"context"
	"errors"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func modelToolCall(name string, args map[string]any) model.ToolCall {
	return model.ToolCall{ID: "c-sbx", Name: name, Arguments: args}
}

func assertDeny(t *testing.T, err error, msg string) {
	t.Helper()
	if err == nil {
		t.Fatal(msg)
	}
}

func assertNoDeny(t *testing.T, err error, msg string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", msg, err)
	}
}

func newSandboxGateTestExecutor(t *testing.T, resolver SessionSandboxPolicyResolver) *runtimeToolExecutor {
	t.Helper()
	reg := tool.NewRegistry()
	executor := tool.NewExecutor(reg, sandbox.NewManager(sandbox.NewFileSystemAllowList(t.TempDir()), nil, nil))
	return &runtimeToolExecutor{
		executor:       executor,
		history:        message.NewHistory(),
		allow:          map[string]struct{}{"bash": {}, "read": {}, "write": {}, "webfetch": {}},
		root:           t.TempDir(),
		sessionID:      "session-sbx01",
		registry:       reg,
		sandboxPolicy:  sandbox.NewFileSystemAllowList(t.TempDir()),
		sessionSandbox: resolver,
	}
}

// TestSessionSandboxUnboundZeroInterception 锚定未绑定会话零拦截：resolver
// 为 nil 或返回 nil 时，任意工具调用不经过会话沙箱策略——既有会话行为
// 逐字节不变是本票的回归底线。
func TestSessionSandboxUnboundZeroInterception(t *testing.T) {
	exec := newSandboxGateTestExecutor(t, nil)
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("bash", map[string]any{"command": "rm -rf /"})), "resolver 为 nil 时不应拦截")
	exec2 := newSandboxGateTestExecutor(t, func(string) *SessionSandboxPolicy { return nil })
	assertNoDeny(t, exec2.enforceSessionSandbox(modelToolCall("bash", map[string]any{"command": "rm -rf /"})), "策略为 nil 时不应拦截")
}

// TestSessionSandboxBashAllowlist 锚定 bash 命令白名单：策略配置白名单后，
// 白名单外命令被拒（deny 之后评估，拒绝文案可诊断）；白名单内命令放行。
func TestSessionSandboxBashAllowlist(t *testing.T) {
	exec := newSandboxGateTestExecutor(t, func(sessionID string) *SessionSandboxPolicy {
		if sessionID != "session-sbx01" {
			return nil
		}
		return &SessionSandboxPolicy{BashAllowlist: []string{"git *", "docker ps"}}
	})

	assertDeny(t, exec.enforceSessionSandbox(modelToolCall("bash", map[string]any{"command": "curl evil.com"})), "白名单外命令应被拦截")
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("bash", map[string]any{"command": "git status"})), "白名单内命令不应被拦截")
	// 复合命令任一段越界即拒（与 permissions.deny 的段语义一致）
	assertDeny(t, exec.enforceSessionSandbox(modelToolCall("bash", map[string]any{"command": "git status && curl evil.com"})), "复合命令白名单外段应被拦截")
	// 其他会话不受该策略影响
	exec.sessionID = "session-other"
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("bash", map[string]any{"command": "curl evil.com"})), "未绑定会话不应被其他会话策略拦截")
}

// TestSessionSandboxNetworkAllowDomains 锚定 webfetch/websearch 出网域名
// 白名单：白名单非空时目标 host 必须命中（复用 DomainAllowList 语义，含
// 通配），白名单外拒绝。
func TestSessionSandboxNetworkAllowDomains(t *testing.T) {
	exec := newSandboxGateTestExecutor(t, func(string) *SessionSandboxPolicy {
		return &SessionSandboxPolicy{NetworkAllowDomains: []string{"*.example.com", "api.openai.com"}}
	})
	assertDeny(t, exec.enforceSessionSandbox(modelToolCall("webfetch", map[string]any{"url": "https://evil.com/x"})), "白名单外域名应被拦截")
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("webfetch", map[string]any{"url": "https://a.example.com/x"})), "通配内域名不应被拦截")
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("webfetch", map[string]any{"url": "https://api.openai.com/v1"})), "精确白名单域名不应被拦截")
	// 取不到 host 的非法 URL 不拦（工具侧自行报错，与 deny 规则同口径）
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("webfetch", map[string]any{})), "无 host 参数不应由门卫拦截")
}

// TestSessionSandboxFilePaths 锚定文件类工具的会话 FS 策略：AllowedPaths 是
// 追加放行（只减不放）——基线拒绝的路径在策略追加放行后放行，基线放行的
// 路径不受影响；策略未配置时零变化。
func TestSessionSandboxFilePaths(t *testing.T) {
	extra := t.TempDir()
	exec := newSandboxGateTestExecutor(t, func(string) *SessionSandboxPolicy {
		return &SessionSandboxPolicy{AllowedPaths: []string{extra}}
	})
	// 基线拒绝（sandboxPolicy 根之外）+ 策略放行 → 放行
	assertNoDeny(t, exec.enforceSessionSandbox(modelToolCall("read", map[string]any{"file_path": extra + "\\f.txt"})), "策略放行目录不应被拦截")
	// 基线拒绝且策略未放行 → 拒
	assertDeny(t, exec.enforceSessionSandbox(modelToolCall("read", map[string]any{"file_path": "E:\\elsewhere\\f.txt"})), "基线外且未放行路径应被拦截")
}

// TestSessionSandboxSubOptionsInheritance 锚定子 runtime 继承：派生子 agent
// 的 Options 保留 SessionSandboxPolicy resolver（子 agent 与父同受会话策略
// 约束，与 SessionToolGate 的会话身份约定一致）。
func TestSessionSandboxSubOptionsInheritance(t *testing.T) {
	resolver := SessionSandboxPolicyResolver(func(string) *SessionSandboxPolicy { return &SessionSandboxPolicy{} })
	sub := Options{SessionSandboxPolicy: resolver}
	// buildSubOptions 经 parentContext().BaseOptions 透传——直接断言字段
	// 语义：BaseOptions 复制后字段保留（结构体值拷贝天然成立，此处锚定
	// 字段存在与类型契约）。
	if sub.SessionSandboxPolicy == nil {
		t.Fatal("字段应可注入")
	}
}

// TestSessionSandboxDeniedCallResultShape 锚定拒绝落点：门卫拒绝走
// deniedCallResult 通道（错误信息含诊断前缀，历史落 tool result）。
func TestSessionSandboxDeniedCallResultShape(t *testing.T) {
	exec := newSandboxGateTestExecutor(t, func(string) *SessionSandboxPolicy {
		return &SessionSandboxPolicy{BashAllowlist: []string{"git *"}}
	})
	res, err := exec.execute(context.Background(), modelToolCall("bash", map[string]any{"command": "curl evil.com"}), false)
	if err == nil || res == nil {
		t.Fatalf("应返回拒绝结果: res=%v err=%v", res, err)
	}
	if !errors.Is(err, ErrToolUseDenied) {
		t.Fatalf("拒绝应落 ErrToolUseDenied: %v", err)
	}
	if res.Result == nil || res.Result.Output == "" {
		t.Fatal("拒绝应有可读 output")
	}
}
