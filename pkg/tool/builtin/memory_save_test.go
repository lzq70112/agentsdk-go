package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestMemorySaveTool(t *testing.T) (*MemorySaveTool, string) {
	t.Helper()
	dir := t.TempDir()
	return NewMemorySaveTool(func(context.Context) (string, error) { return dir, nil }), dir
}

// memory_save 是记忆写入的专用通道：经工具落桶（不走文件 write，断手会话
// 可用）、frontmatter 契约齐全、同主题名覆盖更新、永不删除——与后台抽取
// 同一条存储口径，这是它存在的意义。
func TestMemorySaveToolExecute(t *testing.T) {
	t.Run("saves topic file with frontmatter", func(t *testing.T) {
		tool, dir := newTestMemorySaveTool(t)
		res, err := tool.Execute(context.Background(), map[string]interface{}{
			"name":        "deploy watermark check",
			"description": "换血部署前必须确认线程水位 running=0",
			"content":     "部署 charger 前先查 /api/sessions?kind=thread 的 running/queued，连续 3 次为 0 才动手。",
			"type":        "feedback",
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !res.Success {
			t.Fatalf("expected success, got %+v", res)
		}
		want := filepath.Join(dir, "deploy-watermark-check.md")
		data, readErr := os.ReadFile(want)
		if readErr != nil {
			t.Fatalf("topic file not written: %v", readErr)
		}
		text := string(data)
		for _, wantPart := range []string{
			"---\n", "name: deploy-watermark-check\n",
			"description: 换血部署前必须确认线程水位 running=0\n", "type: feedback\n",
			"---\n\n", "连续 3 次为 0 才动手",
		} {
			if !strings.Contains(text, wantPart) {
				t.Fatalf("file should contain %q, got:\n%s", wantPart, text)
			}
		}
		if !strings.HasSuffix(text, "\n") {
			t.Fatalf("file should end with newline, got %q", text[len(text)-10:])
		}
		if !strings.Contains(res.Output, "saved") {
			t.Fatalf("output should report saved, got %q", res.Output)
		}
	})

	t.Run("updates in place on same name", func(t *testing.T) {
		tool, dir := newTestMemorySaveTool(t)
		ctx := context.Background()
		if _, err := tool.Execute(ctx, map[string]interface{}{
			"name": "deploy-check", "description": "v1", "content": "one", "type": "project",
		}); err != nil {
			t.Fatalf("first save: %v", err)
		}
		res, err := tool.Execute(ctx, map[string]interface{}{
			"name": "deploy-check", "description": "v2 refined", "content": "two",
		})
		if err != nil {
			t.Fatalf("second save: %v", err)
		}
		entries, _ := os.ReadDir(dir)
		mdCount := 0
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".md") {
				mdCount++
			}
		}
		if mdCount != 1 {
			t.Fatalf("same name must update one file, found %d md files", mdCount)
		}
		data, _ := os.ReadFile(filepath.Join(dir, "deploy-check.md"))
		if !strings.Contains(string(data), "v2 refined") || !strings.Contains(string(data), "two") {
			t.Fatalf("file should hold updated content, got:\n%s", data)
		}
		if !strings.Contains(string(data), "type: reference") {
			t.Fatalf("omitted type should default to reference, got:\n%s", data)
		}
		if !strings.Contains(res.Output, "updated") {
			t.Fatalf("output should report updated, got %q", res.Output)
		}
	})

	t.Run("rejects invalid type", func(t *testing.T) {
		tool, _ := newTestMemorySaveTool(t)
		_, err := tool.Execute(context.Background(), map[string]interface{}{
			"name": "x", "description": "d", "content": "c", "type": "secret",
		})
		if err == nil || !strings.Contains(err.Error(), "user/feedback/project/reference") {
			t.Fatalf("invalid type must be rejected with enum hint, got %v", err)
		}
	})

	t.Run("rejects name without letters or digits", func(t *testing.T) {
		tool, _ := newTestMemorySaveTool(t)
		for _, bad := range []string{"", "   ", "!!!", "../..", "--"} {
			if _, err := tool.Execute(context.Background(), map[string]interface{}{
				"name": bad, "description": "d", "content": "c",
			}); err == nil {
				t.Fatalf("name %q must be rejected", bad)
			}
		}
	})

	t.Run("name sanitization blocks path escape", func(t *testing.T) {
		tool, dir := newTestMemorySaveTool(t)
		if _, err := tool.Execute(context.Background(), map[string]interface{}{
			"name": `..\evil\name`, "description": "d", "content": "c",
		}); err != nil {
			t.Fatalf("sanitized name should save, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "..", "evil", "name.md")); err == nil {
			t.Fatalf("file must not escape the bucket directory")
		}
		if _, err := os.Stat(filepath.Join(dir, "evil-name.md")); err != nil {
			t.Fatalf("sanitized sibling file missing: %v", err)
		}
	})

	t.Run("description newlines collapse to spaces", func(t *testing.T) {
		tool, dir := newTestMemorySaveTool(t)
		if _, err := tool.Execute(context.Background(), map[string]interface{}{
			"name": "multi-line", "description": "line one\nline two\r\nline three", "content": "c",
		}); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		data, _ := os.ReadFile(filepath.Join(dir, "multi-line.md"))
		if strings.Contains(string(data), "line one\nline two") {
			t.Fatalf("description must be single-line in frontmatter, got:\n%s", data)
		}
		if !strings.Contains(string(data), "description: line one line two line three\n") {
			t.Fatalf("description should collapse to spaces, got:\n%s", data)
		}
	})

	t.Run("disabled memory errors clearly", func(t *testing.T) {
		tool := NewMemorySaveTool(nil)
		_, err := tool.Execute(context.Background(), map[string]interface{}{
			"name": "x", "description": "d", "content": "c",
		})
		if err == nil || !strings.Contains(err.Error(), "memory is disabled") {
			t.Fatalf("nil bucketDir must report disabled, got %v", err)
		}
	})

	t.Run("chinese name is preserved as filename", func(t *testing.T) {
		tool, dir := newTestMemorySaveTool(t)
		if _, err := tool.Execute(context.Background(), map[string]interface{}{
			"name": "部署 水位检查", "description": "d", "content": "c",
		}); err != nil {
			t.Fatalf("chinese name should save, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "部署-水位检查.md")); err != nil {
			t.Fatalf("chinese topic file missing: %v", err)
		}
	})
}

// 票 12：memory_save 写域并入密钥扫描——密钥样本不落盘（与 write/edit 的
// 记忆写守卫同一共享规则集 pkg/tool.SecretPatterns，两域口径一致）。
func TestMemorySaveToolRejectsSecrets(t *testing.T) {
	cases := []struct {
		name    string
		content string
		rule    string
	}{
		{"aws key", "our key AKIAIOSFODNN7EXAMPLE rotate monthly", "aws_access_key_id"},
		{"github token", "token ghp_0123456789abcdefghijklmnopqrstuvwxyz in ci", "github_token"},
		{"credential assignment", `password = "AbCdEf0123456789AbCdEf0123456789AbCdEf01"`, "credential_assignment"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----", "private_key_block"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool, dir := newTestMemorySaveTool(t)
			res, err := tool.Execute(context.Background(), map[string]interface{}{
				"name":        "leaky note",
				"description": "should never land",
				"content":     tc.content,
			})
			if err == nil {
				t.Fatalf("secret content must be rejected")
			}
			if res != nil && res.Success {
				t.Fatalf("result must not report success")
			}
			if !strings.Contains(err.Error(), tc.rule) {
				t.Fatalf("error should name rule %q, got %q", tc.rule, err.Error())
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Fatalf("nothing must be written to the bucket, found %d entries", len(entries))
			}
		})
	}
}
