package guard

import "testing"

// 票 T03：guard 对 PowerShell 写/删 cmdlet 的覆盖（#3）与 notebookedit
// notebook_path 键回落（#4）。对照 Claude Code 标准：写/删类操作不论 shell
// 方言与工具键名，落保护路径必须走同一审批面。

func TestGuardPowerShellDeleteFamily(t *testing.T) {
	g := New("E:\\work\\proj", nil)
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"Remove-Item 全名", "Remove-Item .claude/settings.json", true},
		{"Remove-Item 大小写变体", "remove-item .CLAUDE/settings.json", true},
		{"别名 ri", "ri .env", true},
		{"别名 del", "del .claude/settings.json", true},
		{"别名 erase", "erase .bashrc", true},
		{"别名 rd", "rd .claude", true},
		{"删除普通文件不拦", "Remove-Item build.log", false},
		{"Get-Content 只读不误拦", "Get-Content .claude/settings.json", false},
		{"组合段命中", "Get-Content a.txt; Remove-Item .claude/settings.json", true},
	}
	for _, tc := range cases {
		if _, got := g.Evaluate("powershell", map[string]any{"command": tc.cmd}); got != tc.want {
			t.Errorf("%s: Evaluate(%q) hit=%v want %v", tc.name, tc.cmd, got, tc.want)
		}
	}
}

func TestGuardPowerShellWriteFamily(t *testing.T) {
	g := New("E:\\work\\proj", nil)
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"Set-Content 全名", "Set-Content .claude/settings.json '{}'", true},
		{"Set-Content 别名 sc", "sc .claude/settings.json x", true},
		{"Out-File", "echo x | Out-File .claude/settings.json", true},
		{"New-Item", "New-Item .claude/agents/foo.json", true},
		{"New-Item 别名 ni", "ni .env", true},
		{"Add-Content", "Add-Content .bashrc 'alias x'", true},
		{"Add-Content 别名 ac", "ac .gitconfig x", true},
		{"Copy-Item", "Copy-Item a.json .claude/settings.json", true},
		{"Copy-Item 别名 copy", "copy a.json .claude/settings.json", true},
		{"Move-Item", "Move-Item tmp.json .claude/settings.json", true},
		{"Move-Item 别名 mi", "mi tmp.json .claude/settings.json", true},
		{"写普通文件不拦", "Set-Content build.log x", false},
		{"Get-Content 只读不误拦", "Get-Content .claude/settings.json", false},
	}
	for _, tc := range cases {
		if _, got := g.Evaluate("powershell", map[string]any{"command": tc.cmd}); got != tc.want {
			t.Errorf("%s: Evaluate(%q) hit=%v want %v", tc.name, tc.cmd, got, tc.want)
		}
	}
}

func TestGuardNotebookPathFallback(t *testing.T) {
	g := New("E:\\work\\proj", nil)
	// #4：notebookedit 仅含 notebook_path（真实参数键，官方 Required）指向
	// 保护路径时必须触发审批——修复前两个键都取不到，零拦截。
	params := map[string]any{"notebook_path": "E:\\work\\proj\\.claude\\run.ipynb"}
	if _, got := g.Evaluate("notebookedit", params); !got {
		t.Fatalf("notebookedit notebook_path 保护路径未触发审批")
	}
	// 非保护路径不拦。
	if _, got := g.Evaluate("notebookedit", map[string]any{"notebook_path": "E:\\work\\proj\\nb.ipynb"}); got {
		t.Fatalf("notebookedit 普通路径被误拦")
	}
	// 键优先级：file_path 优先于 notebook_path。
	if _, got := g.Evaluate("notebookedit", map[string]any{"file_path": "nb.ipynb", "notebook_path": "E:\\work\\proj\\.claude\\run.ipynb"}); got {
		t.Fatalf("file_path 命中非保护路径时不应回落 notebook_path")
	}
}
