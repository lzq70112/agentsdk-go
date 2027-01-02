package toolbuiltin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// 票 24 #69：GBK body 必须按 charset 转码后可读，不能把乱码注入上下文。
func TestWebFetchGBKBodyDecodedByCharset(t *testing.T) {
	// "充电坠" 的 GBK 编码
	gbk := []byte{0xb3, 0xe4, 0xb5, 0xe7, 0xd7, 0xb9}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=GBK")
		_, _ = w.Write(gbk)
	}))
	defer srv.Close()
	impl := NewWebFetchTool()
	res, err := impl.Execute(context.Background(), map[string]interface{}{
		"url": srv.URL, "prompt": "read",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success || !strings.Contains(res.Output, "充电坠") {
		t.Fatalf("GBK body not decoded, output=%q", res.Output)
	}
}

// 票 24 #69：无效 UTF-8 且无 charset 声明 → 拒绝，不注入乱码。
func TestWebFetchInvalidUTF8NoCharsetRejected(t *testing.T) {
	bad := []byte{'h', 'i', 0xC3, 0x28, 'x'} // 无效 UTF-8 序列
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(bad)
	}))
	defer srv.Close()
	impl := NewWebFetchTool()
	res, err := impl.Execute(context.Background(), map[string]interface{}{
		"url": srv.URL, "prompt": "read",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success || !strings.Contains(res.Output, "not valid UTF-8") {
		t.Fatalf("expected garbled rejection, res=%+v", res)
	}
}

// 票 24 #69：含 NUL 的 body → 二进制拒绝。
func TestWebFetchNULBodyRejected(t *testing.T) {
	body := []byte{'a', 0x00, 'b'}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	impl := NewWebFetchTool()
	res, err := impl.Execute(context.Background(), map[string]interface{}{
		"url": srv.URL, "prompt": "read",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success || !strings.Contains(res.Output, "binary") {
		t.Fatalf("expected binary rejection, res=%+v", res)
	}
}

// 票 24 #69：非文本 Content-Type（如 application/octet-stream）→ 拒绝。
func TestWebFetchNonTextContentTypeRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{0x00, 0x01, 0x02})
	}))
	defer srv.Close()
	impl := NewWebFetchTool()
	res, err := impl.Execute(context.Background(), map[string]interface{}{
		"url": srv.URL, "prompt": "read",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success || !strings.Contains(res.Output, "binary/non-text") {
		t.Fatalf("expected non-text rejection, res=%+v", res)
	}
}

// 票 24 #70：超长中文名截断后仍是合法 UTF-8（不切断半个 rune）。
func TestMemorySaveChineseNameTruncationRuneSafe(t *testing.T) {
	longName := strings.Repeat("充", 100) // 100 个中文字符 = 300 字节 > 80 上限
	impl := NewMemorySaveTool(func(ctx context.Context) (string, error) {
		return t.TempDir(), nil
	})
	res, err := impl.Execute(context.Background(), map[string]interface{}{
		"name":        longName,
		"description": strings.Repeat("描述", 150), // 300 字节 > 200 上限
		"content":     "body",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	savedName, _ := res.Data.(map[string]interface{})["name"].(string)
	if !utf8.ValidString(savedName) {
		t.Fatalf("truncated name is not valid UTF-8: %q", savedName)
	}
	if got := len([]rune(savedName)); got != memorySaveMaxName {
		t.Fatalf("name rune length = %d, want %d", got, memorySaveMaxName)
	}
}
