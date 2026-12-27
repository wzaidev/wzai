package agent

// 本文件对应 MaiBot v1.5.0 src/agent/images.py 的出站图片压缩增量（#2657）：
//   - 出站 ACP 图片超过 2,100,000 字节时自动降采样并转 JPEG；
//   - 透明图先铺白底转 RGB；
//   - 最大边长超过 65500 时先按比例钳制；
//   - 按 scale (1.0 → 0.05) × JPEG quality (88 → 50) 搜索，命中 <= maxBytes 即返回；
//   - 所有档位仍超限时返回与 Python 版一致的错误文案。
//
// 解码支持 PNG/JPEG/GIF/WebP（WebP 通过 golang.org/x/image/webp 纯 Go 解码），
// JPEG 出站压缩前按 EXIF Orientation（1..8）做与 PIL ImageOps.exif_transpose 等价的
// 方向转置与翻转。

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"
)

const (
	// OutboundACPImageBytes 是出站 ACP 图片原始字节上限（约 2.00 MiB）。
	OutboundACPImageBytes = 2_100_000
	// OutboundJPEGMaxDimension 是压缩时允许的最大边长。
	OutboundJPEGMaxDimension = 65500
)

// FitOutboundImageBytes 将超过 maxBytes 的出站图片降采样转 JPEG 至限额内。
//
// 未超过上限时原样返回原始字节，保持常规图片保真。
func FitOutboundImageBytes(data []byte, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = OutboundACPImageBytes
	}
	if len(data) <= maxBytes {
		return data, nil
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("解码出站图片失败: %w", err)
	}
	// 对应 PIL ImageOps.exif_transpose：先按 EXIF 方向转置，再铺白底/缩放。
	if orientation := jpegEXIFOrientation(data); orientation > 1 && orientation <= 8 {
		decoded = transposeImageByOrientation(decoded, orientation)
	}
	bounds := decoded.Bounds()
	baseW := bounds.Dx()
	baseH := bounds.Dy()
	if baseW <= 0 || baseH <= 0 {
		return nil, errors.New("图片尺寸无效")
	}
	// 透明图铺白底转 RGB。
	rgb := image.NewRGBA(image.Rect(0, 0, baseW, baseH))
	draw.Draw(rgb, rgb.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(rgb, rgb.Bounds(), decoded, bounds.Min, draw.Over)

	maxDim := baseW
	if baseH > maxDim {
		maxDim = baseH
	}
	if maxDim > OutboundJPEGMaxDimension {
		ratio := float64(OutboundJPEGMaxDimension) / float64(maxDim)
		baseW = int(float64(baseW) * ratio)
		if baseW < 1 {
			baseW = 1
		}
		baseH = int(float64(baseH) * ratio)
		if baseH < 1 {
			baseH = 1
		}
		rgb = resizeBilinear(rgb, baseW, baseH)
	}

	best := data
	scales := []float64{1.0, 0.85, 0.72, 0.6, 0.5, 0.4, 0.32, 0.25, 0.18, 0.12, 0.08, 0.05}
	qualities := []int{88, 82, 75, 68, 60, 50}
	for _, scale := range scales {
		candidateImg := image.Image(rgb)
		if scale < 1.0 {
			targetW := int(float64(baseW) * scale)
			if targetW < 1 {
				targetW = 1
			}
			targetH := int(float64(baseH) * scale)
			if targetH < 1 {
				targetH = 1
			}
			candidateImg = resizeBilinear(rgb, targetW, targetH)
		}
		for _, quality := range qualities {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, candidateImg, &jpeg.Options{Quality: quality}); err != nil {
				return nil, fmt.Errorf("编码出站 JPEG 失败: %w", err)
			}
			candidate := buf.Bytes()
			if len(candidate) < len(best) {
				best = candidate
			}
			if len(candidate) <= maxBytes {
				return candidate, nil
			}
		}
	}
	return nil, fmt.Errorf("图片压缩后仍超过单图大小上限（%d > %d 字节）", len(best), maxBytes)
}

// jpegEXIFOrientation 从 JPEG APP1 Exif 段读取 Orientation 标签（0x0112），无法解析时返回 1。
func jpegEXIFOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	offset := 2
	for offset+4 <= len(data) {
		if data[offset] != 0xFF {
			return 1
		}
		for offset < len(data) && data[offset] == 0xFF {
			offset++
		}
		if offset >= len(data) {
			return 1
		}
		marker := data[offset]
		offset++
		// 无长度字段的标记。
		if marker == 0xD8 || marker == 0xD9 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if marker == 0xDA || offset+2 > len(data) {
			return 1
		}
		segmentLength := int(binary.BigEndian.Uint16(data[offset : offset+2]))
		if segmentLength < 2 || offset+segmentLength > len(data) {
			return 1
		}
		payload := data[offset+2 : offset+segmentLength]
		if marker == 0xE1 && len(payload) >= 6 && string(payload[:6]) == "Exif\x00\x00" {
			if orientation := tiffEXIFOrientation(payload[6:]); orientation >= 1 && orientation <= 8 {
				return orientation
			}
		}
		offset += segmentLength
	}
	return 1
}

func tiffEXIFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 0
	}
	ifdOffset := int(order.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > len(tiff) {
		return 0
	}
	entryCount := int(order.Uint16(tiff[ifdOffset : ifdOffset+2]))
	for i := 0; i < entryCount; i++ {
		entry := ifdOffset + 2 + i*12
		if entry+12 > len(tiff) {
			return 0
		}
		tag := order.Uint16(tiff[entry : entry+2])
		if tag != 0x0112 {
			continue
		}
		valueType := order.Uint16(tiff[entry+2 : entry+4])
		count := order.Uint32(tiff[entry+4 : entry+8])
		if valueType == 3 && count >= 1 {
			return int(order.Uint16(tiff[entry+8 : entry+10]))
		}
		return 0
	}
	return 0
}

// transposeImageByOrientation 按 EXIF Orientation 1..8 把存储像素映射为显示方向，
// 语义与 PIL.ImageOps.exif_transpose 一致（dest(x,y) 取源像素坐标）。
func transposeImageByOrientation(src image.Image, orientation int) image.Image {
	if src == nil || orientation <= 1 || orientation > 8 {
		return src
	}
	srcBounds := src.Bounds()
	srcW, srcH := srcBounds.Dx(), srcBounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return src
	}
	destW, destH := srcW, srcH
	if orientation >= 5 && orientation <= 8 {
		destW, destH = srcH, srcW
	}
	dest := image.NewRGBA(image.Rect(0, 0, destW, destH))
	for y := 0; y < destH; y++ {
		for x := 0; x < destW; x++ {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = srcW-1-x, y
			case 3:
				sx, sy = srcW-1-x, srcH-1-y
			case 4:
				sx, sy = x, srcH-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, srcH-1-x
			case 7:
				sx, sy = srcW-1-y, srcH-1-x
			case 8:
				sx, sy = srcW-1-y, x
			default:
				sx, sy = x, y
			}
			dest.Set(x, y, src.At(srcBounds.Min.X+sx, srcBounds.Min.Y+sy))
		}
	}
	return dest
}

// resizeBilinear 对不透明图片做双线性降采样。
func resizeBilinear(src image.Image, width, height int) *image.RGBA {
	srcBounds := src.Bounds()
	srcW := srcBounds.Dx()
	srcH := srcBounds.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	if srcW <= 0 || srcH <= 0 || width <= 0 || height <= 0 {
		return dst
	}
	for y := 0; y < height; y++ {
		fy := (float64(y)+0.5)*float64(srcH)/float64(height) - 0.5
		if fy < 0 {
			fy = 0
		} else if fy > float64(srcH-1) {
			fy = float64(srcH - 1)
		}
		y0 := int(fy)
		y1 := y0 + 1
		if y1 >= srcH {
			y1 = srcH - 1
		}
		wy := fy - float64(y0)
		for x := 0; x < width; x++ {
			fx := (float64(x)+0.5)*float64(srcW)/float64(width) - 0.5
			if fx < 0 {
				fx = 0
			} else if fx > float64(srcW-1) {
				fx = float64(srcW - 1)
			}
			x0 := int(fx)
			x1 := x0 + 1
			if x1 >= srcW {
				x1 = srcW - 1
			}
			wx := fx - float64(x0)
			r00, g00, b00, _ := src.At(srcBounds.Min.X+x0, srcBounds.Min.Y+y0).RGBA()
			r01, g01, b01, _ := src.At(srcBounds.Min.X+x1, srcBounds.Min.Y+y0).RGBA()
			r10, g10, b10, _ := src.At(srcBounds.Min.X+x0, srcBounds.Min.Y+y1).RGBA()
			r11, g11, b11, _ := src.At(srcBounds.Min.X+x1, srcBounds.Min.Y+y1).RGBA()
			w00 := (1 - wx) * (1 - wy)
			w01 := wx * (1 - wy)
			w10 := (1 - wx) * wy
			w11 := wx * wy
			r := uint8((float64(r00)*w00 + float64(r01)*w01 + float64(r10)*w10 + float64(r11)*w11) / 257)
			g := uint8((float64(g00)*w00 + float64(g01)*w01 + float64(g10)*w10 + float64(g11)*w11) / 257)
			b := uint8((float64(b00)*w00 + float64(b01)*w01 + float64(b10)*w10 + float64(b11)*w11) / 257)
			offset := dst.PixOffset(x, y)
			dst.Pix[offset] = r
			dst.Pix[offset+1] = g
			dst.Pix[offset+2] = b
			dst.Pix[offset+3] = 255
		}
	}
	return dst
}
