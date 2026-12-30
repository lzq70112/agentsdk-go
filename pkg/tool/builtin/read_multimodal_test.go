package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 04 验收：Read 一个 PNG 返回图像块注入（复用 view_image 的处理断言口径）。
func TestReadImageInjectsArtifact(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pic.png"), viewImageTinyPNG(t, 4, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "pic.png"})
	if err != nil {
		t.Fatalf("read image: %v", err)
	}
	if !res.Success || len(res.Images) != 1 {
		t.Fatalf("expected one injected image, success=%v images=%d", res.Success, len(res.Images))
	}
	img := res.Images[0]
	if img.MediaType != "image/png" || img.Data == "" {
		t.Fatalf("unexpected artifact: mediaType=%q dataLen=%d", img.MediaType, len(img.Data))
	}
	if res.Data.(map[string]interface{})["media_type"] != "image/png" {
		t.Fatalf("data media_type mismatch: %v", res.Data)
	}
}

// 票 04 验收：vision 不可用模型下 Read 图片有明确拒绝文案（不重试）。
func TestReadImageVisionDisabled(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pic.png"), viewImageTinyPNG(t, 4, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)
	rt.SetVisionEnabled(false)
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "pic.png"})
	if err != nil {
		t.Fatalf("vision-disabled read must be a soft refusal, got error: %v", err)
	}
	if res.Success || res.Output != readVisionDisabledMsg {
		t.Fatalf("unexpected refusal: success=%v output=%q", res.Success, res.Output)
	}
}

// 票 04 验收：Read 一个含文本层的 PDF 返回可读文本；扫描版（无文本层）
// PDF 返回明确提示而非乱码。
func TestReadPDFTextAndScanned(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "doc.pdf"), buildTextLayerPDF(t), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "doc.pdf"})
	if err != nil {
		t.Fatalf("read pdf: %v", err)
	}
	if !strings.Contains(res.Output, "hello pdf text") || !strings.Contains(res.Output, "[PDF page 1]") {
		t.Fatalf("pdf text not readable: %q", res.Output)
	}

	// 扫描版：合法 PDF 但内容流无文本（纯绘制指令）。
	if err := os.WriteFile(filepath.Join(dir, "scan.pdf"), buildScannedPDF(t), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = rt.Execute(context.Background(), map[string]interface{}{"file_path": "scan.pdf"})
	if err == nil || !strings.Contains(err.Error(), "文本层") {
		t.Fatalf("expected no-text-layer diagnostic, got %v", err)
	}
}

// 票 04 回归：文本文件读取走原路径（行号格式、分页口径由既有 read 测试覆盖）。
func TestReadTextRegressionSmoke(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "a.txt"})
	if err != nil {
		t.Fatalf("read text: %v", err)
	}
	if !strings.Contains(res.Output, "line1") || !strings.Contains(res.Output, "line2") {
		t.Fatalf("text regression broken: %q", res.Output)
	}
}

// buildTextLayerPDF 构造含一行文本的最小合法 PDF（单页、未压缩内容流）。
func buildTextLayerPDF(t *testing.T) []byte {
	t.Helper()
	return buildMinimalPDF(t, "BT /F1 14 Tf 72 720 Td (hello pdf text) Tj ET")
}

// buildScannedPDF 构造无文本层的最小合法 PDF（内容流只有填充矩形）。
func buildScannedPDF(t *testing.T) []byte {
	t.Helper()
	return buildMinimalPDF(t, "0 0 0 rg 0 0 100 100 re f")
}

// buildMinimalPDF 顺序写出对象并回填 xref 偏移，构造可直接解析的 PDF。
func buildMinimalPDF(t *testing.T, content string) []byte {
	t.Helper()
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		"<< /Length " + itoa(len(content)) + " >>\nstream\n" + content + "\nendstream",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var body strings.Builder
	body.WriteString("%PDF-1.2\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = body.Len()
		body.WriteString(itoa(i+1) + " 0 obj\n" + obj + "\nendobj\n")
	}
	xrefStart := body.Len()
	body.WriteString("xref\n0 " + itoa(len(objects)+1) + "\n0000000000 65535 f \n")
	for _, off := range offsets {
		body.WriteString(pad10(itoa(off)) + " 00000 n \n")
	}
	body.WriteString("trailer\n<< /Size " + itoa(len(objects)+1) + " /Root 1 0 R >>\nstartxref\n" + itoa(xrefStart) + "\n%%EOF\n")
	return []byte(body.String())
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func pad10(s string) string {
	for len(s) < 10 {
		s = "0" + s
	}
	return s
}
