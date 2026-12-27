package messageservice

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"sync"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/db"
)

// rawContentPrefix 标识 Go 侧写入的可解码原始组件格式。
// 兼容边界：历史上 Python 可能写过 msgpack 或空值，前缀不匹配时明确返回不可用。
const rawContentPrefix = "wzai-gob-v1\x00"

// maxRawContentBytes 限制单条原始组件持久化体积，避免图片/长转发把消息表撑爆。
const maxRawContentBytes = 512 * 1024

// ErrRawContentUnavailable 表示消息原始组件没有持久化、格式未知或已超限。
var ErrRawContentUnavailable = errors.New("消息原始组件不可用")

var registerRawContentTypes sync.Once

func registerRawContentGobTypes() {
	registerRawContentTypes.Do(func() {
		gob.Register(&datamodel.TextComponent{})
		gob.Register(&datamodel.ImageComponent{})
		gob.Register(&datamodel.EmojiComponent{})
		gob.Register(&datamodel.VoiceComponent{})
		gob.Register(&datamodel.AtComponent{})
		gob.Register(&datamodel.LinkComponent{})
		gob.Register(&datamodel.FileComponent{})
		gob.Register(&datamodel.ReplyComponent{})
		gob.Register(&datamodel.ForwardNodeComponent{})
	})
}

// encodeRawContent 序列化原始组件树；二进制媒体会被剥离，超限返回 nil。
// nil 只表示“没有可持久化原始内容”，普通字段仍会正常入库。
//
// 当前只持久化包含 ForwardNode 的消息：这是 view_forward_message 的已知缺口；
// 不为普通消息扩张 raw_content 存储，避免引入新的凭据/媒体元数据保存面。
func encodeRawContent(seq *datamodel.MessageSequence) []byte {
	if seq == nil || len(seq.Components) == 0 || !containsForwardNode(seq.Components) {
		return nil
	}
	clone := &datamodel.MessageSequence{Components: make([]datamodel.Component, len(seq.Components))}
	for i, component := range seq.Components {
		if component != nil {
			clone.Components[i] = component.Clone()
		}
	}
	stripBinaryPayloads(clone.Components)

	registerRawContentGobTypes()
	var buf bytes.Buffer
	buf.WriteString(rawContentPrefix)
	if err := gob.NewEncoder(&buf).Encode(clone); err != nil {
		log.Warnf("序列化消息原始组件失败：%v", err)
		return nil
	}
	if buf.Len() > maxRawContentBytes {
		log.Warnf("消息原始组件超过持久化上限 %d 字节，已仅保存摘要文本", maxRawContentBytes)
		return nil
	}
	return buf.Bytes()
}

// DecodeRawContent 解码 Go 侧持久化的原始组件树。
func DecodeRawContent(raw []byte) (*datamodel.MessageSequence, error) {
	if len(raw) == 0 || len(raw) > maxRawContentBytes+len(rawContentPrefix) {
		return nil, ErrRawContentUnavailable
	}
	if !bytes.HasPrefix(raw, []byte(rawContentPrefix)) {
		return nil, fmt.Errorf("%w（未知格式）", ErrRawContentUnavailable)
	}
	registerRawContentGobTypes()
	var seq datamodel.MessageSequence
	if err := gob.NewDecoder(bytes.NewReader(raw[len(rawContentPrefix):])).Decode(&seq); err != nil {
		return nil, fmt.Errorf("%w（解码失败: %v）", ErrRawContentUnavailable, err)
	}
	return &seq, nil
}

// GetRawMessageByID 按消息 ID + 当前会话查询并解码原始组件。
// 消息不存在返回 (nil,nil)；存在但原始组件缺失返回 ErrRawContentUnavailable。
func GetRawMessageByID(ctx context.Context, messageID, sessionID string) (*datamodel.MessageSequence, error) {
	record, err := GetMessageByID(ctx, messageID, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return DecodeRawContent(record.RawContent)
}

func stripBinaryPayloads(components []datamodel.Component) {
	for _, component := range components {
		switch c := component.(type) {
		case *datamodel.ImageComponent:
			if c != nil {
				c.BinaryData = nil
			}
		case *datamodel.EmojiComponent:
			if c != nil {
				c.BinaryData = nil
			}
		case *datamodel.VoiceComponent:
			if c != nil {
				c.BinaryData = nil
			}
		case *datamodel.ForwardNodeComponent:
			if c != nil {
				stripBinaryPayloads(c.ForwardComponents)
			}
		}
	}
}

func containsForwardNode(components []datamodel.Component) bool {
	for _, component := range components {
		forward, ok := component.(*datamodel.ForwardNodeComponent)
		if !ok || forward == nil {
			continue
		}
		return true
	}
	return false
}
