package api

// 票 03 前置（SDK 侧）：会话权限档位与 allowRules 的按会话解析回调。
// 宿主（im-robot）是单 runtime 承载多会话，静态 permissionMode /
// SessionAllowRules 无法表达「会话 meta 各自不同」；两个回调让宿主按
// sessionID（含 sub-* 子会话回退解析后的父策略）现解析注入。
// nil 回调或返回空值 = 未配置，行为与既有静态面完全一致（回归底线）。

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// newSessionPermRuntime 构造带会话回调的测试 runtime（bash 可用、无审批桥
// ——需审批即拒绝，用错误文案区分「转审批被拒」与「直通」）。
func newSessionPermRuntime(t *testing.T, mm *recordingMockModel, opts func(*Options)) *Runtime {
	t.Helper()
	o := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{
				DefaultMode: "askBeforeRunningTools",
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	}
	if opts != nil {
		opts(&o)
	}
	rt, err := New(context.Background(), o)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	t.Cleanup(func() { rt.Close() })
	return rt
}


// runBashTurnCurl 驱动一回合：模型发起非只读 bash curl 调用后结束。
func runBashTurnCurl(t *testing.T, rt *Runtime, sessionID string) string {
	t.Helper()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.com"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt.opts.Model = mm
	if _, err := rt.Run(context.Background(), Request{SessionID: sessionID, Prompt: "跑一下"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" {
					return tc.Result
				}
			}
		}
	}
	t.Fatal("bash result not found")
	return ""
}

// runBashTurn 驱动一回合：模型发起 bash echo 调用后结束。返回该调用的 tool
// result 文本，供断言「转审批被拒」或「直通输出」。
func runBashTurn(t *testing.T, rt *Runtime, sessionID string) string {
	t.Helper()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "echo hi"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt.opts.Model = mm
	if _, err := rt.Run(context.Background(), Request{SessionID: sessionID, Prompt: "跑一下"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" {
					return tc.Result
				}
			}
		}
	}
	t.Fatal("no bash tool result observed")
	return ""
}

// TestSessionPermModeResolverOverridesStatic 会话回调优先于静态档位：
// 静态面是 runtime 级基线，会话 meta 的档位必须能覆盖它——否则单 runtime
// 多会话部署下所有会话被静态值一刀切（防后门票的根因）。
func TestSessionPermModeResolverOverridesStatic(t *testing.T) {
	rt := newSessionPermRuntime(t, nil, func(o *Options) {
		o.SessionPermMode = func(string) string { return "bypassPermissions" }
	})
	rt.opts.permissionMode = "askBeforeRunningTools"
	// 静态档位本应拦截；回调按会话放行。
	rt.opts.SessionPermMode = func(sessionID string) string {
		if sessionID == "s-pm1" {
			return "bypassPermissions"
		}
		return ""
	}
	res := runBashTurn(t, rt, "s-pm1")
	if !strings.Contains(res, "hi") {
		t.Fatalf("会话回调返回 bypass 时 echo 应直通，got: %s", res)
	}
}

// TestSessionPermModeFallbackToStatic 回调为 nil / 返回空串时回落静态档位：
// 未配置会话零行为变化是本票回归底线。
func TestSessionPermModeFallbackToStatic(t *testing.T) {
	rt := newSessionPermRuntime(t, nil, nil)
	res := runBashTurn(t, rt, "s-pm2")
	// 票 05 官方对齐：echo 属只读命令集，ask 档直通（approval 语义改用
	// 非只读 curl 命令在 TestSessionAllowRulesResolverMiss 验证）。
	if strings.Contains(res, "approval") && !strings.Contains(res, "hi") {
		t.Fatalf("nil 回调回落静态 ask 档位，只读 echo 应直通，got: %s", res)
	}
}

// TestSessionAllowRulesResolverHit 会话 allowRules 回调命中即免审批：
// 静态档位要求审批，但会话规则放行该命令——审批卡「始终放行」（票 06）的
// 生效路径，静态 SessionAllowRules 无能为力（New 期一次性编译）。
func TestSessionAllowRulesResolverHit(t *testing.T) {
	rt := newSessionPermRuntime(t, nil, func(o *Options) {
		o.SessionAllowRulesResolver = func(string) []string { return []string{"Bash(curl:*)"} }
	})
	res := runBashTurnCurl(t, rt, "s-ar1")
	if strings.Contains(res, "approval") || strings.Contains(res, "denied") {
		t.Fatalf("会话 allowRules 命中应免审批直通，got: %s", res)
	}
}

// TestSessionAllowRulesResolverMiss 会话规则不命中仍走档位审批。
func TestSessionAllowRulesResolverMiss(t *testing.T) {
	rt := newSessionPermRuntime(t, nil, func(o *Options) {
		o.SessionAllowRulesResolver = func(string) []string { return []string{"Bash(ssh:*)"} }
	})
	res := runBashTurnCurl(t, rt, "s-ar2")
	if !strings.Contains(res, "approval") {
		t.Fatalf("allowRules 不命中时 bash 应仍转审批，got: %s", res)
	}
}

// TestSessionPermModeSubSessionKey 回调收到的 sessionID 是真实请求会话 ID
// （含 sub-* 前缀原样透传）：宿主靠它做 sub-* 剥前缀回退解析——SDK 在此
// 做任何改写都会破坏宿主的父会话解析约定。
func TestSessionPermModeSubSessionKey(t *testing.T) {
	var gotMode, gotRules string
	rt := newSessionPermRuntime(t, nil, func(o *Options) {
		o.SessionPermMode = func(id string) string { gotMode = id; return "bypassPermissions" }
		o.SessionAllowRulesResolver = func(id string) []string { gotRules = id; return nil }
	})
	runBashTurn(t, rt, "parent-123-sub-abc")
	if gotMode != "parent-123-sub-abc" || gotRules != "parent-123-sub-abc" {
		t.Fatalf("回调应收到原始 sub-* sessionID, mode key=%q rules key=%q", gotMode, gotRules)
	}
}
