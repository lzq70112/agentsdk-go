package plugin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// T35 #105: 失败命令的错误信息应含 stderr。
func TestExecBashCommandErrorIncludesStderr(t *testing.T) {
	if _, err := execBashCommand("echo out-to-stderr-should-appear 1>&2 && exit 3", "", ""); err == nil {
		t.Fatal("expected error")
	} else if !strings.Contains(err.Error(), "out-to-stderr-should-appear") {
		t.Fatalf("error should contain stderr, got: %v", err)
	}
}

// T35 #105: stdout 超限被截断并带标记（Windows cmd /C 命令行长度受限，
// 用相对路径 findstr 不稳，改 cat 型：git bash/POSIX 与 cmd 均可经 here 结构；
// 此处跨平台直接用 execBashCommand 执行 "type"/"cat" 大文件不可行——改用
// 递归目录列举在两边皆可，命令串固定短）。
func TestExecBashCommandStdoutTruncated(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		b.WriteString(strings.Repeat("a", 128))
		b.WriteString("\n")
	}
	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = "type " + big
	} else {
		cmdStr = "cat " + big
	}
	out, err := execBashCommand(cmdStr, "", "")
	if err != nil {
		t.Fatalf("exec failed: %v", err)
	}
	if !strings.Contains(out, "[stdout 截断") {
		t.Fatalf("expected truncation marker, len=%d", len(out))
	}
}

// T35 #116: !{cmd} 渲染期 stdout 截断（复用 #105 上限；同样借大文件绕
// Windows 命令行长度限制）。
func TestRenderContextBashRefTruncates(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	os.WriteFile(big, []byte(strings.Repeat("b", 300*1024)+"\n"), 0o644)
	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = "type " + big
	} else {
		cmdStr = "cat " + big
	}
	c := Command{Template: "!{" + cmdStr + "}"}
	out := c.RenderContext("", "", "")
	if !strings.Contains(out, "[stdout 截断") {
		t.Fatalf("expected truncation marker in rendered output, len=%d", len(out))
	}
}

// T35 #116: 纯 @word（email 形态）不触发文件读取。
func TestRenderContextEmailNotFileRef(t *testing.T) {
	c := Command{Template: "contact user@example.com for details"}
	out := c.RenderContext("", t.TempDir(), "")
	if out != "contact user@example.com for details" {
		t.Fatalf("email must stay literal, got: %q", out)
	}
}

// T35 #116: 路径形 @ 引用仍生效。
func TestRenderContextPathFileRefStillWorks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "notes.md"), []byte("hello-notes"), 0o644)
	c := Command{Template: "see @./notes.md"}
	out := c.RenderContext("", dir, "")
	if !strings.Contains(out, "hello-notes") {
		t.Fatalf("path-form ref must still expand, got: %q", out)
	}
}

// T35 #106: download 无 ctx/timeout → 30s 超时；慢服务器用 httptest 模拟，
// 只验证请求带上 context 且超时生效（注入短超时观察错误类型）。
func TestDownloadUsesTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer srv.Close()
	defer close(block)
	start := time.Now()
	_, err := download(srv.URL)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if d := time.Since(start); d > 60*time.Second {
		t.Fatalf("download blocked %v, expected ~30s timeout", d)
	}
}

// T35 #117: marketplace Name 含路径逃逸被拒。
func TestAddMarketplaceRejectsEscapingName(t *testing.T) {
	root := t.TempDir()
	prov := filepath.Join(root, "marketplaces", "tmp-prov")
	if err := os.MkdirAll(filepath.Join(prov, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mp := `{"name": "../evil", "plugins": []}`
	os.WriteFile(filepath.Join(prov, ".claude-plugin", "marketplace.json"), []byte(mp), 0o644)
	// 直接调内部读 manifest+消毒链路：用 AddMarketplace 会 git clone，改为
	// 单测消毒函数。
	if sanitizeMarketplaceName("../evil") {
		t.Fatal("../evil must be rejected")
	}
	if sanitizeMarketplaceName("..\\evil") {
		t.Fatal("backslash traversal must be rejected")
	}
	if sanitizeMarketplaceName("a/b") {
		t.Fatal("path separator must be rejected")
	}
	if sanitizeMarketplaceName("test-mp.2") != true {
		t.Fatal("plain name must pass")
	}
}
