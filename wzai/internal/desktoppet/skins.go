// 本文件对应 Python 版 src/desktop_pet/skins.py 的数据结构部分。
//
// 任务要求“数据结构和内置皮肤”，因此 Go 版只声明声明式皮肤包模型，
// 不实现 zip 安装与图片解码（避免引入图像依赖）。

package desktoppet

// BuiltinSkinID 是保留的内置皮肤 ID。
const BuiltinSkinID = "builtin"

// 皮肤状态与事件名，与 Python 版 STATES / EVENTS 一致。
var (
	SkinStateNames = []string{"idle", "thinking", "talking", "dragging"}
	SkinEventNames = []string{"click", "happy", "error", "greeting"}
	SkinMotions    = []string{"none", "bob", "sway", "hop", "shake", "pulse"}
)

// SkinCanvas 描述画布、锚点与点击区域。
type SkinCanvas struct {
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	Anchor       [2]int `json:"anchor"`
	BubbleAnchor [2]int `json:"bubble_anchor"`
	Hitbox       [4]int `json:"hitbox"`
}

// SkinAnimationFrame 是一帧精灵图区域。
type SkinAnimationFrame struct {
	File       string `json:"file"`
	Rect       [4]int `json:"rect"`
	DurationMS int    `json:"duration_ms"`
}

// SkinAnimation 是一个动画序列。
type SkinAnimation struct {
	Sequence   []SkinAnimationFrame `json:"sequence"`
	DurationMS int                  `json:"duration_ms"`
	Motion     string               `json:"motion"`
}

// Skin 是完整的声明式皮肤包。
type Skin struct {
	SchemaVersion int                      `json:"schema_version"`
	ID            string                   `json:"id"`
	Name          string                   `json:"name"`
	Version       string                   `json:"version"`
	Author        string                   `json:"author,omitempty"`
	Canvas        SkinCanvas               `json:"canvas"`
	Animations    map[string]SkinAnimation `json:"animations"`
	States        map[string]string        `json:"states"`
	Events        map[string]string        `json:"events"`
	Resources     map[string]string        `json:"resources,omitempty"`
}

// SkinPackageError 描述一个无法加载的皮肤包。
type SkinPackageError struct {
	Package string `json:"package"`
	Error   string `json:"error"`
}

// SkinList 是皮肤列表查询结果。
type SkinList struct {
	Skins  []Skin             `json:"skins"`
	Errors []SkinPackageError `json:"errors"`
}

// BuiltinSkin 返回内置麦麦皮肤。
func BuiltinSkin() Skin {
	return Skin{
		SchemaVersion: 1,
		ID:            BuiltinSkinID,
		Name:          "麦麦（内置）",
		Version:       "1",
		Canvas: SkinCanvas{
			Width:        150,
			Height:       107,
			Anchor:       [2]int{75, 107},
			BubbleAnchor: [2]int{75, 0},
			Hitbox:       [4]int{0, 0, 150, 107},
		},
		States: map[string]string{
			"idle": "idle", "thinking": "thinking", "talking": "talking", "dragging": "dragging",
		},
		Events: map[string]string{
			"click": "squish", "happy": "happy", "error": "shake", "greeting": "happy",
		},
		Animations: map[string]SkinAnimation{
			"idle":     {DurationMS: 3200, Motion: "none"},
			"thinking": {DurationMS: 1100, Motion: "none"},
			"talking":  {DurationMS: 1200, Motion: "none"},
			"dragging": {DurationMS: 1000, Motion: "none"},
			"squish":   {DurationMS: 400, Motion: "pulse"},
			"happy":    {DurationMS: 650, Motion: "hop"},
			"shake":    {DurationMS: 500, Motion: "shake"},
			"blink":    {DurationMS: 200, Motion: "none"},
		},
		Resources: map[string]string{},
	}
}
