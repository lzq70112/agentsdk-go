package toolbuiltin

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestBashOutputSpoolFinalizeReferenceCarriesPreview 固化占位符契约：路径 +
// 大小 + 头尾预览 + 取回指引。预览让模型不读回文件就能判断结果走向（测试
// 失败摘要、报错栈通常在尾部），防"占位符无信息 → 重跑工具"的循环。
func TestBashOutputSpoolFinalizeReferenceCarriesPreview(t *testing.T) {
	filler := strings.Repeat("m", 2000)
	spool := newBashOutputSpool(2, t.TempDir())
	if spool.initErr != nil {
		t.Fatalf("init: %v", spool.initErr)
	}
	stdout := "first-line\n" + filler + "\nlast-line\n"
	if _, err := spool.stdoutFile.WriteString(stdout); err != nil {
		t.Fatalf("write stdout: %v", err)
	}

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if path == "" {
		t.Fatal("expected persisted path")
	}
	if !strings.HasPrefix(out, BashOutputReferencePrefix) {
		t.Fatalf("expected reference prefix, got %q", out[:50])
	}
	if !strings.Contains(out, "bytes)") {
		t.Fatalf("expected size in reference, got %q", out)
	}
	if !strings.Contains(out, "--- head ---\nfirst-line\n") {
		t.Fatalf("expected head preview with first line, got %q", out)
	}
	if !strings.Contains(out, "--- tail ---\nlast-line") {
		t.Fatalf("expected tail preview with last line, got %q", out)
	}
	if !strings.Contains(out, "read tool") {
		t.Fatalf("expected read-back guidance, got %q", out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if want := "first-line\n" + filler + "\nlast-line"; string(data) != want {
		t.Fatalf("unexpected persisted content: %q", string(data)[:60])
	}
}

// TestBashOutputSpoolRedactsSecretsOnPersist 固化脱敏语义（对齐 comate 的
// offload 脱敏）：落盘文件与占位符预览都不得携带原始密钥。
func TestBashOutputSpoolRedactsSecretsOnPersist(t *testing.T) {
	spool := newBashOutputSpool(2, t.TempDir())
	if spool.initErr != nil {
		t.Fatalf("init: %v", spool.initErr)
	}
	stdout := strings.Repeat("Authorization: Bearer abcdefgh12345678\napi_key = ab12cd34ef56gh78\n", 3)
	if _, err := spool.stdoutFile.WriteString(stdout); err != nil {
		t.Fatalf("write stdout: %v", err)
	}

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted file: %v", err)
	}
	for _, where := range []struct {
		name string
		text string
	}{{"placeholder", out}, {"persisted file", string(data)}} {
		if strings.Contains(where.text, "abcdefgh12345678") || strings.Contains(where.text, "ab12cd34ef56gh78") {
			t.Fatalf("%s carries raw secret: %q", where.name, where.text[:120])
		}
		if !strings.Contains(where.text, "[REDACTED]") {
			t.Fatalf("%s missing redaction marker: %q", where.name, where.text[:120])
		}
	}
}

// TestRedactSecretsPatterns 锁定脱敏规则的边界：真实密钥形态替换，普通配置
// （max_tokens=16384）与英文词（Bearer authentication）不误伤。
func TestRedactSecretsPatterns(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bearer", "Authorization: Bearer abcdefgh12345678", "Authorization: Bearer [REDACTED]"},
		{"openai-style", "key: sk-abcdefghijklmnop1234", "key: [REDACTED]"},
		{"github", "token ghp_" + strings.Repeat("a1", 18) + " end", "token [REDACTED] end"},
		{"slack", "xoxb-123456789012-abcdef", "[REDACTED]"},
		{"aws", "AKIAIOSFODNN7EXAMPLE", "[REDACTED]"},
		{"key-value-quoted", `password: "hello12345"`, `password: [REDACTED]`},
		{"numeric-config", "max_tokens=16384", "max_tokens=16384"},
		{"prose-word", "use Bearer authentication flow", "use Bearer authentication flow"},
		{"plain-text", "hello world", "hello world"},
	}
	for _, tc := range cases {
		if got := redactSecrets(tc.in); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestBashToolOffloadPlaceholderGuidanceAndPreview 工具级端到端：大输出经
// Execute 返回带预览与指引的占位符，盘上文件完整可读回。
func TestBashToolOffloadPlaceholderGuidanceAndPreview(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)

	res, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "seq 1 50000",
		"workdir": dir,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.HasPrefix(res.Output, BashOutputReferencePrefix) {
		t.Fatalf("expected offload reference, got %q", res.Output[:80])
	}
	if !strings.Contains(res.Output, "--- head ---\n1\n") {
		t.Fatalf("expected head preview starting at line 1, got %q", res.Output)
	}
	if !strings.Contains(res.Output, "\n50000") {
		t.Fatalf("expected tail preview ending at last line, got %q", res.Output)
	}
	if !strings.Contains(res.Output, "use offset/limit") {
		t.Fatalf("expected pagination guidance, got %q", res.Output)
	}
	data := res.Data.(map[string]interface{})
	path, ok := data["output_file"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		t.Fatalf("expected output_file in data: %v", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("expected persisted file: %v", err)
	}
	if info.Size() < 200000 {
		t.Fatalf("expected full output persisted (~300KB), got %d", info.Size())
	}
}
