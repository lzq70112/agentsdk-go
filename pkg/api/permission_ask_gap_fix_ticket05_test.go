package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
)

// 票 05（gap-fix #13）核心测试：ask 规则面的编译、匹配与磁盘现读。
// execute() 内的接线点（runtime_tool_executor.go，票 06 文件域）未落——
// 待协调者扩票面后补 5 行（补丁见实现笔记）；下列测试覆盖接线所需核心语义。

// TestCompileAskRulesSameGrammarAsAllow：ask 与 allow 同语法面，裸工具名与
// selector 规则可编译；畸形 selector 归 unenforceable 告警（不静默吞）。
func TestCompileAskRulesSameGrammarAsAllow(t *testing.T) {
	compiled, unenf := compileAskRules([]string{"Bash", "Bash(git push:*)", "Read(src/**)", "Bash( "})
	if len(compiled) != 3 {
		t.Fatalf("compiled = %d, want 3", len(compiled))
	}
	if len(unenf) != 1 {
		t.Fatalf("unenforceable = %v, want 1 (malformed)", unenf)
	}
	if compiled[0].kind != allowBare || compiled[1].kind != allowPrefix || compiled[2].kind != allowFilePath {
		t.Fatalf("unexpected kinds: %d %d %d", compiled[0].kind, compiled[1].kind, compiled[2].kind)
	}
}

// TestMatchAskHitTriggersApproval：ask 规则命中（第三态信号，非 allow 非
// deny）。deny > ask 的前置由 execute 顺序保证（matchDeny 先行短路），此处
// 断言 deny 规则对同一调用同样命中。
func TestMatchAskHitTriggersApproval(t *testing.T) {
	ask, _ := compileAskRules([]string{"Bash(git push:*)"})
	if _, hit := matchAsk(ask, "bash", map[string]any{"command": "git push origin main"}, ""); !hit {
		t.Fatal("ask rule should hit git push command")
	}
	if _, hit := matchAsk(ask, "bash", map[string]any{"command": "git status"}, ""); hit {
		t.Fatal("ask rule should not hit unrelated command")
	}
	deny, _ := compileDenyRules([]string{"Bash(git push:*)"})
	if _, hit := matchDeny(deny, "bash", map[string]any{"command": "git push origin main"}, ""); !hit {
		t.Fatal("deny rule should hit same command (deny evaluated before ask)")
	}
}

// TestMatchAskFilePathSelectorDefaultPathHold：文件路径工具的 ask selector，
// 缺省路径口径与票 04 allow/deny 对齐结果一致（缺省从严——path 为空不命中
// 即转审批）；显式 path 在范围内才命中。
func TestMatchAskFilePathSelectorDefaultPathHold(t *testing.T) {
	ask, unenf := compileAskRules([]string{"Write(production/**)"})
	if len(unenf) != 0 {
		t.Fatalf("unexpected unenforceable: %v", unenf)
	}
	root := t.TempDir()
	if _, hit := matchAsk(ask, "write", map[string]any{"file_path": ""}, root); hit {
		t.Fatal("ask file-path rule must not hit on default (empty) path")
	}
	if _, hit := matchAsk(ask, "write", map[string]any{"file_path": filepath.Join(root, "production", "a.yaml")}, root); !hit {
		t.Fatal("ask file-path rule should hit explicit path in scope")
	}
}

// TestAskRulesForDiskSettings：askRulesFor 现读磁盘 settings 的
// Permissions.Ask（与 allow 面票 06 现读同源、显式 SettingsPath 覆盖顺序）。
func TestAskRulesForDiskSettings(t *testing.T) {
	root := t.TempDir()
	settingsPath := filepath.Join(root, ".agents", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"permissions":{"ask":["Bash(git push:*)"],"allow":["Bash(git status)"]}}`
	if err := os.WriteFile(settingsPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &settingsAllowReloader{settingsPath: settingsPath}
	exec := &runtimeToolExecutor{settingsAllowReload: r}
	compiled, unenf := exec.askRulesFor()
	if len(unenf) != 0 {
		t.Fatalf("unexpected unenforceable: %v", unenf)
	}
	if len(compiled) != 1 {
		t.Fatalf("ask compiled = %d, want 1 (only ask section, not allow)", len(compiled))
	}
	if _, hit := matchAsk(compiled, "bash", map[string]any{"command": "git push origin main"}, ""); !hit {
		t.Fatal("ask rule from disk settings should hit")
	}

	// 无 reloader（纯内存配置调用方）：空面，零行为变化。
	execNoRel := &runtimeToolExecutor{}
	if c, u := execNoRel.askRulesFor(); c != nil || u != nil {
		t.Fatalf("askRulesFor without reloader = %v / %v, want nil/nil", c, u)
	}
}

// TestAskRulesForLoaderLayered：显式 SettingsPath 缺省时经 SettingsLoader
// 分层源（project 层 .agents/settings.json）解析 ask。
func TestAskRulesForLoaderLayered(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"permissions":{"ask":["Read(.env)"]}}`
	if err := os.WriteFile(filepath.Join(root, ".agents", "settings.json"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	loader := &config.SettingsLoader{ProjectRoot: root}
	r := &settingsAllowReloader{loader: loader}
	exec := &runtimeToolExecutor{settingsAllowReload: r}
	compiled, unenf := exec.askRulesFor()
	if len(unenf) != 0 {
		t.Fatalf("unexpected unenforceable: %v", unenf)
	}
	if len(compiled) != 1 {
		t.Fatalf("ask compiled = %d, want 1", len(compiled))
	}
	if _, hit := matchAsk(compiled, "read", map[string]any{"file_path": filepath.Join(root, ".env")}, root); !hit {
		t.Fatal("layered loader ask rule should hit")
	}
}
