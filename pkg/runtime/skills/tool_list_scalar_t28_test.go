package skills

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// 票 T28/#91：ToolList 标量非字符串类型（int/bool）应拒绝并报错，不得
// 静默收进清单（如 allowed-tools: 42 或 true）。
func TestToolListRejectsScalarNonString(t *testing.T) {
	type wrapper struct {
		Allowed ToolList `yaml:"allowed-tools"`
	}

	for _, raw := range []string{"allowed-tools: 42", "allowed-tools: true", "allowed-tools: 3.14"} {
		var cfg wrapper
		if err := yaml.Unmarshal([]byte(raw), &cfg); err == nil {
			t.Fatalf("%q 应报错（标量非字符串拒绝）", raw)
		}
	}

	// 合法标量（字符串/逗号分隔）仍接受。
	var ok wrapper
	if err := yaml.Unmarshal([]byte("allowed-tools: read, edit"), &ok); err != nil {
		t.Fatalf("合法字符串标量被拒: %v", err)
	}
	if len(ok.Allowed) != 2 {
		t.Fatalf("unexpected list %v", ok.Allowed)
	}
}
