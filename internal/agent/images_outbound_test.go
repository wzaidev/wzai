package agent

// 本文件对应 MaiBot v1.5.0 src/agent/images.py 出站图片压缩（#2657）的回归测试：
//   - 未超限数据原样保留；
//   - 透明图铺白底转 RGB；
//   - 超过 2,100,000 字节的出站 JPEG 降采样转 JPEG 至限额内并保持可解码；
//   - 无效/不支持图片超限时报错；
//   - ResolveRelayImages 对 Agent 工作目录图片与聊天源图片均执行出站压缩，常规小图保真。

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
)

func makeLargeNoiseJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(20261226))
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	raw := make([]byte, width*height*3)
	_, err := rng.Read(raw)
	require.NoError(t, err)
	for i, p := 0, 0; i < len(raw); i, p = i+3, p+4 {
		img.Pix[p] = raw[i]
		img.Pix[p+1] = raw[i+1]
		img.Pix[p+2] = raw[i+2]
		img.Pix[p+3] = 255
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 100}))
	return buf.Bytes()
}

func makeSmallTransparentPNG(t *testing.T) []byte {
	t.Helper()
	// 64x64 噪声 PNG（约 12KB），大于 JPEG q88 候选，用于强制触发压缩。
	const size = 64
	rng := rand.New(rand.NewSource(99))
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rng.Intn(256)), G: uint8(rng.Intn(256)), B: uint8(rng.Intn(256)), A: 255,
			})
		}
	}
	// 左上 16x16 全透明 ⇒ 压缩前应铺白底；右上 16x16 不透明纯蓝应保留。
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 0})
			img.SetNRGBA(32+x, y, color.NRGBA{R: 0, G: 0, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestFitOutboundImageBytesSmallAndTransparent(t *testing.T) {
	// 未超限原样返回。
	small := []byte("plain-bytes")
	out, err := FitOutboundImageBytes(small, 100)
	require.NoError(t, err)
	assert.Equal(t, small, out)

	// 阈值略低于 PNG 字节数：强制转换，验证透明铺白底与 JPEG 输出。
	pngData := makeSmallTransparentPNG(t)
	threshold := len(pngData) - 1
	require.Greater(t, threshold, 1000)
	out, err = FitOutboundImageBytes(pngData, threshold)
	require.NoError(t, err)
	require.NotEmpty(t, out)
	assert.LessOrEqual(t, len(out), threshold)
	assert.True(t, bytes.HasPrefix(out, []byte{0xFF, 0xD8, 0xFF}), "应转成 JPEG")
	decoded, err := jpeg.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	whiteR, whiteG, whiteB, _ := decoded.At(2, 2).RGBA()
	assert.Greater(t, whiteR>>8, uint32(225), "透明像素应铺白底")
	assert.Greater(t, whiteG>>8, uint32(225))
	assert.Greater(t, whiteB>>8, uint32(225))
	blueR, _, blueB, _ := decoded.At(40, 8).RGBA()
	assert.Less(t, blueR>>8, uint32(80), "不透明蓝色应保留")
	assert.Greater(t, blueB>>8, uint32(180))
}

func TestFitOutboundImageBytesLargeJPEGAndErrors(t *testing.T) {
	large := makeLargeNoiseJPEG(t, 1600, 1600)
	require.Greater(t, len(large), OutboundACPImageBytes, "测试夹具必须超过出站图片上限")

	out, err := FitOutboundImageBytes(large, OutboundACPImageBytes)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(out), OutboundACPImageBytes)
	assert.Greater(t, len(out), 0)
	assert.True(t, bytes.HasPrefix(out, []byte{0xFF, 0xD8, 0xFF}), "压缩结果应为 JPEG")
	decoded, err := jpeg.Decode(bytes.NewReader(out))
	require.NoError(t, err)
	bounds := decoded.Bounds()
	assert.Greater(t, bounds.Dx(), 0)
	assert.Greater(t, bounds.Dy(), 0)
	assert.LessOrEqual(t, bounds.Dx(), 1600)
	assert.LessOrEqual(t, bounds.Dy(), 1600)

	// 无法解码的超限数据报错。
	_, err = FitOutboundImageBytes(bytes.Repeat([]byte("x"), OutboundACPImageBytes+1), OutboundACPImageBytes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "解码出站图片失败")
}

func TestResolveRelayImagesOutboundCompression(t *testing.T) {
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.ACPCwd = t.TempDir()
	svc := New(cfg)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	workspace := svc.Workspace()

	large := makeLargeNoiseJPEG(t, 1600, 1600)
	require.Greater(t, len(large), OutboundACPImageBytes)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "big.jpg"), large, 0o644))
	smallPNG := makeSmallTransparentPNG(t)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "small.png"), smallPNG, 0o644))

	// Agent 工作目录图片（发往 IM，不是出站 ACP 图片）：保持原始字节保真，不压缩。
	media, attachments, err := ResolveRelayImages(svc, nil, AgentID, []string{"big.jpg"})
	require.NoError(t, err)
	require.Len(t, media, 1)
	require.Len(t, attachments, 1)
	assert.Equal(t, large, media[0].BinaryData)
	assert.Greater(t, len(media[0].BinaryData), OutboundACPImageBytes)
	attachmentPath := attachments[0]["path"]
	assert.Equal(t, filepath.Ext(attachmentPath), ".jpg")
	stored, err := os.ReadFile(attachmentPath)
	require.NoError(t, err)
	assert.Equal(t, large, stored)
	assert.Equal(t, attachments[0]["hash"], media[0].BinaryHash)

	// 常规小图保持原始字节保真（不转 JPEG）。
	smallMedia, smallAttachments, err := ResolveRelayImages(svc, nil, AgentID, []string{"small.png"})
	require.NoError(t, err)
	require.Len(t, smallMedia, 1)
	assert.Equal(t, smallPNG, smallMedia[0].BinaryData)
	assert.Equal(t, ".png", filepath.Ext(smallAttachments[0]["path"]))

	// 多图混合引用。
	multiMedia, multiAttachments, err := ResolveRelayImages(svc, nil, AgentID, []string{"big.jpg", "small.png"})
	require.NoError(t, err)
	assert.Len(t, multiMedia, 2)
	assert.Len(t, multiAttachments, 2)
	assert.True(t, bytes.HasPrefix(multiMedia[0].BinaryData, []byte{0xFF, 0xD8, 0xFF}))
	assert.Equal(t, smallPNG, multiMedia[1].BinaryData)

	// 普通聊天源图片（ChatImageResolver）出站同样执行压缩。
	rawAttachment, err := NewImageAttachment(large, "image/jpeg")
	require.NoError(t, err)
	sessions := &fakeSessionDirectory{
		images: map[string][]*message.ImageComponent{
			"chat-1:msg-big": {rawAttachment.Component()},
		},
	}
	chatMedia, chatAttachments, err := ResolveRelayImages(svc, sessions, "chat-1", []string{"msg-big"})
	require.NoError(t, err)
	require.Len(t, chatMedia, 1)
	require.Len(t, chatAttachments, 1)
	assert.LessOrEqual(t, len(chatMedia[0].BinaryData), OutboundACPImageBytes)
	assert.True(t, bytes.HasPrefix(chatMedia[0].BinaryData, []byte{0xFF, 0xD8, 0xFF}))
	assert.Equal(t, ".jpg", filepath.Ext(chatAttachments[0]["path"]))
}
