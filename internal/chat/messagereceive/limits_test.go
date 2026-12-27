package messagereceive

// 入站消息的体积上限与未知组件处理测试（limits_test.go）。
//
// 两个不变量：
//  1. 体积上限对**非图片**组件同样生效：超大文本 / 巨大 base64 文件 /
//     超大语音必须被丢弃，而不是原样进入后续链路（上限形同虚设）。
//  2. 未知（含类型化 nil）的消息组件必须被优雅忽略：不能 panic，
//     也不能把消息搞成半成品（已知组件的内容必须完整保留）。

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// unknownComponent 是测试用的未知组件类型（实现 datamodel.Component，
// 但 MessageProcessor 的 switch 里没有对应分支）。
type unknownComponent struct {
	text string
}

func (c *unknownComponent) FormatName() string { return "unknown_kind" }
func (c *unknownComponent) ToSeg() datamodel.Seg {
	return datamodel.Seg{Type: "unknown_kind", Data: c.text}
}
func (c *unknownComponent) ToPlainText() string { return c.text }
func (c *unknownComponent) Clone() datamodel.Component {
	cp := *c
	return &cp
}

// TestOversizedNonImageIsRejected 验证超大非图片组件被丢弃。
//
// 上限来自视觉配置换算出的字节数（visual.max_image_size_mb），
// 本包的真实 API 是 ProcessReceivedImagesInMessage(components, maxSizeBytes, ...)。
func TestOversizedNonImageIsRejected(t *testing.T) {
	const limit = 100
	const oversized = 500

	cases := []struct {
		name      string
		component datamodel.Component
		wantSize  int
	}{
		{
			name:      "超大文本",
			component: &datamodel.TextComponent{Text: strings.Repeat("字", oversized)},
			wantSize:  oversized * 3, // 一个汉字 3 字节
		},
		{
			name:      "超大文件（base64 载荷）",
			component: &datamodel.FileComponent{Name: "big.bin", Base64Data: strings.Repeat("A", oversized)},
			wantSize:  oversized,
		},
		{
			name:      "超大语音",
			component: &datamodel.VoiceComponent{ByteComponent: datamodel.ByteComponent{BinaryData: make([]byte, oversized)}},
			wantSize:  oversized,
		},
		{
			name:      "超大链接",
			component: &datamodel.LinkComponent{URL: strings.Repeat("u", oversized)},
			wantSize:  oversized,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// 语料：一个正常的小组件 + 一个超大组件。
			small := &datamodel.TextComponent{Text: "正常内容"}
			components := []datamodel.Component{small, tc.component}

			report := ProcessReceivedImagesInMessage(components, limit, OversizedDiscard, nil)

			// 超限的非图片组件必须被丢弃。
			assert.Equal(t, 1, report.DiscardedOversizedNonImageCount,
				"超限的非图片组件必须被丢弃：%s", tc.name)
			assert.Equal(t, 1, report.DiscardedCount, "丢弃计数应包含非图片组件：%s", tc.name)
			assert.Equal(t, tc.wantSize, report.DiscardedOversizedNonImageBytes,
				"丢弃字节数应按组件实际大小统计：%s", tc.name)

			// 保留区里只剩正常组件：超大组件不得留在有效切片里。
			assert.Equal(t, 1, report.RetainedCount, "超大组件不应被保留：%s", tc.name)
			retained := components[:report.RetainedCount]
			require.Len(t, retained, 1)
			assert.Same(t, small, retained[0], "正常组件应被保留：%s", tc.name)
			assert.NotSame(t, tc.component, retained[0], "超大组件不得进入保留区：%s", tc.name)
		})
	}
}

// TestOversizedNonImageBoundary 验证上限边界：恰好等于上限保留，超过上限丢弃。
func TestOversizedNonImageBoundary(t *testing.T) {
	const limit = 10

	// 恰好等于上限 → 保留。
	exact := &datamodel.TextComponent{Text: strings.Repeat("a", limit)}
	components := []datamodel.Component{exact}
	report := ProcessReceivedImagesInMessage(components, limit, OversizedDiscard, nil)
	assert.Equal(t, 0, report.DiscardedCount, "恰好等于上限不应被丢弃")
	assert.Equal(t, 1, report.RetainedCount)

	// 超过上限一个字节 → 丢弃。
	over := &datamodel.TextComponent{Text: strings.Repeat("a", limit+1)}
	components = []datamodel.Component{over}
	report = ProcessReceivedImagesInMessage(components, limit, OversizedDiscard, nil)
	assert.Equal(t, 1, report.DiscardedCount, "超过上限必须被丢弃")
	assert.Equal(t, 0, report.RetainedCount)
}

// TestOversizedNonImageMixedWithImage 验证超大文本与正常图片混排时互不影响。
func TestOversizedNonImageMixedWithImage(t *testing.T) {
	const limit = 100

	img := &datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("small-image")}}
	bigText := &datamodel.TextComponent{Text: strings.Repeat("x", 500)}
	components := []datamodel.Component{bigText, img}

	report := ProcessReceivedImagesInMessage(components, limit, OversizedDiscard, nil)

	assert.Equal(t, 1, report.DiscardedOversizedNonImageCount, "超大文本应被丢弃")
	assert.Equal(t, 1, report.RetainedCount, "正常图片应保留")
	retained := components[:report.RetainedCount]
	require.Len(t, retained, 1)
	assert.Same(t, img, retained[0])
}

// TestReceiveHandlesUnknownComponentKind 验证未知组件被优雅忽略。
//
// 表驱动覆盖三种「未知」：
//   - 完全未知的组件类型（自定义实现）；
//   - datamodel 里存在但处理器未覆盖的类型（LinkComponent）；
//   - 装着 nil 指针的接口（typed-nil）——曾经会在类型分支里空指针崩溃。
//
// 断言：不能 panic、不能返回错误、已知组件的内容必须完整保留（消息不能是半成品）。
func TestReceiveHandlesUnknownComponentKind(t *testing.T) {
	cases := []struct {
		name     string
		unknown  datamodel.Component
		wantText string
	}{
		{
			name:     "完全未知的组件类型",
			unknown:  &unknownComponent{text: "未知内容不应进入纯文本"},
			wantText: "可见内容",
		},
		{
			name:     "已定义但未处理的组件类型（链接）",
			unknown:  &datamodel.LinkComponent{URL: "https://example.com", Title: "示例链接"},
			wantText: "可见内容",
		},
		{
			name:     "装着 nil 指针的组件",
			unknown:  (*datamodel.TextComponent)(nil),
			wantText: "可见内容",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			p := NewMessageProcessor(nil, nil, nil, nil, nil, "")

			seq := datamodel.NewMessageSequence()
			seq.Add(&datamodel.TextComponent{Text: tc.wantText})
			seq.Add(tc.unknown)
			seq.Add(&datamodel.AtComponent{TargetUserID: "u2"})

			msg := &datamodel.SessionMessage{RawMessage: seq}

			// 不能 panic。
			require.NotPanics(t, func() {
				err := p.Process(context.Background(), msg, ProcessOptions{})
				require.NoError(t, err, "未知组件不应让整条消息处理失败")
			})

			// 消息不能是半成品：已知组件的内容必须完整保留。
			require.NotNil(t, msg.ProcessedPlainText, "必须给出处理后的纯文本")
			plain := *msg.ProcessedPlainText
			assert.Contains(t, plain, tc.wantText, "已知文本组件必须保留：%s", tc.name)
			assert.Contains(t, plain, "@u2", "已知 @ 组件必须保留：%s", tc.name)
		})
	}
}

// TestReceiveHandlesNilComponentInSequence 验证组件列表里的 nil 不会导致崩溃。
func TestReceiveHandlesNilComponentInSequence(t *testing.T) {
	p := NewMessageProcessor(nil, nil, nil, nil, nil, "")

	seq := datamodel.NewMessageSequence()
	seq.Add(&datamodel.TextComponent{Text: "前后都有内容"})
	seq.Add(nil)
	seq.Add(&datamodel.TextComponent{Text: "结尾"})

	msg := &datamodel.SessionMessage{RawMessage: seq}

	require.NotPanics(t, func() {
		require.NoError(t, p.Process(context.Background(), msg, ProcessOptions{}))
	})
	require.NotNil(t, msg.ProcessedPlainText)
	assert.Contains(t, *msg.ProcessedPlainText, "前后都有内容")
	assert.Contains(t, *msg.ProcessedPlainText, "结尾")
}
