package tools

import (
	"fmt"
	"strconv"
	"strings"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// ForwardMessageViewer 从当前会话的运行时历史展开合并转发。
// 由 maisaka.Runtime 注入，工具层不需要访问数据库或平台 API。
type ForwardMessageViewer interface {
	ViewForwardMessage(msgID string, path []int) (string, error)
}

// ExpandForwardMessageComponents 按 path 展开消息组件树中的合并转发。
//
// 空 path 展开全部顶层转发；非空 path 的第一段索引顶层转发，后续每段
// 只索引当前节点直接包含的嵌套转发。嵌套节点不递归倾倒到当前结果里，
// 而是返回带 path 的占位提示，让模型按需逐层查看。
func ExpandForwardMessageComponents(components []message.Component, path []int) (string, error) {
	roots := directForwardComponents(components)
	if len(roots) == 0 {
		return "", fmt.Errorf("目标消息不是可展开查看的转发消息")
	}
	if len(path) == 0 {
		parts := make([]string, 0, len(roots))
		for i, root := range roots {
			parts = append(parts, renderForwardMessageNode(root, []int{i}))
		}
		return strings.TrimSpace(strings.Join(parts, "\n")), nil
	}

	current := roots
	var target *message.ForwardNodeComponent
	for depth, index := range path {
		if index < 0 || index >= len(current) {
			return "", fmt.Errorf("转发消息路径无效：第 %d 级索引 %d 超出范围。", depth+1, index)
		}
		target = current[index]
		current = directForwardComponents(target.ForwardComponents)
	}
	if target == nil {
		return "", fmt.Errorf("转发消息路径不能为空")
	}
	return renderForwardMessageNode(target, path), nil
}

// directForwardComponents 收集当前层级直接的转发节点，保持消息顺序。
func directForwardComponents(components []message.Component) []*message.ForwardNodeComponent {
	out := make([]*message.ForwardNodeComponent, 0)
	for _, component := range components {
		forward, ok := component.(*message.ForwardNodeComponent)
		if ok && forward != nil {
			out = append(out, forward)
		}
	}
	return out
}

// renderForwardMessageNode 渲染一个转发节点及其直接内容。
func renderForwardMessageNode(node *message.ForwardNodeComponent, path []int) string {
	sender := "未知用户"
	if node.Sender != nil {
		switch {
		case node.Sender.UserCardname != nil && strings.TrimSpace(*node.Sender.UserCardname) != "":
			sender = strings.TrimSpace(*node.Sender.UserCardname)
		case strings.TrimSpace(node.Sender.UserNickname) != "":
			sender = strings.TrimSpace(node.Sender.UserNickname)
		case strings.TrimSpace(node.Sender.UserID) != "":
			sender = strings.TrimSpace(node.Sender.UserID)
		}
	}

	parts := make([]string, 0, len(node.ForwardComponents))
	nestedIndex := 0
	for _, component := range node.ForwardComponents {
		if nested, ok := component.(*message.ForwardNodeComponent); ok && nested != nil {
			nestedPath := append(append([]int(nil), path...), nestedIndex)
			parts = append(parts, fmt.Sprintf("[嵌套转发消息，path=%s，可再次调用 view_forward_message 展开]", formatForwardPath(nestedPath)))
			nestedIndex++
			continue
		}
		if text := forwardComponentPlainText(component); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "[空消息]")
	}
	return "【合并转发消息:\n【" + sender + "】: " + strings.Join(parts, " ") + "\n】"
}

// forwardComponentPlainText 渲染当前层的非转发组件。
func forwardComponentPlainText(component message.Component) string {
	switch c := component.(type) {
	case *message.TextComponent:
		if c == nil {
			return ""
		}
		return strings.TrimSpace(c.Text)
	case *message.ImageComponent:
		if c == nil {
			return ""
		}
		if text := strings.TrimSpace(c.Content); text != "" {
			return text
		}
		return "[图片]"
	case *message.EmojiComponent:
		if c == nil {
			return ""
		}
		if text := strings.TrimSpace(c.Content); text != "" {
			return text
		}
		return "[表情包]"
	case *message.VoiceComponent:
		if c == nil {
			return ""
		}
	case *message.AtComponent:
		if c == nil {
			return ""
		}
	case *message.FileComponent:
		if c == nil {
			return ""
		}
	case *message.LinkComponent:
		if c == nil {
			return ""
		}
	case *message.ReplyComponent:
		if c == nil {
			return ""
		}
	}
	if component == nil {
		return ""
	}
	return strings.TrimSpace(component.ToPlainText())
}

func formatForwardPath(path []int) string {
	parts := make([]string, len(path))
	for i, index := range path {
		parts[i] = strconv.Itoa(index)
	}
	return "[" + strings.Join(parts, ",") + "]"
}
