package toolbuiltin

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestBashToolLargeOutputSavedToFile 特性锁定：输出超过预览阈值时返回
// 引用文本 + 全量文件路径，文件内容完整可读——直写 fd 重构的前后行为契约。
func TestBashToolLargeOutputSavedToFile(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)

	res, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "yes x | head -c 200000",
		"workdir": dir,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.Contains(res.Output, "Output saved") {
		t.Fatalf("expected output reference, got %q", res.Output)
	}
	data := res.Data.(map[string]interface{})
	path, ok := data["output_file"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		t.Fatalf("expected output_file in data: %v", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("expected output file on disk: %v", err)
	}
	if info.Size() < 150000 {
		t.Fatalf("expected full output persisted (~200000 bytes), got %d", info.Size())
	}
}

// TestBashToolDiskLimitKillsProcess 磁盘上限：输出累计超过上限时杀树止损，
// 已产出内容保留在盘并随错误报告路径。上限 64KB、命令以 64KB/100ms 持续
// 产出且总量无界——若上限不生效，命令跑到 timeout（30s）后报 timeout 而非
// disk limit，断言即失败。timeout 同时兜底树杀失效场景，测试不会挂死。
func TestBashToolDiskLimitKillsProcess(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	bashTool.SetMaxDiskOutputBytes(64 * 1024)

	res, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "while true; do head -c 65536 /dev/zero; sleep 0.1; done",
		"workdir": dir,
		"timeout": 30,
	})
	gotOutput := ""
	if res != nil {
		gotOutput = res.Output
	}
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "disk limit") {
		t.Fatalf("expected disk limit error, got err=%v output=%q", err, gotOutput)
	}
	data := res.Data.(map[string]interface{})
	path, ok := data["output_file"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		t.Fatalf("expected output_file reported on overflow: %v", data)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("expected persisted output preserved on overflow: %v", statErr)
	}
}
