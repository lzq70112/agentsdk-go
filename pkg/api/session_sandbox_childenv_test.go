package api

// 长线票子票 B 遗留补接：SessionSandboxPolicy.ChildEnvAllowlist 的 per-session
// 生效——bash 调用执行前把会话策略的名单段落到 bash 实例的会话级覆盖；策略
// 未绑定/未配置该段时清覆盖回落全局名单（pin 版本漂移/解绑不留残留）。名单
// 过滤行为端到端锚定在 builtin 层（TestBashChildEnvAllowlistPerSession）。

import (
	"testing"

	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

func TestSessionChildEnvAllowlistAppliedPerSession(t *testing.T) {
	bash := toolbuiltin.NewBashTool()
	exec := newSandboxGateTestExecutor(t, func(sessionID string) *SessionSandboxPolicy {
		if sessionID == "session-sbx01" {
			return &SessionSandboxPolicy{ChildEnvAllowlist: []string{"AGENTSDK_TEST_PUBLIC"}}
		}
		return nil
	})
	exec.bashTool = bash

	// 绑定会话：名单段落地为会话级覆盖。
	exec.applySessionChildEnvAllowlist()
	got := bash.SessionChildEnvAllowlist("session-sbx01")
	if len(got) != 1 || got[0] != "AGENTSDK_TEST_PUBLIC" {
		t.Fatalf("session override = %v, want [AGENTSDK_TEST_PUBLIC]", got)
	}
	// 其他会话不受该覆盖影响。
	if o := bash.SessionChildEnvAllowlist("session-other"); o != nil {
		t.Fatalf("other session override = %v, want nil", o)
	}

	// 未绑定会话执行前清覆盖（不留残留）。
	exec.sessionID = "session-other"
	exec.applySessionChildEnvAllowlist()
	if o := bash.SessionChildEnvAllowlist("session-other"); o != nil {
		t.Fatalf("unbound session override = %v, want nil", o)
	}

	// 策略返回但未配置 ChildEnvAllowlist 段：同样清覆盖回落全局名单。
	exec.sessionID = "session-sbx01"
	exec.sessionSandbox = func(string) *SessionSandboxPolicy {
		return &SessionSandboxPolicy{BashAllowlist: []string{"git *"}}
	}
	exec.applySessionChildEnvAllowlist()
	if o := bash.SessionChildEnvAllowlist("session-sbx01"); o != nil {
		t.Fatalf("unconfigured override = %v, want nil", o)
	}
}
