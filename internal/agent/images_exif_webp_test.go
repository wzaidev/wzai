package agent

// 本文件覆盖 images.py 出站压缩的 WebP 解码与 JPEG EXIF 方向转置：
//   - 注册 WebP 解码器后可解码 VP8L/VP8 并降采样转 JPEG 至限额内；
//   - JPEG APP1 Exif Orientation（大小端 TIFF）解析与 1..8 方向转置与 PIL 语义一致；
//   - 工作目录 WebP 小图保持原始字节与 .webp 扩展名保存。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

const (
	webpLosslessSmallB64 = "UklGRkYAAABXRUJQVlA4TDoAAAAvF8ADAM1lRP9jETHg/Y8ERNo2E3i5Ezl4KBZMhpX/FRaRtg2sufHLvbVQmLQB091XPAKsvXmG9mYA"
	webpLossySmallB64    = "UklGRtgAAABXRUJQVlA4IMwAAAAQBwCdASoYABAAPm0cmUmkISMhmACADYlsAJ0yhHA3oH4VxgDBTdQA9ED9AN5AuWa2Av1WqAPwA6uMZaDfmbq7jgD+7Fsd+AnNRV6nVCnsL+fY4a8B04lZI8yRZuJniLVW+nBnn1cHvfNizkVHMEs7vcRvZmP6O7Bx/SPhjl5clDOQOvO0cX/9J8sF7/9RgWs4QqZL59zIhAN49ugcnfVJiYAUKOHSDOdeyCv/gkfpP913LX5boK99y/+Vr/S02zMrhGwZxFd1YmjUAAA="
	webpNoise32B64       = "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"
)

func decodeWebPBase64(t *testing.T, encoded string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	return data
}

func TestOutboundImageWebPDecodeAndCompress(t *testing.T) {
	// 注册解码器后 image.Decode 可识别 VP8L/VP8 WebP。
	for _, tc := range []struct {
		name   string
		raw    string
		width  int
		height int
	}{
		{"lossless", webpLosslessSmallB64, 24, 16},
		{"lossy", webpLossySmallB64, 24, 16},
	} {
		data := decodeWebPBase64(t, tc.raw)
		assert.Equal(t, "image/webp", DetectImageMIME(data))
		img, format, err := image.Decode(bytes.NewReader(data))
		require.NoError(t, err, tc.name)
		assert.Equal(t, "webp", format, tc.name)
		assert.Equal(t, tc.width, img.Bounds().Dx(), tc.name)
		assert.Equal(t, tc.height, img.Bounds().Dy(), tc.name)
	}

	// 超限 WebP 降采样转 JPEG：32x32 无损噪声 WebP 3174 字节，JPEG q88 候选应小于 3074。
	noiseWebP := decodeWebPBase64(t, webpNoise32B64)
	maxBytes := len(noiseWebP) - 100
	out, err := FitOutboundImageBytes(noiseWebP, maxBytes)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(out), maxBytes)
	assert.True(t, bytes.HasPrefix(out, []byte{0xFF, 0xD8, 0xFF}), "压缩结果应为 JPEG")
	decoded, err := jpeg.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	assert.Equal(t, 32, decoded.Bounds().Dx())
	assert.Equal(t, 32, decoded.Bounds().Dy())
}

func buildEXIFAPP1Segment(orientation int, littleEndian bool) []byte {
	tiff := make([]byte, 0, 26)
	var order binary.ByteOrder = binary.BigEndian
	if littleEndian {
		order = binary.LittleEndian
		tiff = append(tiff, 'I', 'I')
	} else {
		tiff = append(tiff, 'M', 'M')
	}
	appendU16 := func(v uint16) {
		var buf [2]byte
		order.PutUint16(buf[:], v)
		tiff = append(tiff, buf[:]...)
	}
	appendU32 := func(v uint32) {
		var buf [4]byte
		order.PutUint32(buf[:], v)
		tiff = append(tiff, buf[:]...)
	}
	appendU16(42)
	appendU32(8) // IFD0 offset
	appendU16(1) // entry count
	appendU16(0x0112)
	appendU16(3) // SHORT
	appendU32(1) // count
	appendU16(uint16(orientation))
	appendU16(0) // value padding
	appendU32(0) // next IFD
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(segment[2:4], uint16(len(payload)+2))
	return append(segment, payload...)
}

func injectEXIFOrientation(jpegData []byte, orientation int, littleEndian bool) []byte {
	if len(jpegData) < 2 || jpegData[0] != 0xFF || jpegData[1] != 0xD8 {
		return jpegData
	}
	app1 := buildEXIFAPP1Segment(orientation, littleEndian)
	out := make([]byte, 0, len(jpegData)+len(app1))
	out = append(out, jpegData[0], jpegData[1])
	out = append(out, app1...)
	out = append(out, jpegData[2:]...)
	return out
}

func TestJPEGEXIFOrientationParsingAndTranspose(t *testing.T) {
	plain := []byte{0xFF, 0xD8, 0xFF, 0xD9}
	assert.Equal(t, 1, jpegEXIFOrientation(plain), "无 EXIF 段默认方向 1")
	for _, little := range []bool{false, true} {
		for orientation := 1; orientation <= 8; orientation++ {
			data := injectEXIFOrientation(plain, orientation, little)
			assert.Equal(t, orientation, jpegEXIFOrientation(data), "little=%v orientation=%d", little, orientation)
		}
	}
	// 非法/截断 EXIF 安全回退方向 1。
	assert.Equal(t, 1, jpegEXIFOrientation(append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0, 4, 'E', 'x'}, 0)))
	assert.Equal(t, 1, jpegEXIFOrientation([]byte("not-jpeg")))

	// 3x2 源图：
	//   红 绿 蓝
	//   黄 青 紫
	red := color.RGBA{255, 0, 0, 255}
	green := color.RGBA{0, 255, 0, 255}
	blue := color.RGBA{0, 0, 255, 255}
	yellow := color.RGBA{255, 255, 0, 255}
	cyan := color.RGBA{0, 255, 255, 255}
	magenta := color.RGBA{255, 0, 255, 255}
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	src.SetRGBA(0, 0, red)
	src.SetRGBA(1, 0, green)
	src.SetRGBA(2, 0, blue)
	src.SetRGBA(0, 1, yellow)
	src.SetRGBA(1, 1, cyan)
	src.SetRGBA(2, 1, magenta)

	assertColor := func(img image.Image, x, y int, want color.RGBA, label string) {
		t.Helper()
		got := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
		assert.Equal(t, want, got, label, " pixel(%d,%d)", x, y)
	}
	// 每个方向验证四角 + 新尺寸（与 PIL ImageOps.exif_transpose 一致）。
	type expectation struct {
		orientation int
		w, h        int
		tl, tr      color.RGBA
		bl, br      color.RGBA
	}
	// 新尺寸：5..8 宽高互换为 2x3。
	for _, tc := range []expectation{
		{2, 3, 2, blue, red, magenta, yellow},
		{3, 3, 2, magenta, yellow, blue, red},
		{4, 3, 2, yellow, magenta, red, blue},
		{5, 2, 3, red, yellow, blue, magenta},
		{6, 2, 3, yellow, red, magenta, blue},
		{7, 2, 3, magenta, blue, yellow, red},
		{8, 2, 3, blue, magenta, red, yellow},
	} {
		out := transposeImageByOrientation(src, tc.orientation)
		require.Equal(t, tc.w, out.Bounds().Dx(), "orientation %d width", tc.orientation)
		require.Equal(t, tc.h, out.Bounds().Dy(), "orientation %d height", tc.orientation)
		assertColor(out, 0, 0, tc.tl, "orientation "+string(rune('0'+tc.orientation)))
		assertColor(out, tc.w-1, 0, tc.tr, "orientation "+string(rune('0'+tc.orientation)))
		assertColor(out, 0, tc.h-1, tc.bl, "orientation "+string(rune('0'+tc.orientation)))
		assertColor(out, tc.w-1, tc.h-1, tc.br, "orientation "+string(rune('0'+tc.orientation)))
	}

	// 端到端：带 EXIF Orientation=6 的 9x6 JPEG 压缩后输出 6x9。
	block := image.NewRGBA(image.Rect(0, 0, 9, 6))
	for y := 0; y < 6; y++ {
		for x := 0; x < 9; x++ {
			block.SetRGBA(x, y, red)
		}
	}
	for y := 3; y < 6; y++ {
		for x := 0; x < 9; x++ {
			block.SetRGBA(x, y, blue)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, block, &jpeg.Options{Quality: 95}))
	withEXIF := injectEXIFOrientation(buf.Bytes(), 6, true)
	require.Equal(t, 6, jpegEXIFOrientation(withEXIF))
	threshold := len(withEXIF) - 1
	require.Greater(t, threshold, 100)
	out, err := FitOutboundImageBytes(withEXIF, threshold)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(out), threshold)
	decoded, err := jpeg.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	assert.Equal(t, 6, decoded.Bounds().Dx(), "Orientation=6 应旋转 90° 并交换宽高")
	assert.Equal(t, 9, decoded.Bounds().Dy())
}

func TestResolveRelayImagesPreservesSmallWebP(t *testing.T) {
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.ACPCwd = t.TempDir()
	svc := New(cfg)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	workspace := svc.Workspace()

	webpData := decodeWebPBase64(t, webpLosslessSmallB64)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "small.webp"), webpData, 0o644))
	media, attachments, err := ResolveRelayImages(svc, nil, AgentID, []string{"small.webp"})
	require.NoError(t, err)
	require.Len(t, media, 1)
	require.Len(t, attachments, 1)
	assert.Equal(t, webpData, media[0].BinaryData)
	assert.Equal(t, ".webp", filepath.Ext(attachments[0]["path"]))
}
