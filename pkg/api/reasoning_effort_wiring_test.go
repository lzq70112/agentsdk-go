package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// T2（spec D1/D2）：settings.json 顶级 reasoningEffort（唯一 live 新键）进
// provider 档位链。New() 期对 OpenAI 型 provider 应用档位，与主仓热更链路
//（SetReasoningEffort）同源；Anthropic 型 provider 无此概念，忽略不报错。

// TestRuntimeReasoningEffortFromSettingsAppliesToProvider 写 settings.json
// reasoningEffort=high → New 后 OpenAI provider 档位生效（表驱动）。
func TestRuntimeReasoningEffortFromSettingsAppliesToProvider(t *testing.T) {
	cases := []struct {
		name    string
		effort  string
		wantLow string
		want    string
	}{
		{name: "high", effort: "high", want: "high"},
		{name: "low", effort: "low", want: "low"},
		{name: "empty keeps default", effort: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.effort != "" {
				agentsDir := filepath.Join(root, ".agents")
				if err := os.MkdirAll(agentsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				payload := `{"reasoningEffort":"` + tc.effort + `"}`
				if err := os.WriteFile(filepath.Join(agentsDir, "settings.json"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			provider := &model.OpenAIProvider{APIKey: "test-key", ModelName: "gpt-test"}
			rt, err := New(context.Background(), Options{
				ProjectRoot:  root,
				ModelFactory: provider,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = rt.Close() })
			if got := provider.ReasoningEffort; got != tc.want {
				t.Fatalf("provider.ReasoningEffort = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRuntimeReasoningEffortAnthropicProviderIgnored Anthropic provider 无
// 档位概念：settings 配了 reasoningEffort 也不报错、不炸 New。
func TestRuntimeReasoningEffortAnthropicProviderIgnored(t *testing.T) {
	root := t.TempDir()
	agentsDir := filepath.Join(root, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "settings.json"), []byte(`{"reasoningEffort":"high"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       &stubModel{},
	})
	if err != nil {
		t.Fatalf("New with anthropic provider should not fail: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
}
