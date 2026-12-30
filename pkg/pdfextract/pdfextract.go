// Package pdfextract 把 PDF 字节抽取为纯文本页序列，供 Read 工具直读 PDF。
// 选型：github.com/ledongthuc/pdf（unidoc 前身 rsc/pdf 分叉的社区维护版），
// 纯 Go、零传递依赖，只做文本层提取——带文本层的 PDF 抽出页文本，纯图扫描
// 版抽不出内容，由调用方给可诊断提示（不做 OCR，属范围外）。
package pdfextract

import (
	"bytes"
	"fmt"
	"strings"

	pdf "github.com/ledongthuc/pdf"
)

// Page 是一页抽取出的文本（已按行拆好，去首尾空白；页间以页号分隔由调用方决定）。
type Page struct {
	Number int
	Lines  []string
}

// Extract 按 PDF 页序抽取文本层。某页内容仅为空白（扫描版页的典型特征）时
// Lines 为空；全部页皆空时返回错误，供调用方给出「无文本层」提示。
func Extract(data []byte) ([]Page, error) {
	if len(data) < 5 || !bytes.HasPrefix(data, []byte("%PDF-")) {
		return nil, fmt.Errorf("pdfextract: 不是 PDF 数据（缺少 %%PDF- 头）")
	}
	reader := bytes.NewReader(data)
	doc, err := pdf.NewReader(reader, int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("pdfextract: 解析 PDF 失败: %w", err)
	}
	pages := make([]Page, 0, doc.NumPage())
	nonEmpty := 0
	for i := 1; i <= doc.NumPage(); i++ {
		page := doc.Page(i)
		if page.V.IsNull() {
			pages = append(pages, Page{Number: i})
			continue
		}
		text, err := page.GetPlainText(nil)
		if err != nil {
			return nil, fmt.Errorf("pdfextract: 第 %d 页文本提取失败: %w", i, err)
		}
		lines := splitLines(text)
		if len(lines) > 0 {
			nonEmpty++
		}
		pages = append(pages, Page{Number: i, Lines: lines})
	}
	if nonEmpty == 0 {
		return nil, fmt.Errorf("pdfextract: PDF 无文本层（扫描版？），无法提取文本")
	}
	return pages, nil
}

// splitLines 把一页文本按换行拆行、去首尾空白行，并合并 PDF 换行里夹的
// 回车符残留。
func splitLines(text string) []string {
	var lines []string
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
