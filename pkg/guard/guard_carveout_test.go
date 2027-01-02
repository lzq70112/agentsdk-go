package guard

import "testing"

// 票 H（carve-out）：.agents/ 整树保护中放行 .agents/tmp 草稿子树——临时
// 草稿目录是工作流高频写入面（du 重定向、大目录清理），拦截摩擦大于保护
// 价值；.agents 配置与扩展定义面（settings/agents/commands/skills）与
// history 仍保护。glob 形态（.agents/tmp*）目标面不可判定，保持宁严不
// carve-out。
func TestAgentsTmpCarveOut(t *testing.T) {
	g := New(t.TempDir(), nil)

	// 放行：写工具落草稿子树。
	if reason, hit := g.Evaluate("write", map[string]any{"file_path": ".agents/tmp/out.txt"}); hit {
		t.Fatalf("write .agents/tmp/out.txt 不应命中保护面: %s", reason)
	}
	// 放行：重定向写草稿子树（今日 charger 摩擦场景）。
	if reason, hit := g.Evaluate("bash", map[string]any{"command": "du -sm /x > .agents/tmp/du.txt"}); hit {
		t.Fatalf("重定向写 .agents/tmp 不应命中: %s", reason)
	}
	// 放行：清理草稿目录（目录本体与子树）。
	if reason, hit := g.Evaluate("bash", map[string]any{"command": "rm -rf .agents/tmp"}); hit {
		t.Fatalf("rm -rf .agents/tmp 不应命中: %s", reason)
	}
	if reason, hit := g.Evaluate("bash", map[string]any{"command": "rm -rf .agents/tmp/sub"}); hit {
		t.Fatalf("rm -rf .agents/tmp/sub 不应命中: %s", reason)
	}
	// 放行：tee 写命令族落草稿子树。
	if reason, hit := g.Evaluate("bash", map[string]any{"command": "echo x | tee .agents/tmp/out.txt"}); hit {
		t.Fatalf("tee 写 .agents/tmp 不应命中: %s", reason)
	}
	// 放行：深层绝对路径形态（工作目录内）。
	if reason, hit := g.Evaluate("bash", map[string]any{"command": "du -sm /x > " + g.workdir + "/.agents/tmp/du.txt"}); hit {
		t.Fatalf("绝对路径重定向写 .agents/tmp 不应命中: %s", reason)
	}

	// 仍保护：.agents 配置面。
	if _, hit := g.Evaluate("write", map[string]any{"file_path": ".agents/settings.yaml"}); !hit {
		t.Fatal("write .agents/settings.yaml 应仍命中保护面")
	}
	if _, hit := g.Evaluate("bash", map[string]any{"command": "du -sm /x > .agents/settings.yaml"}); !hit {
		t.Fatal("重定向写 .agents/settings.yaml 应仍命中")
	}
	if _, hit := g.Evaluate("bash", map[string]any{"command": "echo x | tee .agents/settings.yaml"}); !hit {
		t.Fatal("tee 写 .agents/settings.yaml 应仍命中")
	}
	// 仍保护：.agents 整树与 history 子树删除。
	if _, hit := g.Evaluate("bash", map[string]any{"command": "rm -rf .agents"}); !hit {
		t.Fatal("rm -rf .agents 应仍命中")
	}
	if _, hit := g.Evaluate("bash", map[string]any{"command": "rm -rf .agents/history"}); !hit {
		t.Fatal("rm -rf .agents/history 应仍命中")
	}
	// 仍保护：.claude 同款目录不受 carve-out 影响（对齐面回归）。
	if _, hit := g.Evaluate("write", map[string]any{"file_path": ".claude/settings.json"}); !hit {
		t.Fatal("write .claude/settings.json 应仍命中保护面")
	}
	// 宁严不 carve-out：glob 目标面不可判定。
	if _, hit := g.Evaluate("bash", map[string]any{"command": "rm -rf .agents/tmp*"}); !hit {
		t.Fatal("glob rm -rf .agents/tmp* 应仍命中（宁严）")
	}
}
