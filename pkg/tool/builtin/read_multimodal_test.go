package toolbuiltin

import (
	"context"
	"fmt"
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

// 票 04 遗留补齐：PDF 的 offset/limit 行分页生效——页头 [PDF page N] 行计入
// 总行数参与分页，页头只在落入读取窗口时输出；越界范围给明确提示；默认
// （不传 offset/limit）行为不变（整文档页头 + 全部文本一次返回）。
func TestReadPDFOffsetLimitPaging(t *testing.T) {
	dir := t.TempDir()
	// 三页 PDF：第 1 页 1 行、第 2 页 2 行、第 3 页 1 行，共 3 页头 + 4 行文本。
	var contents []string
	for _, txt := range []string{"(p1line)", "(p2line1) Tj 0 -20 Td (p2line2)", "(p3line)"} {
		contents = append(contents, "BT /F1 14 Tf 72 720 Td "+txt+" Tj ET")
	}
	pdf := buildMultiPagePDF(t, contents)
	if err := os.WriteFile(filepath.Join(dir, "multi.pdf"), pdf, 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)

	// 默认读：整文档，页头与全部文本都在。
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf"})
	if err != nil {
		t.Fatalf("default pdf read: %v", err)
	}
	for _, want := range []string{"[PDF page 1]", "[PDF page 2]", "[PDF page 3]", "p1line", "p3line"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("default read missing %q in %q", want, res.Output)
		}
	}
	if res.Data.(map[string]interface{})["truncated"] != false {
		t.Fatalf("default read should not be truncated: %q", res.Output)
	}

	// offset=2 跳过第 1 页：页头 page 1 不应出现。
	res, err = rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf", "offset": float64(2)})
	if err != nil {
		t.Fatalf("offset pdf read: %v", err)
	}
	if strings.Contains(res.Output, "[PDF page 1]") {
		t.Fatalf("page-1 header should fall outside window: %q", res.Output)
	}
	if !strings.Contains(res.Output, "[PDF page 2]") || !strings.Contains(res.Output, "p3line") {
		t.Fatalf("offset read should cover pages 2-3: %q", res.Output)
	}

	// limit=2：只取前两行（page 1 头 + p1line），并带部分读提示。
	res, err = rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf", "limit": float64(2)})
	if err != nil {
		t.Fatalf("limited pdf read: %v", err)
	}
	if !strings.Contains(res.Output, "[PDF page 1]") || strings.Contains(res.Output, "p2line1") {
		t.Fatalf("limit=2 should only return first page window: %q", res.Output)
	}
	if !strings.Contains(res.Output, "partial read") {
		t.Fatalf("limited read should carry partial-read note: %q", res.Output)
	}
	data := res.Data.(map[string]interface{})
	if data["truncated"] != true || data["returned_lines"] != float64(2) && data["returned_lines"] != 2 {
		t.Fatalf("unexpected paging data: %v", data)
	}

	// 越界：offset 远超总行数，给明确空范围提示而非报错。
	res, err = rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf", "offset": float64(999)})
	if err != nil {
		t.Fatalf("out-of-range pdf read should not error: %v", err)
	}
	if !strings.Contains(res.Output, "no content in requested range") {
		t.Fatalf("unexpected out-of-range output: %q", res.Output)
	}
}

// buildMultiPagePDF 构造指定页文本的多页 PDF（每页一行内容流）。
func buildMultiPagePDF(t *testing.T, pageContents []string) []byte {
	t.Helper()
	const kidsFmt = "<< /Type /Pages /Kids [%s] /Count %d >>"
	kids := make([]string, len(pageContents))
	for i := range pageContents {
		kids[i] = itoa(3 + i*2) + " 0 R"
	}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf(kidsFmt, strings.Join(kids, " "), len(pageContents)),
	}
	for _, content := range pageContents {
		objects = append(objects,
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents "+itoa(len(objects)+2)+" 0 R /Resources << /Font << /F1 "+itoa(len(pageContents)*2+3)+" 0 R >> >> >>",
			"<< /Length "+itoa(len(content))+" >>\nstream\n"+content+"\nendstream")
	}
	objects = append(objects, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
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

// 票 05 子项 1 验收：Read PDF pages:"2-3" 只返回第 2-3 页；超界报错含总页数。
func TestReadPDFPagesParam(t *testing.T) {
	dir := t.TempDir()
	contents := []string{
		"BT /F1 14 Tf 72 720 Td (p1line) Tj ET",
		"BT /F1 14 Tf 72 720 Td (p2line) Tj ET",
		"BT /F1 14 Tf 72 720 Td (p3line) Tj ET",
		"BT /F1 14 Tf 72 720 Td (p4line) Tj ET",
	}
	if err := os.WriteFile(filepath.Join(dir, "multi.pdf"), buildMultiPagePDF(t, contents), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)

	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf", "pages": "2-3"})
	if err != nil {
		t.Fatalf("pages read: %v", err)
	}
	out := res.Output
	if !strings.Contains(out, "[PDF page 2]") || !strings.Contains(out, "[PDF page 3]") || !strings.Contains(out, "p2line") || !strings.Contains(out, "p3line") {
		t.Fatalf("pages 2-3 missing: %q", out)
	}
	if strings.Contains(out, "[PDF page 1]") || strings.Contains(out, "[PDF page 4]") || strings.Contains(out, "p1line") || strings.Contains(out, "p4line") {
		t.Fatalf("pages filter leaked: %q", out)
	}

	_, err = rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf", "pages": "3-9"})
	if err == nil || !strings.Contains(err.Error(), "total 4 pages") {
		t.Fatalf("expected out-of-range error with total pages, got %v", err)
	}

	_, err = rt.Execute(context.Background(), map[string]interface{}{"file_path": "multi.pdf", "pages": "bogus"})
	if err == nil {
		t.Fatal("expected invalid pages spec error")
	}
}
