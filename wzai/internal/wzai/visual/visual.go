// Package visual 移植 src/maisaka/visual，提供视觉消息辅助。
//
// 对应 Python 文件：
//   - message_limiter.py：多模态消息图片数量限制
//   - mode_utils.py：根据 planner 配置的模型视觉能力决定是否启用视觉消息
//   - emoji_image_cache.py：表情包缩略图缓存
//   - deferred_images.py：请求构建期间暂存图片编码任务
package visual

import "context"

// ImageLimitPlaceholder 是超出数量限制的旧图片的文本占位。
const ImageLimitPlaceholder = "[图片]"

// PartKind 是上下文内容块类型（与 context.PartKind 对齐，独立定义以避免循环依赖）。
type PartKind string

const (
	PartText  PartKind = "text"
	PartImage PartKind = "image"
)

// Part 是上下文消息中的一个内容块。
type Part struct {
	Kind PartKind `json:"kind"`
	Text string   `json:"text,omitempty"`
}

// Message 是供图片限制器使用的消息投影。
type Message struct {
	ItemID string
	Role   string
	Parts  []Part
}

// LimitLatestImages 限制 prompt 中的图片数量，只保留最新的图片。
//
// 对应 Python 的 limit_latest_images_in_messages。
// 超出数量的旧图片会被替换为文本占位；preservedItemIDs 中的消息不占普通图片配额。
func LimitLatestImages(messages []Message, maxImageNum int, placeholder string, preservedItemIDs map[string]struct{}) []Message {
	normalizedLimit := maxInt(0, maxImageNum)
	type pos struct{ msg, part int }
	imagePositions := make([]pos, 0)
	for msgIdx, msg := range messages {
		if _, preserved := preservedItemIDs[msg.ItemID]; preserved {
			continue
		}
		if msg.Role != "system" && msg.Role != "user" && msg.Role != "assistant" {
			continue
		}
		for partIdx, part := range msg.Parts {
			if part.Kind == PartImage {
				imagePositions = append(imagePositions, pos{msg: msgIdx, part: partIdx})
			}
		}
	}

	if len(imagePositions) <= normalizedLimit {
		return messages
	}

	keep := make(map[pos]struct{}, normalizedLimit)
	if normalizedLimit > 0 {
		keepStart := len(imagePositions) - normalizedLimit
		for _, p := range imagePositions[keepStart:] {
			keep[p] = struct{}{}
		}
	}

	out := make([]Message, len(messages))
	for msgIdx, msg := range messages {
		if _, preserved := preservedItemIDs[msg.ItemID]; preserved {
			out[msgIdx] = msg
			continue
		}
		if msg.Role != "system" && msg.Role != "user" && msg.Role != "assistant" {
			out[msgIdx] = msg
			continue
		}
		limitedParts := make([]Part, 0, len(msg.Parts))
		for partIdx, part := range msg.Parts {
			if part.Kind == PartImage {
				if _, ok := keep[pos{msg: msgIdx, part: partIdx}]; !ok {
					limitedParts = append(limitedParts, Part{Kind: PartText, Text: placeholder})
					continue
				}
			}
			limitedParts = append(limitedParts, part)
		}
		out[msgIdx] = Message{ItemID: msg.ItemID, Role: msg.Role, Parts: limitedParts}
	}
	return out
}

// ModelInfo 是 planner 模型的视觉能力信息。
type ModelInfo struct {
	Name   string
	Visual bool
}

// TaskModelConfig 是 planner 任务配置的投影。
type TaskModelConfig struct {
	ModelList []string
}

// ModelConfig 是模型配置的投影。
type ModelConfig struct {
	Models      []ModelInfo
	PlannerTask TaskModelConfig
}

// ConfigProvider 提供模型配置（避免依赖 config 包）。
type ConfigProvider func() ModelConfig

// ResolveEnableVisualPlanner 根据 planner 配置的模型视觉能力，自动决定是否启用视觉消息。
//
// 对应 Python 的 resolve_enable_visual_planner。
func ResolveEnableVisualPlanner(provider ConfigProvider) bool {
	if provider == nil {
		return false
	}
	cfg := provider()
	modelsByName := make(map[string]ModelInfo, len(cfg.Models))
	for _, m := range cfg.Models {
		modelsByName[m.Name] = m
	}
	taskModels := normalizeModelNames(cfg.PlannerTask.ModelList)
	for _, name := range taskModels {
		if _, ok := modelsByName[name]; !ok {
			return false
		}
		if !modelsByName[name].Visual {
			return false
		}
	}
	return len(taskModels) > 0
}

func normalizeModelNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		s := trimSpaceStr(n)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---- emoji_image_cache 的简化接口 ----

// EmojiImageCache 是表情包缩略图缓存的接口（实现由上层注入）。
type EmojiImageCache interface {
	Get(ctx context.Context, binaryHash string, imageBytes []byte) (format, base64Data string, err error)
}

// ---- deferred_images 的简化接口 ----

// DeferredImageEncoder 是延迟图片编码函数。
type DeferredImageEncoder func() (format, base64Data string)

// DeferredScope 是延迟图片编码的作用域。
type DeferredScope struct {
	pending map[string]DeferredImageEncoder
}

// NewDeferredScope 创建作用域。
func NewDeferredScope() *DeferredScope {
	return &DeferredScope{pending: make(map[string]DeferredImageEncoder)}
}

// Register 登记一个延迟编码任务，返回占位 marker。
func (s *DeferredScope) Register(encode DeferredImageEncoder) string {
	// 简化：使用计数 marker。
	marker := fmtDeferredMarker()
	s.pending[marker] = encode
	return marker
}

// Resolve 解析所有保留的图片，返回替换后的消息列表。
func (s *DeferredScope) Resolve(messages []Message) []Message {
	if len(s.pending) == 0 {
		return messages
	}
	out := make([]Message, len(messages))
	for i, msg := range messages {
		parts := make([]Part, 0, len(msg.Parts))
		for _, part := range msg.Parts {
			if part.Kind == PartImage {
				if encode, ok := s.pending[part.Text]; ok {
					_, base64Data := encode()
					parts = append(parts, Part{Kind: PartImage, Text: base64Data})
					continue
				}
			}
			parts = append(parts, part)
		}
		out[i] = Message{ItemID: msg.ItemID, Role: msg.Role, Parts: parts}
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func trimSpaceStr(s string) string {
	out := []byte(s)
	start, end := 0, len(out)
	for start < end && isSpace(out[start]) {
		start++
	}
	for end > start && isSpace(out[end-1]) {
		end--
	}
	return string(out[start:end])
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}
