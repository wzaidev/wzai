package mcp

// MCP 结果硬上限的测试。
//
// 关注点三条：
//  1. 超限的文本结果被截到上限以内，并且**写明「已截断，共 N 字符」**
//     （不写明的话，模型会把截断结果当成完整结果下结论）；
//  2. 原生图片张数上限（≤4），多出来的转成文本引用；
//  3. base64 载荷**先按字符数拒、再按字节拒** —— 超字符数的载荷必须在
//     解码之前就被拒（否则恶意服务器能先用超大 base64 撑爆内存）。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMCPResultIsCappedAndAnnouncesTruncation 验证文本结果被封顶并写明截断。
func TestMCPResultIsCappedAndAnnouncesTruncation(t *testing.T) {
	// 超限的文本结果。
	huge := strings.Repeat("A", MCPHardResultCapChars+1234)
	originalLen := len([]rune(huge))

	// 单块组装：被截到上限以内，并写明已截断与原始长度。
	items := BuildToolContentItems([]ContentBlock{{Type: "text", Text: huge}})
	require.Len(t, items, 1)
	assert.LessOrEqual(t, len([]rune(items[0].Text)), MCPHardResultCapChars,
		"截断后的文本必须不超过上限")
	assert.Contains(t, items[0].Text, "已截断", "必须写明结果已被截断")
	assert.Contains(t, items[0].Text, fmt.Sprintf("%d", originalLen),
		"必须写明原始长度")

	// 走完整的调用路径：服务返回的洪流文本同样被封顶。
	conn := newFakeConnection(t, "server-a", []Tool{{Name: "dump"}}, nil, nil)
	caller, ok := conn.callerForTest().(*fakeCaller)
	require.True(t, ok)
	caller.on(MethodToolsCall, func(json.RawMessage) (any, error) {
		return ToolsCallResult{Content: []ContentBlock{{Type: "text", Text: huge}}}, nil
	})
	ctx, cancel := newTestContext()
	defer cancel()
	result, err := conn.CallTool(ctx, "dump", nil)
	require.NoError(t, err)
	require.True(t, result.Success)
	assert.LessOrEqual(t, len([]rune(result.Content)), MCPHardResultCapChars,
		"对外结果文本必须不超过上限")
	assert.Contains(t, result.Content, "已截断")

	// 原生图片张数上限：6 张图片 → 4 张原生 + 2 条文本引用。
	blocks := make([]ContentBlock, 0, 6)
	for i := 0; i < 6; i++ {
		blocks = append(blocks, ContentBlock{Type: "image", Data: "aGVsbG8=", MimeType: "image/png"})
	}
	imageItems := BuildToolContentItems(blocks)
	native := 0
	omitted := 0
	for _, item := range imageItems {
		switch item.ContentType {
		case "image":
			native++
		case "text":
			if strings.Contains(item.Text, "超出原生图片上限") {
				omitted++
			}
		}
	}
	assert.Equal(t, MCPNativeImageMax, native, "原生图片张数必须受上限约束")
	assert.Equal(t, 2, omitted, "超出的图片必须转成文本引用")
}

// TestMCPBase64IsRejectedBeforeDecoding 验证 base64 超限在解码前就被拒。
func TestMCPBase64IsRejectedBeforeDecoding(t *testing.T) {
	// 观察解码接缝：用来证明"超字符数的载荷没有被解码过"。
	decodeCalls := 0
	original := mcpBase64Decode
	mcpBase64Decode = func(s string) ([]byte, error) {
		decodeCalls++
		return base64.StdEncoding.DecodeString(s)
	}
	defer func() { mcpBase64Decode = original }()

	// 字符数超限的 base64（≈70MB 字符）。
	huge := strings.Repeat("A", MCPResourceMaxBase64Chars+1)

	// 图片内容：必须在解码前被拒，且不携带载荷。
	item := BuildToolContentItem(ContentBlock{Type: "image", Data: huge, MimeType: "image/png"})
	assert.Empty(t, item.Data, "超限载荷不得被带进结果")
	assert.Contains(t, item.Text, "base64", "错误信息必须指明是 base64 超限")
	assert.Contains(t, item.Text, "超限", "错误信息必须指明超限")
	assert.Equal(t, 0, decodeCalls, "字符数超限时必须在解码之前就拒绝（不得解码）")

	// 内嵌资源同理。
	resourceItem := BuildToolContentItem(ContentBlock{
		Type: "resource",
		Resource: &EmbeddedResource{
			URI:  "file:///big.bin",
			Blob: huge,
		},
	})
	assert.Empty(t, resourceItem.Data, "超限载荷不得被带进结果")
	assert.Contains(t, resourceItem.Text, "base64")
	assert.Equal(t, 0, decodeCalls, "资源路径同样不得解码超限载荷")

	// 正常大小的载荷不受影响（也不该触发解码）。
	ok := BuildToolContentItem(ContentBlock{Type: "image", Data: "aGVsbG8=", MimeType: "image/png"})
	assert.Equal(t, "aGVsbG8=", ok.Data, "正常载荷必须原样保留")
	assert.Equal(t, 0, decodeCalls, "正常载荷不需要解码")
}
