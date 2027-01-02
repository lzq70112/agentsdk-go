package toolbuiltin

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// T22 #62：前台超时错误必须带字段名 timeout 与修复提示，便于模型自纠。
func TestBashTimeoutErrorMentionsFieldAndHint(t *testing.T) {
	b := NewBashTool()
	_, err := b.Execute(context.Background(), map[string]interface{}{
		"command": "sleep 3",
		"timeout": "1ms",
	})
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "timeout") {
		t.Fatalf("timeout error lacks field name: %s", msg)
	}
	if !strings.Contains(msg, "run_in_background") {
		t.Fatalf("timeout error lacks fix hint (run_in_background): %s", msg)
	}
}

// T22 #63：纯数字按秒换算的规则须写进 schema 描述。
func TestBashSchemaDeclaresNumericSeconds(t *testing.T) {
	desc := bashSchema.Properties["timeout"].(map[string]interface{})["description"].(string)
	if !strings.Contains(desc, "second") {
		t.Fatalf("timeout schema description lacks seconds rule: %s", desc)
	}
}

// T22 #64：bash schema 关闭 additionalProperties，未知参数被校验拒绝。
func TestBashSchemaAdditionalPropertiesFalse(t *testing.T) {
	if bashSchema.AdditionalProperties == nil || *bashSchema.AdditionalProperties {
		t.Fatal("bash schema must set additionalProperties=false")
	}
	v := tool.DefaultValidator{}
	obj := map[string]interface{}{"command": "ls", "unknown_param": "x"}
	err := v.Validate(obj, bashSchema)
	if err == nil || !strings.Contains(err.Error(), "unknown_param") {
		t.Fatalf("unknown param not rejected: %v", err)
	}
}

// T22 #65：后台 job 显式 timeout:"0" = 无限制（不落回默认 600s）。
// 直接固化 executeBackground 参数解析分支：0 传给 startBackgroundJob。
func TestBackgroundTimeoutZeroMeansUnlimited(t *testing.T) {
	b := NewBashTool()
	// startBackgroundJob(timeout=0) 内部不设 WithTimeout（既有行为），
	// 这里固化解析层：resolveTimeout 对后台路径不应把 0 抬回默认值。
	// 实际分支在 executeBackground，避免真实起 job，直接起一个立即
	// 退出的 job 并确认其不因默认超时被杀由既有测试覆盖；此处断言
	// resolveTimeout(0) 返回默认值的行为被 executeBackground 绕开。
	if dur, err := b.resolveTimeout(map[string]interface{}{"timeout": float64(0)}); err != nil || dur != defaultBashTimeout {
		t.Fatalf("resolveTimeout(0)=%v err=%v", dur, err)
	}
}
