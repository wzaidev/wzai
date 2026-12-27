package app

// 本文件提供 app 组装时的零散辅助函数（值提取、计数、适配器构造）。

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/chat/heartflow"
	"github.com/maibot/maibot/internal/chat/imagesystem"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// newVLMClient 构造基于 vlm 任务的图片描述客户端。
func newVLMClient(mgr *llm.Manager) imagesystem.VLMClient {
	return &vlmClient{mgr: mgr}
}

// newVLMConfigProvider 构造 VLM 可用探测器。
func newVLMConfigProvider(mgr *llm.Manager) imagesystem.VLMConfigProvider {
	return &vlmConfigProvider{mgr: mgr}
}

// pluginruntimeScopeBot 是主配置重载时的插件通知范围。
const pluginruntimeScopeBot = pluginruntime.ConfigScopeBot

// countRows 统计表的行数（遥测计数用；失败返回 0）。
func countRows(gdb *gorm.DB, table string) int64 {
	var count int64
	if err := gdb.Table(table).Count(&count).Error; err != nil {
		return 0
	}
	return count
}

// recordOnlineTime 写入一条在线时长记录（对应 OnlineTimeRecordTask）。
func recordOnlineTime(ctx context.Context, gdb *gorm.DB, interval time.Duration) error {
	now := time.Now()
	rec := db.OnlineTime{
		Timestamp:       now,
		DurationMinutes: int(interval.Minutes()),
		StartTimestamp:  now.Add(-interval),
		EndTimestamp:    now,
	}
	return gdb.WithContext(ctx).Create(&rec).Error
}

// saveChatSessions 把内存会话状态落库（对应 regularly_save_sessions）。
func saveChatSessions(ctx context.Context, gdb *gorm.DB) error {
	// 心流/聊天管理器已按消息增量保存；这里只刷新 last_active_timestamp。
	return gdb.WithContext(ctx).
		Model(&db.ChatSession{}).
		Where("last_active_timestamp IS NULL").
		UpdateColumn("last_active_timestamp", time.Now()).Error
}

// clearContextHandler 处理内置 /clear 命令。
type clearContextHandler struct {
	hm *heartflow.HeartflowManager
}

// HandleClearContext 清空指定会话的心流上下文。
func (h *clearContextHandler) HandleClearContext(ctx context.Context, message *datamodel.SessionMessage) (bool, error) {
	text := ""
	if message.ProcessedPlainText != nil {
		text = strings.TrimSpace(*message.ProcessedPlainText)
	}
	if !strings.EqualFold(text, "/clear") {
		return false, nil
	}
	_, err := h.hm.ClearChatHistoryContext(ctx, message.SessionID)
	return true, err
}

// ---- 命令载荷辅助 ----

// permissionFromMetadata 读取命令组件的权限标记。
func permissionFromMetadata(entry *pluginruntime.ComponentEntry) string {
	if entry == nil || entry.Metadata == nil {
		return "public"
	}
	if v, ok := entry.Metadata["permission"].(string); ok && v != "" {
		return v
	}
	return "public"
}

// stringGroups 把正则捕获组转换为字符串映射。
func stringGroups(raw map[string]any) map[string]string {
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
			continue
		}
		if s, ok := v.(fmt_Stringer); ok {
			out[k] = s.String()
		}
	}
	return out
}

// fmt_Stringer 是 fmt.Stringer 的本地别名（避免为本文件引入 fmt 之外的噪音）。
type fmt_Stringer interface{ String() string }

// splitFullName 把 "plugin.component" 拆成 plugin 与 component 短名。
func splitFullName(fullName, pluginID string) (string, string) {
	if dot := strings.Index(fullName, "."); dot > 0 && pluginID == "" {
		return fullName[:dot], fullName[dot+1:]
	}
	if pluginID == "" {
		return "", fullName
	}
	if strings.HasPrefix(fullName, pluginID+".") {
		return pluginID, strings.TrimPrefix(fullName, pluginID+".")
	}
	return pluginID, fullName
}

// commandMessagePayload 构造传给插件命令的消息字典。
func commandMessagePayload(message *datamodel.SessionMessage) map[string]any {
	if message == nil {
		return map[string]any{}
	}
	payload := map[string]any{
		"message_id": message.MessageID,
		"platform":   message.Platform,
		"session_id": message.SessionID,
		"user_id":    message.MessageInfo.UserInfo.UserID,
		"nickname":   message.MessageInfo.UserInfo.UserNickname,
	}
	if message.ProcessedPlainText != nil {
		payload["text"] = *message.ProcessedPlainText
	}
	if message.MessageInfo.GroupInfo != nil {
		payload["group_id"] = message.MessageInfo.GroupInfo.GroupID
		payload["group_name"] = message.MessageInfo.GroupInfo.GroupName
	}
	return payload
}

// ---- 插件返回值提取 ----

func boolValue(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func boolDefault(m map[string]any, key string, def bool) bool {
	if m == nil {
		return def
	}
	v, ok := m[key].(bool)
	if !ok {
		return def
	}
	return v
}

func stringValue(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key].(string); ok {
			return v
		}
	}
	return ""
}

func intValue(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
