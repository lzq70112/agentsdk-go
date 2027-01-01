package toolbuiltin

import (
	"strings"
	"testing"
)

// 票 13 GA-S3-06：read 行截断按字节切，CJK（多字节 UTF-8）长行会在字节边界
// 被切开产生半个字符（乱码 + 误导后续 token 估算）。修后截断必须落在 rune
// 边界上：截断结果可以逐 rune 解码且不含 U+FFFD。
func TestReadLineTruncationNeverSplitsRune(t *testing.T) {
	r := NewReadTool()
	// 中文字符 3 字节：maxLineLength=2000 不是 3 的倍数，字节切必产生半字符。
	long := strings.Repeat("汉", 900) // 2700 字节
	got, truncated := r.applyLineTruncation(long)
	if !truncated {
		t.Fatal("expected truncation")
	}
	for i, ru := range got {
		if ru == 0xFFFD {
			t.Fatalf("truncated output contains U+FFFD at rune index %d (byte-split CJK)", i)
		}
	}
	if !strings.HasSuffix(got, " ...(truncated)") {
		t.Fatalf("expected truncation suffix, got %q", got[len(got)-30:])
	}
	// ASCII 边界行为不变：恰好 max 字节不截断，超一字节即截断。
	exact := strings.Repeat("a", 2000)
	if got, truncated := r.applyLineTruncation(exact); truncated || got != exact {
		t.Fatalf("exact-length line must not be truncated")
	}
}

// 票 13 GA-S3-07（webfetch）：未闭合 <script> 此前把 start 之后的全部原文
// 原样保留进文本管道（脚本内容泄漏进模型上下文）。修后 fail-closed：无闭合
// 丢弃开标签之后的内容。
func TestWebFetchHTMLToTextDropsUnclosedScript(t *testing.T) {
	html := "<html><body><p>hello</p><script>alert('secret')" + "</body></html>"
	got := webFetchHTMLToText(html)
	if strings.Contains(got, "alert") || strings.Contains(got, "secret") {
		t.Fatalf("unclosed script content leaked into text: %q", got)
	}
	if !strings.Contains(got, "hello") {
		t.Fatalf("content before script must survive: %q", got)
	}
}

// 同缺陷的 O(n²) 面：ToLower 只在入口做一次，修复不引入重复扫描退化
// （行为锁：正常闭合 script/style 剥离结果不变）。
func TestWebFetchHTMLToTextClosedBlocksUnchanged(t *testing.T) {
	html := "<p>a</p><script>x=1</script><style>.y{}</style><p>b</p>"
	got := webFetchHTMLToText(html)
	if strings.Contains(got, "x=1") || strings.Contains(got, ".y") {
		t.Fatalf("closed script/style must be removed: %q", got)
	}
	if !strings.Contains(got, "a") || !strings.Contains(got, "b") {
		t.Fatalf("surrounding text must survive: %q", got)
	}
}
