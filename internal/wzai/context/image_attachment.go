package context

// 本文件移植 src/maisaka/context/image_attachment.py 的纯逻辑部分。
//
// 从运行上下文解析图片，供内置回复和插件能力共用。Go 版把"读取当前历史"
// 抽象为回调，避免依赖 runtime。

import (
	"fmt"
	"strings"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// ImageSource 描述一条可解析图片的消息（由 runtime 提供）。
type ImageSource struct {
	MessageID  string
	Components []message.Component
	LoadImage  func(img *message.ImageComponent) error // 可选，按需加载二进制
}

// ImageResolver 提供按消息 ID 查找图片来源的能力。
type ImageResolver func(messageID string) (*ImageSource, bool)

// ResolveContextImage 按当前上下文消息编号或工具媒体索引读取图片，保留原始图片序号。
//
// 对应 Python 的 resolve_context_image。
func ResolveContextImage(resolver ImageResolver, sourceID string, imageIndex int) (*message.ImageComponent, error) {
	if strings.TrimSpace(sourceID) == "" {
		return nil, fmt.Errorf("图片附件需要提供 msg_id 或 media_index。")
	}
	if imageIndex < 0 {
		return nil, fmt.Errorf("图片序号必须是非负整数。")
	}
	sourceID = strings.TrimSpace(sourceID)

	source, ok := resolver(sourceID)
	if !ok {
		if strings.HasPrefix(sourceID, "tool_result:") {
			return nil, fmt.Errorf("没有找到工具媒体：media_index=%s。请使用上下文实际提供的图片索引；文本或 SVG 源码不是图片附件。", sourceID)
		}
		return nil, fmt.Errorf("没有找到消息：msg_id=%s", ToDisplayMessageID(sourceID))
	}

	images := make([]*message.ImageComponent, 0)
	for _, component := range source.Components {
		if img, isImage := component.(*message.ImageComponent); isImage {
			images = append(images, img)
		}
	}
	if imageIndex >= len(images) {
		return nil, fmt.Errorf("图片序号超出范围：index=%d，该消息共有 %d 张图片。", imageIndex, len(images))
	}
	image := images[imageIndex]
	if len(image.BinaryData) == 0 && source.LoadImage != nil {
		if err := source.LoadImage(image); err != nil {
			return nil, fmt.Errorf("目标图片数据不可读取：msg_id=%s，index=%d", ToDisplayMessageID(sourceID), imageIndex)
		}
	}
	if len(image.BinaryData) == 0 {
		return nil, fmt.Errorf("目标图片数据不可读取：msg_id=%s，index=%d", ToDisplayMessageID(sourceID), imageIndex)
	}
	clone := &message.ImageComponent{ByteComponent: message.ByteComponent{
		Content:    image.Content,
		BinaryHash: image.BinaryHash,
		BinaryData: append([]byte(nil), image.BinaryData...),
	}}
	return clone, nil
}
