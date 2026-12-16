package media

import (
	"bytes"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

func mustEncodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	// 噪声图默认压缩级别极慢，测试用 BestSpeed。
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func mustEncodeGIF(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("gif.Encode: %v", err)
	}
	return buf.Bytes()
}

// noiseImage 生成固定种子的伪随机噪声图（确定性，JPEG/PNG 压不动）。
func noiseImage(w, h int) image.Image {
	rnd := rand.New(rand.NewSource(42))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = uint8(rnd.Intn(256))
		img.Pix[i+1] = uint8(rnd.Intn(256))
		img.Pix[i+2] = uint8(rnd.Intn(256))
		img.Pix[i+3] = 255
	}
	return img
}

func TestSniff(t *testing.T) {
	pngBytes := mustEncodePNG(t, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	for _, tc := range []struct {
		name string
		data []byte
		ok   bool
	}{
		{"png", pngBytes, true},
		{"jpeg", func() []byte {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
				t.Fatalf("jpeg.Encode: %v", err)
			}
			return buf.Bytes()
		}(), true},
		{"gif", func() []byte {
			var buf bytes.Buffer
			if err := gif.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
				t.Fatalf("gif.Encode: %v", err)
			}
			return buf.Bytes()
		}(), true},
		{"text rejected", []byte("just a plain text file"), false},
		{"empty rejected", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := Sniff(tc.data)
			if ok != tc.ok {
				t.Fatalf("Sniff ok = %v, want %v", ok, tc.ok)
			}
		})
	}
}

// 小图（不超边、不超字节）零重编码：原字节、原 mediaType 原样返回。
func TestProcessSmallImageUnchanged(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 200, 100))
	for i := range src.Pix {
		src.Pix[i] = uint8(i % 256)
	}
	data := mustEncodePNG(t, src)
	got, err := Process(data)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !bytes.Equal(got.Data, data) {
		t.Fatal("small image must be returned as-is (no re-encode)")
	}
	if got.MediaType != "image/png" {
		t.Fatalf("MediaType = %q, want image/png", got.MediaType)
	}
	if got.Width != 200 || got.Height != 100 {
		t.Fatalf("size = %dx%d, want 200x100", got.Width, got.Height)
	}
}

// 超长边图片等比缩放到长边约束内（只缩不放），PNG 格式保持。缩放算法与
// 宿主管线一致（浮点乘后截断），断言验证意图——缩到约束内且保持宽高比——
// 而不锁死浮点产出的具体像素值。
func TestProcessOversizedEdgeScaled(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	data := mustEncodePNG(t, src)
	got, err := Process(data)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if max(got.Width, got.Height) > MaxEdge {
		t.Fatalf("long edge %d exceeds %d", max(got.Width, got.Height), MaxEdge)
	}
	ratio := float64(got.Width) / float64(got.Height)
	if ratio < 1.49 || ratio > 1.51 {
		t.Fatalf("aspect ratio %.4f drifted from source 1.5", ratio)
	}
	decoded, _, err := image.Decode(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatalf("re-decode processed image: %v", err)
	}
	if b := decoded.Bounds(); b.Dx() != got.Width || b.Dy() != got.Height {
		t.Fatalf("decoded size %dx%d mismatches reported %dx%d", b.Dx(), b.Dy(), got.Width, got.Height)
	}
}

// gif 无标准库编码器：需要重编码时统一转 JPEG（动图仅首帧语义同源）。
func TestProcessGifReencodesToJPEG(t *testing.T) {
	// 1600x1200：边超 1568，触发缩放+重编码路径。
	data := mustEncodeGIF(t, noiseImage(1600, 1200))
	got, err := Process(data)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got.MediaType != "image/jpeg" {
		t.Fatalf("MediaType = %q, want image/jpeg (gif has no std encoder)", got.MediaType)
	}
	if max(got.Width, got.Height) > MaxEdge {
		t.Fatalf("long edge %d exceeds %d", max(got.Width, got.Height), MaxEdge)
	}
}

// 编码后仍超字节的图走 JPEG 质量阶梯，直到体积达标；阶梯用尽返回最后一档。
func TestProcessOversizedBytesQualityLadder(t *testing.T) {
	// 2200x2200 噪声：默认质量编码后稳定超过 3.75MB，触发阶梯。
	data := mustEncodePNG(t, noiseImage(2200, 2200))
	got, err := Process(data)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got.MediaType != "image/jpeg" {
		t.Fatalf("MediaType = %q, want image/jpeg (quality ladder always encodes jpeg)", got.MediaType)
	}
	if got.Width != 1568 || got.Height != 1568 {
		t.Fatalf("size = %dx%d, want 1568x1568", got.Width, got.Height)
	}
	if len(got.Data) > MaxBytes {
		t.Fatalf("processed size %d exceeds MaxBytes %d (quality ladder should shrink)", len(got.Data), MaxBytes)
	}
}

func TestProcessRejectsNonImage(t *testing.T) {
	if _, err := Process([]byte("plain text, not an image")); err == nil {
		t.Fatal("Process must reject non-image bytes")
	}
}

// 头部嗅探通过但解码失败的字节流（截断的 gif）必须报错。
func TestProcessRejectsCorruptImage(t *testing.T) {
	if _, err := Process([]byte("GIF89a\x01\x00broken")); err == nil {
		t.Fatal("Process must reject corrupt image data")
	}
}

// BMP 嗅探为 image/* 但 SDK 未注册解码器（与宿主管线一致），必须明确报错
// 而不是静默透传。
func TestProcessRejectsBMP(t *testing.T) {
	// "BM" 头 + 最小内容：http.DetectContentType 判定 image/bmp。
	if _, err := Process([]byte("BM\x00\x00\x00\x00")); err == nil {
		t.Fatal("Process must reject BMP (no decoder registered)")
	}
}
