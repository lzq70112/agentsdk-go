package pdfextract

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// buildPDF 构造一个最小合法 PDF：objects 顺序写出并回填 xref 偏移，
// 保证 ledongthuc/pdf 能按标准解析路径读取。
func buildPDF(t *testing.T, content string) []byte {
	t.Helper()
	header := "%PDF-1.2\n"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var body bytes.Buffer
	body.WriteString(header)
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = body.Len()
		fmt.Fprintf(&body, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xrefStart := body.Len()
	fmt.Fprintf(&body, "xref\n0 %d\n", len(objects)+1)
	body.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&body, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&body, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefStart)
	return body.Bytes()
}

func TestExtractTextLayer(t *testing.T) {
	data := buildPDF(t, "BT /F1 14 Tf 72 720 Td (hello pdf text) Tj ET")
	pages, err := Extract(data)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(pages) != 1 || pages[0].Number != 1 {
		t.Fatalf("unexpected pages: %+v", pages)
	}
	joined := strings.Join(pages[0].Lines, "\n")
	if !strings.Contains(joined, "hello pdf text") {
		t.Fatalf("text not extracted: %q", joined)
	}
}

func TestExtractRejectsNonPDF(t *testing.T) {
	if _, err := Extract([]byte("plain text")); err == nil || !strings.Contains(err.Error(), "%PDF-") {
		t.Fatalf("expected non-pdf rejection, got %v", err)
	}
}

func TestExtractScannedPDFHint(t *testing.T) {
	// 空页（无内容流文本）的合法 PDF → 全部页皆空 → 「无文本层」提示。
	data := buildPDF(t, "0 0 0 rg 0 0 100 100 re f")
	_, err := Extract(data)
	if err == nil || !strings.Contains(err.Error(), "文本层") {
		t.Fatalf("expected no-text-layer hint, got %v", err)
	}
}

// 票 05 子项 1：pages 页区间过滤——"1-3,5" 只留指定页；非法区间报错含总页数。
func TestSelectPages(t *testing.T) {
	pages := make([]Page, 0, 6)
	for i := 1; i <= 6; i++ {
		pages = append(pages, Page{Number: i, Lines: []string{fmt.Sprintf("p%d", i)}})
	}
	got, err := SelectPages(pages, "1-3,5")
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	want := []int{1, 2, 3, 5}
	for i, p := range got {
		if p.Number != want[i] {
			t.Fatalf("page %d: got %d want %d", i, p.Number, want[i])
		}
	}
}

func TestSelectPagesOutOfRangeIncludesTotal(t *testing.T) {
	pages := []Page{{Number: 1}, {Number: 2}}
	_, err := SelectPages(pages, "2-5")
	if err == nil || !strings.Contains(err.Error(), "total 2 pages") {
		t.Fatalf("expected range error with total pages, got %v", err)
	}
}

func TestSelectPagesInvalidSpec(t *testing.T) {
	pages := []Page{{Number: 1}}
	if _, err := SelectPages(pages, "abc"); err == nil {
		t.Fatal("expected invalid spec error")
	}
	if _, err := SelectPages(pages, "3-1"); err == nil {
		t.Fatal("expected reversed range error")
	}
	if _, err := SelectPages(pages, ""); err == nil {
		t.Fatal("expected empty spec error")
	}
}
