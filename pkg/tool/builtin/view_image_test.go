package toolbuiltin

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func viewImageTinyPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestViewImageSuccess(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "img.png"), viewImageTinyPNG(t, 6, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	vt := NewViewImageToolWithRoot(dir, true)
	res, err := vt.Execute(context.Background(), map[string]interface{}{"path": "img.png"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("Success = false, output: %s", res.Output)
	}
	if !strings.Contains(res.Output, "6×4") || !strings.Contains(res.Output, "image/png") {
		t.Fatalf("output missing size/mediaType: %s", res.Output)
	}
	if len(res.Images) != 1 {
		t.Fatalf("Images len = %d, want 1", len(res.Images))
	}
	img := res.Images[0]
	if img.MediaType != "image/png" {
		t.Fatalf("ImageArtifact.MediaType = %q, want image/png", img.MediaType)
	}
	raw, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		t.Fatalf("ImageArtifact.Data is not valid base64: %v", err)
	}
	decoded, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decoded injected image: %v", err)
	}
	if format != "png" {
		t.Fatalf("decoded format = %q, want png", format)
	}
	if b := decoded.Bounds(); b.Dx() != 6 || b.Dy() != 4 {
		t.Fatalf("decoded size %dx%d, want 6x4", b.Dx(), b.Dy())
	}
}

func TestViewImageRejectsOutsideSandbox(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	imgPath := filepath.Join(outside, "img.png")
	if err := os.WriteFile(imgPath, viewImageTinyPNG(t, 4, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	vt := NewViewImageToolWithRoot(dir, true)
	_, err := vt.Execute(context.Background(), map[string]interface{}{"path": imgPath})
	if err == nil {
		t.Fatal("absolute path outside sandbox root must be rejected")
	}
}

func TestViewImageRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	vt := NewViewImageToolWithRoot(dir, true)
	if _, err := vt.Execute(context.Background(), map[string]interface{}{"path": "."}); err == nil {
		t.Fatal("directory path must be rejected")
	}
}

func TestViewImageRejectsNonImage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	vt := NewViewImageToolWithRoot(dir, true)
	_, err := vt.Execute(context.Background(), map[string]interface{}{"path": "note.txt"})
	if err == nil {
		t.Fatal("non-image file must be rejected")
	}
	if !strings.Contains(err.Error(), "不是图片数据") {
		t.Fatalf("error should explain non-image data, got: %v", err)
	}
}

// 超过 25MB 防呆上限的文件在读入前拒绝（Truncate 造稀疏文件，不占磁盘）。
func TestViewImageRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "huge.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(viewImageMaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	vt := NewViewImageToolWithRoot(dir, true)
	_, err = vt.Execute(context.Background(), map[string]interface{}{"path": path})
	if err == nil {
		t.Fatal("oversized image must be rejected")
	}
	if !strings.Contains(err.Error(), "bytes limit") {
		t.Fatalf("error should mention size limit, got: %v", err)
	}
}

// 模型不支持视觉：固定文案拒绝，且不触碰文件系统。
func TestViewImageVisionDisabled(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.png")
	vt := NewViewImageToolWithRoot(dir, false)
	res, err := vt.Execute(context.Background(), map[string]interface{}{"path": missing})
	if err != nil {
		t.Fatalf("vision-disabled call must be a soft refusal, got error: %v", err)
	}
	if res.Success {
		t.Fatal("vision-disabled call must not succeed")
	}
	if res.Output != viewImageVisionDisabledMsg {
		t.Fatalf("refusal text drifted: %s", res.Output)
	}
}

// read 读到图片文件时错误文案把模型引向 read 的图片直读（票 04）；非图片二进制保持原文案。
func TestReadImageHintsViewImage(t *testing.T) {
	dir := t.TempDir()
	sb := newFileSandbox(dir)
	pngPath := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(pngPath, viewImageTinyPNG(t, 4, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.readFile(pngPath); err == nil || !strings.Contains(err.Error(), "use the read tool") {
		t.Fatalf("read on image should hint read image semantics, got: %v", err)
	}
	binPath := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(binPath, []byte("abc\x00def"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := sb.readFile(binPath)
	if err == nil || !strings.Contains(err.Error(), "binary file") || strings.Contains(err.Error(), "use the read tool") {
		t.Fatalf("non-image binary should keep original text, got: %v", err)
	}
}
// 超长边图片经 media.Process 规整：注入的图长边已缩到约束内。
func TestViewImageScalesOversizedImage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.png"), viewImageTinyPNG(t, 3000, 2000), 0o644); err != nil {
		t.Fatal(err)
	}
	vt := NewViewImageToolWithRoot(dir, true)
	res, err := vt.Execute(context.Background(), map[string]interface{}{"path": "big.png"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(res.Images[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b := decoded.Bounds()
	if max(b.Dx(), b.Dy()) > 1568 {
		t.Fatalf("injected image long edge %d exceeds 1568", max(b.Dx(), b.Dy()))
	}
	if !strings.Contains(res.Output, fmt.Sprintf("%d×%d", b.Dx(), b.Dy())) {
		t.Fatalf("output should report scaled size, got: %s", res.Output)
	}
}
