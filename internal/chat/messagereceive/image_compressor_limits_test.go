package messagereceive

// 入站图片体积上限的回归测试（image_receive_compressor.go）。
//
// 关键不变量：**maxSizeBytes 必须真的被执行**。
// 以前「压缩失败 / 没有压缩器」时会把超大图片原样保留 ——
// 于是上限被静默绕过，调用方以为限制了体积，实际超大图片照原样进了后续链路。

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// bigImage 造一张超过上限的图片组件。
func bigImage(size int) *datamodel.ImageComponent {
	return &datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: make([]byte, size)}}
}

// TestCompressWithoutCompressorDiscards 验证没有压缩器时超大图片被丢弃。
func TestCompressWithoutCompressorDiscards(t *testing.T) {
	components := []datamodel.Component{bigImage(200)}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress, nil)

	assert.Equal(t, 1, report.DiscardedCount, "没有压缩器时超大图片必须丢弃，不能原样通过")
	assert.Equal(t, 200, report.DiscardedBytes)
	assert.Equal(t, 0, report.CompressedCount)
	assert.Equal(t, 0, report.RetainedCount)
}

// TestCompressErrorDiscards 验证压缩报错时超大图片被丢弃。
func TestCompressErrorDiscards(t *testing.T) {
	components := []datamodel.Component{bigImage(200)}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress,
		&mockCompressor{err: errors.New("压缩失败")})

	assert.Equal(t, 1, report.DiscardedCount, "压缩失败时超大图片必须丢弃")
	assert.Equal(t, 0, report.CompressedCount)
	assert.Equal(t, 0, report.RetainedCount)
}

// TestCompressStillOversizedDiscards 验证压完仍然超限时被丢弃。
func TestCompressStillOversizedDiscards(t *testing.T) {
	components := []datamodel.Component{bigImage(200)}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress,
		&mockCompressor{compressed: make([]byte, 150)})

	assert.Equal(t, 1, report.DiscardedCount, "压完还超限就必须丢弃")
	assert.Equal(t, 0, report.CompressedCount)
}

// TestCompressEmptyResultDiscards 验证压缩返回空结果时被丢弃。
func TestCompressEmptyResultDiscards(t *testing.T) {
	components := []datamodel.Component{bigImage(200)}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress,
		&mockCompressor{compressed: nil})

	assert.Equal(t, 1, report.DiscardedCount)
}

// TestCompressSuccessKeepsImage 验证压缩成功时图片被替换且 hash 更新。
func TestCompressSuccessKeepsImage(t *testing.T) {
	img := bigImage(200)
	components := []datamodel.Component{img}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress,
		&mockCompressor{compressed: []byte("0123456789")})

	assert.Equal(t, 1, report.CompressedCount)
	assert.Equal(t, 0, report.DiscardedCount)
	assert.Equal(t, 1, report.RetainedCount)
	assert.Equal(t, 10, len(img.BinaryData), "组件应被替换成压缩后的数据")
	assert.NotEmpty(t, img.BinaryHash, "hash 必须随内容更新")
	assert.Equal(t, sha256Hex([]byte("0123456789")), img.BinaryHash)
}

// TestRetainedCountAndTailNil 验证保留数量与尾部置 nil 的语义。
func TestRetainedCountAndTailNil(t *testing.T) {
	small := &datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("ok")}}
	components := []datamodel.Component{small, bigImage(200)}
	// 没有压缩器 → 超大图片被丢弃，于是尾部被置 nil。
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress, nil)

	assert.Equal(t, 1, report.RetainedCount)
	require.NotNil(t, components[0], "保留的组件应在原位")
	assert.Nil(t, components[1], "被丢弃的位置应置 nil（Go 改不了调用方切片长度）")
}

// TestUnknownMethodDiscards 验证未知策略不会让超大图片悄悄通过。
func TestUnknownMethodDiscards(t *testing.T) {
	components := []datamodel.Component{bigImage(200)}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedImageHandleMethod("whatever"), nil)

	assert.Equal(t, 1, report.DiscardedCount, "未知策略应丢弃而不是放行")
}

// TestSmallImageUntouched 验证未超限的图片不受影响。
func TestSmallImageUntouched(t *testing.T) {
	img := &datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("small")}}
	components := []datamodel.Component{img}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress, nil)

	assert.Equal(t, 0, report.CompressedCount)
	assert.Equal(t, 0, report.DiscardedCount)
	assert.Equal(t, 1, report.RetainedCount)
	assert.Equal(t, []byte("small"), img.BinaryData)
}
