package maisaka

import (
	"context"
	"fmt"
	"strings"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/maibot/maibot/internal/maisaka/tools"
)

// ForwardMessageLookup 按 sessionID + messageID 回查持久化原始组件。
// 返回 (nil,nil) 表示消息不存在；格式未知/旧记录缺原始内容由适配层返回错误。
type ForwardMessageLookup func(ctx context.Context, sessionID, messageID string) (*message.MessageSequence, error)

// SetForwardMessageLookup 注入当前会话的原始消息持久化回查。
func (rt *Runtime) SetForwardMessageLookup(lookup ForwardMessageLookup) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.forwardMessageLookup = lookup
}

// ViewForwardMessage 从本会话的运行时历史查找并展开合并转发。
//
// 只读 chatHistory 中保留的 RawMessage，不访问其他会话，也不向平台发起
// 二次查询。逆序查找与参考实现一致：同一 ID 若异常重复，使用最新一条。
func (rt *Runtime) ViewForwardMessage(msgID string, path []int) (string, error) {
	messageID := strings.TrimSpace(msgID)
	if messageID == "" {
		return "", fmt.Errorf("查看转发消息工具需要提供有效的 `msg_id` 参数。")
	}

	rt.mu.RLock()
	var components []message.Component
	found := false
	for i := len(rt.chatHistory) - 1; i >= 0; i-- {
		content := forwardContentMessage(rt.chatHistory[i])
		if content == nil || content.MessageID != messageID {
			continue
		}
		// 锁内复制组件切片，锁外渲染；组件本身在 ingestion 后按只读使用。
		components = append([]message.Component(nil), content.RawMessage.Components...)
		found = true
		break
	}
	rt.mu.RUnlock()
	if !found {
		rt.mu.RLock()
		lookup := rt.forwardMessageLookup
		sessionID := rt.opts.SessionID
		rt.mu.RUnlock()
		if lookup != nil {
			lookupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			seq, err := lookup(lookupCtx, sessionID, messageID)
			cancel()
			if err != nil {
				return "", fmt.Errorf("读取转发消息原始内容失败，msg_id=%s：%w", messageID, err)
			}
			if seq != nil {
				components = append([]message.Component(nil), seq.Components...)
				found = true
			}
		}
	}
	if !found {
		return "", fmt.Errorf("未找到目标转发消息，msg_id=%s", messageID)
	}

	fullContent, err := tools.ExpandForwardMessageComponents(components, path)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(fullContent) == "" {
		return "", fmt.Errorf("转发消息内容为空，msg_id=%s", messageID)
	}
	return fullContent, nil
}

// forwardContentMessage 取出历史条目携带的原始消息内容。
func forwardContentMessage(msg maisakaCtx.Message) *maisakaCtx.ContentMessage {
	switch m := msg.(type) {
	case *maisakaCtx.ContentMessage:
		return m
	case *maisakaCtx.SessionBackedMessage:
		if m == nil {
			return nil
		}
		return &m.ContentMessage
	case *maisakaCtx.InternalMessage:
		if m == nil {
			return nil
		}
		return &m.ContentMessage
	case *maisakaCtx.ToolResultMediaMessage:
		if m == nil {
			return nil
		}
		return &m.ContentMessage
	default:
		return nil
	}
}

var _ tools.ForwardMessageViewer = (*Runtime)(nil)
