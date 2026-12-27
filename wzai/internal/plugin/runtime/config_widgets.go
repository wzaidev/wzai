// Package runtime 配置页运行时控件协议。
//
// 对应 Python 版 plugin_runtime/config_widgets.py：
// 所有值仅在内存中传输，不参与 TOML 配置。
package runtime

import (
	"fmt"
	"regexp"
	"strings"
)

// widgetIDPattern 校验控件 ID。
var widgetIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// widgetImagePattern 校验 data URL 图片。
var widgetImagePattern = regexp.MustCompile(`^data:image/(png|jpeg);base64,[A-Za-z0-9+/=]+$`)

// ConfigWidget 是静态控件声明；id 在插件内唯一，action 只能调用声明的按钮。
type ConfigWidget struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"` // qrcode / status / action
	Label        string `json:"label"`
	Confirmation string `json:"confirmation,omitempty"`
}

// ConfigWidgetState 是控件最新状态。
type ConfigWidgetState struct {
	Text      string  `json:"text"`
	Tone      string  `json:"tone"` // neutral / success / warning / error
	Image     string  `json:"image,omitempty"`
	ExpiresAt float64 `json:"expires_at,omitempty"`
	Visible   bool    `json:"visible"`
	Disabled  bool    `json:"disabled"`
}

// ConfigWidgetSnapshot 是完整快照，不做增量合并，避免保留过期二维码。
type ConfigWidgetSnapshot struct {
	Widgets []ConfigWidget               `json:"widgets"`
	States  map[string]ConfigWidgetState `json:"states"`
}

// ParseConfigWidget 校验并规范化单个控件声明。
func ParseConfigWidget(raw map[string]any) (*ConfigWidget, error) {
	id, _ := raw["id"].(string)
	if len(id) < 1 || len(id) > 100 || !widgetIDPattern.MatchString(id) {
		return nil, fmt.Errorf("运行时控件 ID 不合法: %q", id)
	}
	kind, _ := raw["kind"].(string)
	if kind != "qrcode" && kind != "status" && kind != "action" {
		return nil, fmt.Errorf("运行时控件 kind 必须是 qrcode/status/action: %s", kind)
	}
	label, _ := raw["label"].(string)
	if len(label) < 1 || len(label) > 200 {
		return nil, fmt.Errorf("运行时控件 label 长度必须在 1 到 200 之间")
	}
	confirmation, _ := raw["confirmation"].(string)
	if len(confirmation) > 500 {
		return nil, fmt.Errorf("运行时控件 confirmation 超过 500 字符")
	}
	return &ConfigWidget{ID: id, Kind: kind, Label: label, Confirmation: confirmation}, nil
}

// ParseConfigWidgetState 校验并规范化控件状态。
func ParseConfigWidgetState(raw map[string]any) (*ConfigWidgetState, error) {
	state := &ConfigWidgetState{Visible: true}
	if v, ok := raw["text"].(string); ok {
		if len(v) > 2000 {
			return nil, fmt.Errorf("运行时控件 text 超过 2000 字符")
		}
		state.Text = v
	}
	if v, ok := raw["tone"].(string); ok {
		switch v {
		case "neutral", "success", "warning", "error":
			state.Tone = v
		case "":
			state.Tone = "neutral"
		default:
			return nil, fmt.Errorf("运行时控件 tone 不合法: %s", v)
		}
	}
	if v, ok := raw["image"].(string); ok && v != "" {
		if len(v) > 1_000_000 || !widgetImagePattern.MatchString(v) {
			return nil, fmt.Errorf("运行时控件 image 必须为 PNG/JPEG data URL 且不超过 1 MiB")
		}
		state.Image = v
	}
	if v, ok := raw["expires_at"].(float64); ok {
		if v <= 0 || isNaNOrInf(v) {
			return nil, fmt.Errorf("运行时控件 expires_at 必须为正数")
		}
		state.ExpiresAt = v
	}
	if v, ok := raw["visible"].(bool); ok {
		state.Visible = v
	}
	if v, ok := raw["disabled"].(bool); ok {
		state.Disabled = v
	}
	return state, nil
}

func isNaNOrInf(v float64) bool {
	return v != v || v > 1.7976931348623157e308 || v < -1.7976931348623157e308
}

// BuildConfigWidgetSnapshot 校验控件声明与状态并构建完整快照。
// states 必须与 widgets 一一对应（对应 Python 版 ConfigWidgetSnapshot 校验）。
func BuildConfigWidgetSnapshot(widgets []map[string]any, states map[string]any) (*ConfigWidgetSnapshot, error) {
	out := &ConfigWidgetSnapshot{Widgets: []ConfigWidget{}, States: map[string]ConfigWidgetState{}}
	seen := map[string]bool{}
	for _, raw := range widgets {
		w, err := ParseConfigWidget(raw)
		if err != nil {
			return nil, err
		}
		if seen[w.ID] {
			return nil, fmt.Errorf("运行时控件 ID 重复: %s", w.ID)
		}
		seen[w.ID] = true
		out.Widgets = append(out.Widgets, *w)
	}
	for id, raw := range states {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("运行时控件状态必须是字典: %s", id)
		}
		state, err := ParseConfigWidgetState(m)
		if err != nil {
			return nil, err
		}
		out.States[id] = *state
	}
	for _, w := range out.Widgets {
		if _, ok := out.States[w.ID]; !ok {
			return nil, fmt.Errorf("必须为每个运行时控件提供状态，且不能包含未声明的控件")
		}
	}
	if len(out.States) != len(out.Widgets) {
		return nil, fmt.Errorf("必须为每个运行时控件提供状态，且不能包含未声明的控件")
	}
	return out, nil
}

// ConfigWidgetProvider 是插件侧控件状态与动作回调。
type ConfigWidgetProvider interface {
	// GetConfigWidgetState 返回控件状态字典。
	GetConfigWidgetState() (map[string]any, error)
	// OnConfigWidgetAction 处理按钮动作。
	OnConfigWidgetAction(actionID string) error
}

// ReadWidgetSnapshot 从 provider 读取状态并校验快照。
func ReadWidgetSnapshot(provider ConfigWidgetProvider, widgets []map[string]any) (*ConfigWidgetSnapshot, error) {
	if provider == nil {
		return nil, fmt.Errorf("provider 不能为 nil")
	}
	states, err := provider.GetConfigWidgetState()
	if err != nil {
		return nil, fmt.Errorf("读取控件状态失败: %w", err)
	}
	return BuildConfigWidgetSnapshot(widgets, states)
}

// InvokeWidgetAction 仅执行已声明、可见且未禁用的按钮；拒绝任意方法名调用。
func InvokeWidgetAction(provider ConfigWidgetProvider, snapshot *ConfigWidgetSnapshot, actionID string) error {
	var widget *ConfigWidget
	for i := range snapshot.Widgets {
		if snapshot.Widgets[i].ID == actionID {
			widget = &snapshot.Widgets[i]
			break
		}
	}
	if widget == nil || widget.Kind != "action" {
		return fmt.Errorf("未声明的配置页操作")
	}
	state, ok := snapshot.States[actionID]
	if !ok {
		return fmt.Errorf("未声明的配置页操作")
	}
	if !state.Visible || state.Disabled {
		return fmt.Errorf("当前操作不可用")
	}
	return provider.OnConfigWidgetAction(actionID)
}

// sanitizeWidgetActionID 防御性过滤动作 ID（日志输出用）。
func sanitizeWidgetActionID(id string) string {
	return strings.ReplaceAll(id, "\n", "")
}
