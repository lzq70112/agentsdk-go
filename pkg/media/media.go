// Package media 把图片字节规整到模型多模态输入约束内。参数照抄 comate
// vision 管线（与宿主 im 包的用户附件管线同参数）：长边 ≤1568px、编码后
// ≤3.75MB，超限走 JPEG 质量阶梯 85→70→55→40；小图零重编码。宿主管线下沉
// SDK 的 SDK 侧副本，供 view_image 等盘上图片场景复用，两处参数需保持一致。
package media

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	_ "image/gif"
)

// 模型多模态输入约束（comate vision 管线口径）。
const (
	MaxEdge  = 1568
	MaxBytes = 3750 * 1024
)

// jpegQualitySteps 是超限图片的 JPEG 质量阶梯（依次降低直到体积达标）。
var jpegQualitySteps = []int{85, 70, 55, 40}

// ProcessedImage 是 Process 的产出：规整后的图片字节、实际 mediaType
// （转码时与嗅探值不同）与处理后尺寸。
type ProcessedImage struct {
	Data      []byte
	MediaType string
	Width     int
	Height    int
}

// Sniff 按 HTTP 内容嗅探判定字节流是否为图片（image/*），不信任文件扩展名。
func Sniff(data []byte) (mediaType string, ok bool) {
	mediaType = http.DetectContentType(data)
	return mediaType, strings.HasPrefix(mediaType, "image/")
}

// Process 把图片字节规整到模型输入约束内（长边 ≤1568px、编码后 ≤3.75MB）：
// 小图原样返回（零重编码损失）；需要缩放时按原格式重编码（gif/webp 标准
// 库无编码器，统一转 JPEG，gif 动图只保留首帧）；仍超限时走 JPEG 质量阶梯
// 85→70→55→40，阶梯用尽返回最后一档。
func Process(data []byte) (ProcessedImage, error) {
	mediaType, ok := Sniff(data)
	if !ok {
		return ProcessedImage{}, fmt.Errorf("media: 不是图片数据 (%s)", mediaType)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return ProcessedImage{}, fmt.Errorf("media: 解码图片失败 (%s): %w", mediaType, err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()

	if len(data) <= MaxBytes && max(w, h) <= MaxEdge {
		return ProcessedImage{Data: data, MediaType: mediaType, Width: w, Height: h}, nil
	}

	out := img
	if max(w, h) > MaxEdge {
		out = resizeImage(img, MaxEdge)
	}
	encodeType := mediaType
	if encodeType == "image/gif" || encodeType == "image/webp" {
		encodeType = "image/jpeg"
	}
	if encoded, err := encodeImage(out, encodeType, 0); err == nil && len(encoded) <= MaxBytes {
		ob := out.Bounds()
		return ProcessedImage{Data: encoded, MediaType: encodeType, Width: ob.Dx(), Height: ob.Dy()}, nil
	}
	var encoded []byte
	for _, q := range jpegQualitySteps {
		encoded, err = encodeImage(out, "image/jpeg", q)
		if err != nil {
			return ProcessedImage{}, fmt.Errorf("media: 编码图片失败: %w", err)
		}
		if len(encoded) <= MaxBytes {
			ob := out.Bounds()
			return ProcessedImage{Data: encoded, MediaType: "image/jpeg", Width: ob.Dx(), Height: ob.Dy()}, nil
		}
	}
	// 阶梯用尽：返回最后一档的编码结果（循环里已编码过，不重复编码）
	ob := out.Bounds()
	return ProcessedImage{Data: encoded, MediaType: "image/jpeg", Width: ob.Dx(), Height: ob.Dy()}, nil
}

// resizeImage 把图片等比缩放到长边 maxEdge 内（只缩不放）。
func resizeImage(img image.Image, maxEdge int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	longest := max(w, h)
	if longest <= maxEdge {
		return img
	}
	scale := float64(maxEdge) / float64(longest)
	nw := max(int(float64(w)*scale), 1)
	nh := max(int(float64(h)*scale), 1)
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, b, xdraw.Over, nil)
	return dst
}

// encodeImage 按 mediaType 编码图片；quality ≤0 表示格式默认质量。
func encodeImage(img image.Image, mediaType string, quality int) ([]byte, error) {
	var buf bytes.Buffer
	var err error
	switch mediaType {
	case "image/png":
		err = png.Encode(&buf, img)
	default:
		if quality > 0 {
			err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
		} else {
			err = jpeg.Encode(&buf, img, nil)
		}
	}
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
